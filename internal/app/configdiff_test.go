package app

// 回归 #549：重启专属配置段（scheduler/replay/version 等）在 config diff 与 reload/write API 中完整分类报告。

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/pkgmgr"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func diffTestBaseConfig() *Config {
	return &Config{
		Version:         1,
		Node:            NodeConfig{ID: "node-a"},
		Logging:         LoggingConfig{Level: "info", Format: "text"},
		Reload:          ReloadConfig{Enabled: false, Interval: "2s"},
		Accounts:        []AccountConfig{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		HA:              HAConfig{Mode: "process", Profile: "standard"},
		State:           StateConfig{Backend: "memory"},
		Media:           MediaConfig{},
		Identity:        IdentityConfig{Backend: "memory"},
		DLQ:             DLQConfig{},
		I18N:            I18NConfig{Fallback: "zh-CN"},
		Admin:           AdminConfig{Listen: "127.0.0.1:8090"},
		Observability:   ObservabilityConfig{},
		Placement:       PlacementConfig{},
		TUI:             TUIConfig{Interval: "2s", Width: 100},
		Egress:          EgressConfig{},
		QoS:             QoSConfig{},
		Replay:          ReplayConfig{Seed: 1},
		Scheduler:       SchedulerConfig{Timezone: "UTC", MaxJobs: 10},
		Plugins:         map[string]map[string]any{"ping": {"enabled": true}},
		ExternalPlugins: nil,
	}
}

// TestConfigSectionSpecsCoverAllTopLevelConfigFields 防止新增 Config 顶层字段
// 或遗漏既有字段（scheduler/replay/version 等）而导致 changed_sections/
// restart_required 静默漏报；错误实现：删除任意字段的 spec 分类或新增字段不更新
// configSectionSpecs 时测试失败。
func TestConfigSectionSpecsCoverAllTopLevelConfigFields(t *testing.T) {
	typ := reflect.TypeFor[Config]()
	covered := make(map[string]string, typ.NumField())
	sectionNames := make(map[string]struct{}, len(configSectionSpecs))
	for _, spec := range configSectionSpecs {
		if spec.name == "" || len(spec.fields) == 0 || spec.changed == nil {
			t.Fatalf("invalid config section spec: name=%q fields=%v changed=%v", spec.name, spec.fields, spec.changed != nil)
		}
		if _, dup := sectionNames[spec.name]; dup {
			t.Fatalf("duplicate config section spec %q", spec.name)
		}
		sectionNames[spec.name] = struct{}{}
		for _, fieldName := range spec.fields {
			field, ok := typ.FieldByName(fieldName)
			if !ok {
				t.Fatalf("config section %q covers unknown Config field %q", spec.name, fieldName)
			}
			if prev, dup := covered[fieldName]; dup {
				t.Fatalf("Config field %q covered by both %q and %q", fieldName, prev, spec.name)
			}
			covered[fieldName] = spec.name
			yamlKey, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
			if yamlKey != "" && yamlKey != "-" && yamlKey != spec.name {
				t.Fatalf("Config field %s yaml key %q mapped to section %q", fieldName, yamlKey, spec.name)
			}
		}
	}
	for field := range typ.Fields() {
		if reason, ignored := ignoredConfigFields[field.Name]; ignored {
			if strings.TrimSpace(reason) == "" {
				t.Errorf("Config field %s listed in ignoredConfigFields without reason", field.Name)
			}
			if section, ok := covered[field.Name]; ok {
				t.Errorf("Config field %s is both ignored and covered by section %q", field.Name, section)
			}
			continue
		}
		if section, ok := covered[field.Name]; !ok {
			t.Errorf("Config field %s lacks configSectionSpec classification", field.Name)
		} else if section == "" {
			t.Errorf("Config field %s has empty section classification", field.Name)
		}
	}
	for fieldName := range ignoredConfigFields {
		if _, ok := typ.FieldByName(fieldName); !ok {
			t.Errorf("ignoredConfigFields references unknown Config field %q", fieldName)
		}
	}
}

func TestConfigChangeSectionsAndRestartRequired(t *testing.T) {
	base := diffTestBaseConfig()

	if got := ChangedConfigSections(base, base); len(got) != 0 {
		t.Fatalf("identical config reported changes: %v", got)
	}
	if got := RestartRequiredConfigSections(nil, base); got != nil {
		t.Fatalf("nil old config restart = %v, want nil", got)
	}
	if got := HotAppliedConfigSections(nil, base); got != nil {
		t.Fatalf("nil old config hot = %v, want nil", got)
	}

	hot := *base
	hot.Logging = LoggingConfig{Level: "debug", Format: "json"}
	if got := ChangedConfigSections(base, &hot); len(got) != 1 || got[0] != "logging" {
		t.Fatalf("logging changed = %v, want [logging]", got)
	}
	if got := RestartRequiredConfigSections(base, &hot); len(got) != 0 {
		t.Fatalf("logging-only restart required = %v, want empty", got)
	}
	if got := HotAppliedConfigSections(base, &hot); len(got) != 1 || got[0] != "logging" {
		t.Fatalf("hot applied = %v, want [logging]", got)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"version", func(c *Config) { c.Version = 2 }, "version"},
		{"node", func(c *Config) { c.Node.ID = "node-b" }, "node"},
		{"reload", func(c *Config) { c.Reload.Interval = "5s" }, "reload"},
		{"accounts", func(c *Config) { c.Accounts[0].Account = "10002" }, "accounts"},
		{"ha", func(c *Config) { c.HA.Mode = "standalone" }, "ha"},
		{"state", func(c *Config) { c.State.Backend = "file" }, "state"},
		{"media", func(c *Config) { c.Media.Dir = "/tmp/media" }, "media"},
		{"identity", func(c *Config) { c.Identity.Enabled = true }, "identity"},
		{"dlq", func(c *Config) { c.DLQ.Enabled = true }, "dlq"},
		{"i18n", func(c *Config) { c.I18N.Fallback = "en-US" }, "i18n"},
		{"admin", func(c *Config) { c.Admin.Listen = "127.0.0.1:8091" }, "admin"},
		{"observability", func(c *Config) { c.Observability.Tracing.Enabled = true }, "observability"},
		{"placement", func(c *Config) { c.Placement.Capacity = 2 }, "placement"},
		{"tui", func(c *Config) { c.TUI.Width = 140 }, "tui"},
		{"egress", func(c *Config) { c.Egress.Enabled = true }, "egress"},
		{"qos", func(c *Config) { c.QoS.PerSecond = 5 }, "qos"},
		{"replay", func(c *Config) { c.Replay.Seed = 42 }, "replay"},
		{"scheduler", func(c *Config) {
			c.Scheduler.Timezone = "Asia/Shanghai"
			c.Scheduler.MaxJobs = 10
		}, "scheduler"},
		{"plugins", func(c *Config) { c.Plugins = map[string]map[string]any{"ping": {"enabled": false}} }, "plugins"},
		{"plugin trust", func(c *Config) { c.PluginTrust = trust.Config{Lockfile: "plugin.lock"} }, "plugins"},
		{"plugin registry", func(c *Config) {
			c.PluginRegistry = pkgmgr.Config{InstallDir: "data/other-plugins"}
		}, "plugins"},
		{"external plugins", func(c *Config) {
			c.ExternalPlugins = []ExternalPluginConfig{{Name: "echo", Path: "echo.wasm"}}
		}, "external_plugins"},
		{"secrets", func(c *Config) { c.Secrets.Timeout = "10s" }, "secrets"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := *base
			next.Plugins = map[string]map[string]any{"ping": {"enabled": true}}
			next.Accounts = append([]AccountConfig(nil), base.Accounts...)
			// 同时修改 logging 以验证 restart_required 不含热加载段。
			next.Logging = LoggingConfig{Level: "debug", Format: "text"}
			tc.mutate(&next)
			if got := RestartRequiredConfigSections(base, &next); !contains(got, tc.want) {
				t.Fatalf("restart required = %v, want %q", got, tc.want)
			}
			if !contains(ChangedConfigSections(base, &next), tc.want) {
				t.Fatalf("changed sections missing %q: %v", tc.want, ChangedConfigSections(base, &next))
			}
			if contains(RestartRequiredConfigSections(base, &next), "logging") {
				t.Fatalf("logging must not be restart-required: %v", RestartRequiredConfigSections(base, &next))
			}
			hot := HotAppliedConfigSections(base, &next)
			if len(hot) != 1 || hot[0] != "logging" {
				t.Fatalf("hot applied = %v, want [logging]", hot)
			}
		})
	}

	// 重启专属段在诊断中包含段名与 restart required；不泄漏任何值。
	for _, section := range []string{"scheduler", "replay", "version"} {
		next := *base
		switch section {
		case "scheduler":
			next.Scheduler.Timezone = "Asia/Shanghai"
			next.Scheduler.MaxJobs = 10
		case "replay":
			next.Replay.Deterministic = true
		case "version":
			next.Version = 2
		}
		diags := RestartRequiredDiagnostics(base, &next)
		if len(diags) != 1 || !strings.Contains(diags[0], section+":") ||
			!strings.Contains(diags[0], "restart required") {
			t.Fatalf("%s diagnostics = %v", section, diags)
		}
	}
}

func TestConfigDiffEgressSecretOnlyHotApplyClassification(t *testing.T) {
	base := diffTestBaseConfig()
	base.Egress = EgressConfig{
		Enabled: true,
		DLQDir:  "data/dlq",
		Subscriptions: []EgressSubscriptionConfig{{
			Name: "audit", URL: "https://hooks.example.com/a",
			Secret: "secret-v1", SecretPrevious: "legacy-v0",
			Timeout: "10s",
		}},
	}

	secretOnly := *base
	secretOnly.Egress.Subscriptions = append([]EgressSubscriptionConfig(nil), base.Egress.Subscriptions...)
	secretOnly.Egress.Subscriptions[0].Secret = "secret-v2"
	secretOnly.Egress.Subscriptions[0].SecretPrevious = "secret-v1"
	if got := ChangedConfigSections(base, &secretOnly); !slices.Equal(got, []string{"egress"}) {
		t.Fatalf("secret-only changed = %v, want [egress]", got)
	}
	if got := RestartRequiredConfigSections(base, &secretOnly); len(got) != 0 {
		t.Fatalf("secret-only restart required = %v, want empty", got)
	}
	if got := HotAppliedConfigSections(base, &secretOnly); !slices.Equal(got, []string{"egress"}) {
		t.Fatalf("secret-only hot applied = %v, want [egress]", got)
	}

	withLogging := secretOnly
	withLogging.Logging = LoggingConfig{Level: "debug", Format: "json"}
	if got := ChangedConfigSections(base, &withLogging); !slices.Equal(got, []string{"logging", "egress"}) {
		t.Fatalf("logging+secret changed = %v, want [logging egress]", got)
	}
	if got := RestartRequiredConfigSections(base, &withLogging); len(got) != 0 {
		t.Fatalf("logging+secret restart required = %v, want empty", got)
	}
	if got := HotAppliedConfigSections(base, &withLogging); !slices.Equal(got, []string{"logging", "egress"}) {
		t.Fatalf("logging+secret hot applied = %v, want [logging egress]", got)
	}

	nonSecret := *base
	nonSecret.Egress.Subscriptions = append([]EgressSubscriptionConfig(nil), base.Egress.Subscriptions...)
	nonSecret.Egress.Subscriptions[0].URL = "https://hooks.example.com/b"
	if got := ChangedConfigSections(base, &nonSecret); !slices.Equal(got, []string{"egress"}) {
		t.Fatalf("non-secret egress changed = %v, want [egress]", got)
	}
	if got := RestartRequiredConfigSections(base, &nonSecret); !slices.Equal(got, []string{"egress"}) {
		t.Fatalf("non-secret egress restart required = %v, want [egress]", got)
	}
	if got := HotAppliedConfigSections(base, &nonSecret); len(got) != 0 {
		t.Fatalf("non-secret egress hot applied = %v, want empty", got)
	}

	mixed := nonSecret
	mixed.Egress.Subscriptions = append([]EgressSubscriptionConfig(nil), nonSecret.Egress.Subscriptions...)
	mixed.Egress.Subscriptions[0].Secret = "secret-v2"
	if got := RestartRequiredConfigSections(base, &mixed); !slices.Equal(got, []string{"egress"}) {
		t.Fatalf("mixed egress restart required = %v, want [egress]", got)
	}
	if got := HotAppliedConfigSections(base, &mixed); len(got) != 0 {
		t.Fatalf("mixed egress hot applied = %v, want empty", got)
	}
}

// TestConfigDiffReportsParsedRestartOnlySections 用真实 ParseConfig 覆盖
// YAML 段新增/删除、零值默认等价、replay 虚拟时间与 plugins.registry 提取。
func TestConfigDiffReportsParsedRestartOnlySections(t *testing.T) {
	const baseYAML = `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	parse := func(extra string) *Config {
		t.Helper()
		cfg, err := ParseConfig([]byte(baseYAML + extra))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		return cfg
	}
	assertSections := func(name string, base, next *Config, wantChanged, wantRestart []string) {
		t.Helper()
		if got := ChangedConfigSections(base, next); !slices.Equal(got, wantChanged) {
			t.Fatalf("%s changed = %v, want %v", name, got, wantChanged)
		}
		if got := RestartRequiredConfigSections(base, next); !slices.Equal(got, wantRestart) {
			t.Fatalf("%s restart = %v, want %v", name, got, wantRestart)
		}
		if got := HotAppliedConfigSections(base, next); len(got) != 0 {
			t.Fatalf("%s hot applied = %v, want empty", name, got)
		}
	}

	base := parse("")
	defaulted := parse("scheduler: {}\nreplay: {}\n")
	assertSections("zero/default", base, defaulted, nil, nil)

	scheduled := parse(`
scheduler:
  timezone: Asia/Shanghai
  max_jobs: 10
  jobs:
    - name: heartbeat
      schedule: "@daily"
      missed_policy: run-once
`)
	assertSections("scheduler add", base, scheduled, []string{"scheduler"}, []string{"scheduler"})
	assertSections("scheduler remove", scheduled, base, []string{"scheduler"}, []string{"scheduler"})

	replayed := parse(`
replay:
  deterministic: true
  seed: 7
  virtual_start: "2026-01-01"
  virtual_end: "2026-01-02"
  cassette:
    dir: ./cassettes
    mode: replay
    miss_policy: fail
`)
	assertSections("replay", base, replayed, []string{"replay"}, []string{"replay"})

	registry := parse(`
plugins:
  registry:
    sources:
      - {name: local, type: directory, path: ./plugin-registry}
    install_dir: ./installed-plugins
`)
	assertSections("plugin registry", base, registry, []string{"plugins"}, []string{"plugins"})
}

func contains(values []string, want string) bool {
	return slices.Contains(values, want)
}

func TestConfigYAMLDiffRedactsSecretsAndSorts(t *testing.T) {
	previous := []byte(`logging:
  level: info
node:
  id: node-a
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: old-onebot-token
      secret: old-onebot-secret
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - name: owner
      token: old-owner-token
      role: owner
observability:
  tracing:
    headers:
      Authorization: "Bearer old-header-secret"
plugins:
  ai:
    api_key: old-ai-key
    model: old-model
`)
	next := []byte(`logging:
  level: debug
node:
  id: node-b
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: new-onebot-token
      secret: new-onebot-secret
admin:
  listen: "127.0.0.1:8091"
  tokens:
    - name: owner
      token: new-owner-token
      role: owner
observability:
  tracing:
    headers:
      Authorization: "Bearer new-header-secret"
plugins:
  ai:
    api_key: new-ai-key
    model: new-model
`)
	changes := ConfigYAMLDiff(previous, next)
	if len(changes) == 0 {
		t.Fatal("expected config diff")
	}
	byPath := make(map[string]control.ConfigChange, len(changes))
	for i, change := range changes {
		if i > 0 && changes[i-1].Path >= change.Path {
			t.Fatalf("changes not sorted by path: %q >= %q", changes[i-1].Path, change.Path)
		}
		byPath[change.Path] = change
	}
	for _, want := range []struct {
		path, previous, current string
		redacted                bool
	}{
		{"logging.level", "info", "debug", false},
		{"node.id", "node-a", "node-b", false},
		{"plugins.ai.model", "old-model", "new-model", false},
	} {
		change, ok := byPath[want.path]
		if !ok {
			t.Fatalf("missing change %q in %+v", want.path, changes)
		}
		if change.Previous != want.previous || change.Current != want.current || change.Redacted != want.redacted {
			t.Fatalf("change %q = %+v, want prev=%q cur=%q redacted=%t", want.path, change, want.previous, want.current, want.redacted)
		}
	}
	for _, path := range []string{
		"accounts[0].onebot.token",
		"accounts[0].onebot.secret",
		"admin.tokens[0].token",
		"observability.tracing.headers.Authorization",
		"plugins.ai.api_key",
	} {
		change, ok := byPath[path]
		if !ok {
			t.Fatalf("missing secret change %q in %+v", path, changes)
		}
		if !change.Redacted || change.Previous != configRedactedValue || change.Current != configRedactedValue {
			t.Fatalf("secret change %q not redacted: %+v", path, change)
		}
	}
	raw, err := jsonx.Marshal(changes)
	if err != nil {
		t.Fatalf("marshal changes: %v", err)
	}
	for _, secret := range []string{
		"old-onebot-token", "new-onebot-token",
		"old-onebot-secret", "new-onebot-secret",
		"old-owner-token", "new-owner-token",
		"old-header-secret", "new-header-secret",
		"old-ai-key", "new-ai-key",
	} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("diff leaked secret %q: %s", secret, raw)
		}
	}
	if bytes.Contains(raw, []byte("old-model")) == false || bytes.Contains(raw, []byte("new-model")) == false {
		t.Fatalf("non-secret change missing: %s", raw)
	}

	// 新增/删除敏感字段也只显示 [redacted]，并保持 redacted 标记。
	baseAccount := "version: 1\naccounts:\n  - account: \"1\"\n    onebot:\n      listen: \"127.0.0.1:8080\"\n"
	added := ConfigYAMLDiff([]byte(baseAccount), []byte(baseAccount+"      token: brand-new\n"))
	if len(added) != 1 || added[0].Path != "accounts[0].onebot.token" || !added[0].Redacted ||
		added[0].Previous != "" || added[0].Current != configRedactedValue {
		t.Fatalf("added secret diff = %+v", added)
	}
	if bytes.Contains(mustJSON(t, added), []byte("brand-new")) {
		t.Fatal("added secret leaked")
	}

	if got := ConfigYAMLDiff([]byte("{bad yaml"), []byte("version: 1\n")); got != nil {
		t.Fatalf("invalid yaml diff = %+v, want nil", got)
	}
	if got := ConfigYAMLDiff([]byte("version: 1\n"), []byte("version: 1\n")); len(got) != 0 {
		t.Fatalf("identical yaml diff = %+v", got)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := jsonx.Marshal(value)
	if err != nil {
		t.Fatalf("jsonx.Marshal: %v", err)
	}
	return raw
}

func TestCollectConfigSecretsAndRedaction(t *testing.T) {
	const envSecret = "env-telegram-secret"
	t.Setenv("REMILIA_TEST_TELEGRAM_TOKEN", envSecret)
	raw := []byte(`admin:
  tokens:
    - {name: owner, token: literal-admin, role: owner}
accounts:
  - account: "10001"
    telegram:
      token: ${REMILIA_TEST_TELEGRAM_TOKEN}
observability:
  tracing:
    headers:
      Authorization: "Bearer header-token"
plugins:
  ai:
    api_key: plugin-api-key
`)
	secrets := CollectConfigSecretsFromYAML(raw)
	for _, want := range []string{"literal-admin", envSecret, "Bearer header-token", "plugin-api-key"} {
		if !contains(secrets, want) {
			t.Fatalf("secrets missing %q: %v", want, secrets)
		}
	}
	cfg, err := ParseConfig([]byte(`version: 1
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: parsed-onebot-token
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - {name: owner, token: parsed-admin-token, role: owner}
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	parsedSecrets := CollectConfigSecrets(cfg)
	for _, want := range []string{"parsed-onebot-token", "parsed-admin-token"} {
		if !contains(parsedSecrets, want) {
			t.Fatalf("parsed secrets missing %q: %v", want, parsedSecrets)
		}
	}

	text := "error: " + envSecret + " and " + strings.Join(secrets, " ")
	redacted := RedactSecrets(text, append(secrets, envSecret))
	if strings.Contains(redacted, envSecret) || strings.Contains(redacted, "literal-admin") ||
		strings.Contains(redacted, "plugin-api-key") {
		t.Fatalf("RedactSecrets leaked value: %q", redacted)
	}
	if !strings.Contains(redacted, configRedactedValue) {
		t.Fatalf("RedactSecrets missing marker: %q", redacted)
	}
	// 较长 secret 优先匹配，避免部分匹配留下残留。
	if got := RedactSecrets("abcdef", []string{"abc", "abcdef"}); got != configRedactedValue {
		t.Fatalf("longest-first redaction = %q", got)
	}

	changes := sanitizeConfigChanges([]control.ConfigChange{{
		Path: "node.id", Previous: "literal-admin", Current: "ok",
	}}, secrets)
	if len(changes) != 1 || changes[0].Previous != configRedactedValue || !changes[0].Redacted || changes[0].Current != "ok" {
		t.Fatalf("sanitized change = %+v", changes)
	}
}
