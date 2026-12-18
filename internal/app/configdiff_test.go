package app

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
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
		Egress:          EgressConfig{},
		QoS:             QoSConfig{},
		Plugins:         map[string]map[string]any{"ping": {"enabled": true}},
		ExternalPlugins: nil,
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
		{"egress", func(c *Config) { c.Egress.Enabled = true }, "egress"},
		{"qos", func(c *Config) { c.QoS.PerSecond = 5 }, "qos"},
		{"plugins", func(c *Config) { c.Plugins = map[string]map[string]any{"ping": {"enabled": false}} }, "plugins"},
		{"plugin trust", func(c *Config) { c.PluginTrust = trust.Config{Lockfile: "plugin.lock"} }, "plugins"},
		{"external plugins", func(c *Config) {
			c.ExternalPlugins = []ExternalPluginConfig{{Name: "echo", Path: "echo.wasm"}}
		}, "external_plugins"},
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
  token: old-admin-token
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
  token: new-admin-token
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
		"admin.token",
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
		"old-admin-token", "new-admin-token",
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
	added := ConfigYAMLDiff([]byte("version: 1\n"), []byte("version: 1\nadmin:\n  token: brand-new\n"))
	if len(added) != 1 || added[0].Path != "admin.token" || !added[0].Redacted ||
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
  token: literal-admin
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
  token: parsed-admin-token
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
