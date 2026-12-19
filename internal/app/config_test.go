package app

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// writeConfigFile 写一份临时配置，供 LoadConfig 测试使用。
func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func TestLoadConfigLoggingDefaults(t *testing.T) {
	cfg, err := LoadConfig(writeConfigFile(t, `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Logging.Level != "info" || cfg.Logging.Format != "text" || cfg.Logging.File != "" || cfg.Logging.AddSource {
		t.Fatalf("unexpected logging defaults: %+v", cfg.Logging)
	}
	if cfg.Reload.Enabled || cfg.Reload.Interval != "2s" {
		t.Fatalf("unexpected reload defaults: %+v", cfg.Reload)
	}
}

func TestLoadConfigLoggingValidation(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{
			name: "debug-json-file",
			body: base + `
logging:
  level: DEBUG
  format: json
  file: logs/remilia.log
  add_source: true
`,
			ok: true,
		},
		{
			name: "warn-text",
			body: base + `
logging: {level: warn, format: text}
`,
			ok: true,
		},
		{
			name: "bad-level",
			body: base + `
logging: {level: verbose}
`,
		},
		{
			name: "bad-format",
			body: base + `
logging: {format: xml}
`,
		},
		{
			name: "unknown-field",
			body: base + `
logging: {level: info, colour: true}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfig(writeConfigFile(t, tc.body))
			if tc.ok {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if tc.name == "debug-json-file" {
					if cfg.Logging.Level != "debug" || cfg.Logging.Format != "json" || !cfg.Logging.AddSource {
						t.Fatalf("logging not normalized: %+v", cfg.Logging)
					}
				}
				return
			}
			if err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestLoadConfigReloadValidation(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{name: "enabled-1s", body: base + "reload: {enabled: true, interval: 1s}\n", ok: true},
		{name: "default-interval", body: base + "reload: {enabled: true}\n", ok: true},
		{name: "too-fast", body: base + "reload: {enabled: true, interval: 500ms}\n"},
		{name: "bad-duration", body: base + "reload: {enabled: true, interval: soon}\n"},
		{name: "unknown-field", body: base + "reload: {enabled: true, watch: true}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadConfig(writeConfigFile(t, tc.body))
			if tc.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestParseConfigPluginRegistry(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
plugins:
  registry:
    sources:
      - name: local
        type: directory
        path: ./plugin-registry
      - name: team
        type: https
        url: https://plugins.example.com/index.json
        token_env: PLUGIN_REGISTRY_TOKEN
        ca_file: ./ca.pem
    install_dir: ./installed-plugins
    state_dir: ./data/plugin-state
    channel: rc
    allow_prerelease: false
    allow_downgrade: true
    retries: 2
    timeout: 3s
    max_index_bytes: 4096
    max_artifact_bytes: 8192
    max_extract_bytes: 16384
    max_extract_files: 8
  ping:
    enabled: true
`
	cfg, err := ParseConfig([]byte(base))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if _, ok := cfg.Plugins["registry"]; ok {
		t.Fatal("plugins.registry must be extracted, not treated as plugin config")
	}
	if _, ok := cfg.Plugins["ping"]; !ok {
		t.Fatal("plugins.ping should remain")
	}
	rc := cfg.PluginRegistry
	if len(rc.Sources) != 2 || rc.Sources[0].Name != "local" || rc.Sources[1].TokenEnv != "PLUGIN_REGISTRY_TOKEN" ||
		rc.InstallDir != "./installed-plugins" || rc.StateDir != "./data/plugin-state" ||
		rc.Channel != "rc" || !rc.AllowDowngrade || rc.Retries != 2 || rc.Timeout != "3s" ||
		rc.MaxIndexBytes != 4096 || rc.MaxArtifactBytes != 8192 || rc.MaxExtractFiles != 8 {
		t.Fatalf("PluginRegistry = %+v", rc)
	}
	// 未配置的配置保持零值，手工 external_plugins 工作流不变。
	plain, err := ParseConfig([]byte(`
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`))
	if err != nil {
		t.Fatalf("plain ParseConfig: %v", err)
	}
	if len(plain.PluginRegistry.Sources) != 0 || plain.PluginRegistry.InstallDir != "" {
		t.Fatalf("plain PluginRegistry = %+v", plain.PluginRegistry)
	}
	cases := []struct {
		name string
		body string
	}{
		{"unknown field", `
plugins:
  registry:
    channel: stable
    unknown_field: true
`},
		{"duplicate source", `
plugins:
  registry:
    sources:
      - {name: dup, type: directory, path: ./a}
      - {name: dup, type: directory, path: ./b}
`},
		{"unsupported scheme", `
plugins:
  registry:
    sources:
      - {name: bad, type: https, url: "http://example.com/index.json"}
`},
		{"directory path scheme", `
plugins:
  registry:
    sources:
      - {name: bad, type: directory, path: "file:///tmp/registry"}
`},
		{"invalid channel", `
plugins:
  registry:
    channel: nightly
`},
		{"reserved external name", `
external_plugins:
  - {name: registry, path: ./a.wasm}
`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(tc.body)); err == nil {
				t.Fatal("ParseConfig accepted invalid plugins.registry config")
			}
		})
	}
}

func TestParseConfigPluginTrust(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "plugin.lock")
	if err := trust.SaveLockfile(lockPath, trust.NewLockfile()); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	pub64 := base64.StdEncoding.EncodeToString(pub)
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
plugins:
  ping:
    enabled: true
  trust:
    keys:
      - id: deploy-2026
        public_key: ` + pub64 + `
    revoked: [deploy-2025]
    lockfile: ` + lockPath + `
    require_signature: true
`
	cfg, err := ParseConfig([]byte(base))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if _, ok := cfg.Plugins["trust"]; ok {
		t.Fatal("plugins.trust must be extracted, not treated as a plugin config")
	}
	if _, ok := cfg.Plugins["ping"]; !ok {
		t.Fatal("plugins.ping should remain")
	}
	if len(cfg.PluginTrust.Keys) != 1 || cfg.PluginTrust.Keys[0].ID != "deploy-2026" {
		t.Fatalf("trust keys = %+v", cfg.PluginTrust.Keys)
	}
	policy, err := cfg.PluginTrustPolicy()
	if err != nil {
		t.Fatalf("PluginTrustPolicy: %v", err)
	}
	if policy == nil || policy.Lockfile == nil || !policy.RequireSignature || !policy.AllowUnsignedBuiltin {
		t.Fatalf("unexpected policy: %+v", policy)
	}
	if len(policy.TrustedKeys) != 1 || len(policy.RevokedKeys) != 1 {
		t.Fatalf("unexpected policy keys: %+v", policy)
	}

	unknown := base + "    extra: true\n"
	if _, err := ParseConfig([]byte(unknown)); err == nil {
		t.Fatal("unknown plugins.trust field should be rejected")
	}
	badKey := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
plugins:
  trust:
    keys:
      - id: broken
        public_key: "AAAA"
    lockfile: ` + lockPath + `
`
	if _, err := ParseConfig([]byte(badKey)); err == nil {
		t.Fatal("short public key should be rejected")
	}
}

// TestParseConfigMatchesLoadConfig 确认热加载与启动共用同一条解析/校验路径。
func TestParseConfigMatchesLoadConfig(t *testing.T) {
	body := []byte(`
logging: {level: debug, format: json}
reload: {enabled: true, interval: 1s}
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)
	fromFile, err := LoadConfig(writeConfigFile(t, string(body)))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	parsed, err := ParseConfig(body)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if parsed.Logging != fromFile.Logging || parsed.Reload != fromFile.Reload {
		t.Fatalf("ParseConfig/ LoadConfig mismatch: %+v vs %+v", parsed, fromFile)
	}
}

// adminBaseConfig 是一份最小的可校验账号配置；admin 测试在其后追加 admin 段。
const adminBaseConfig = `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`

func TestLoadConfigAdminDefaults(t *testing.T) {
	cfg, err := LoadConfig(writeConfigFile(t, adminBaseConfig+`
admin:
  listen: "127.0.0.1:8090"
`))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Admin.AuditPath != filepath.Join("data", "admin-audit.jsonl") {
		t.Fatalf("audit_path = %q", cfg.Admin.AuditPath)
	}
	if cfg.Admin.IdempotencyPath != filepath.Join("data", "admin-idempotency.json") {
		t.Fatalf("idempotency_path = %q", cfg.Admin.IdempotencyPath)
	}
	if cfg.Admin.IdempotencyTTL != "24h" {
		t.Fatalf("idempotency_ttl = %q", cfg.Admin.IdempotencyTTL)
	}
	rules, err := cfg.AdminTokenRules()
	if err != nil || len(rules) != 0 {
		t.Fatalf("rules = %+v, %v", rules, err)
	}

	cfg, err = LoadConfig(writeConfigFile(t, adminBaseConfig+`
admin:
  listen: "127.0.0.1:8090"
  token: "legacy"
`))
	if err != nil {
		t.Fatalf("LoadConfig legacy: %v", err)
	}
	rules, err = cfg.AdminTokenRules()
	if err != nil || len(rules) != 1 || rules[0].Name != "admin" || rules[0].Role != "owner" || rules[0].Token != "legacy" {
		t.Fatalf("legacy rules = %+v, %v", rules, err)
	}

	cfg, err = LoadConfig(writeConfigFile(t, adminBaseConfig+`
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - {name: readonly, token: "viewer-token"}
`))
	if err != nil {
		t.Fatalf("LoadConfig tokens: %v", err)
	}
	rules, err = cfg.AdminTokenRules()
	if err != nil || len(rules) != 1 || rules[0].Role != "viewer" {
		t.Fatalf("default role rules = %+v, %v", rules, err)
	}
}

// TestAdminPrimaryTokenFeedsPProf 确认只配置 admin.tokens 时，pprof 仍能复用
// owner token 启动独立监听（#187）。
func TestAdminPrimaryTokenFeedsPProf(t *testing.T) {
	cfg, err := LoadConfig(writeConfigFile(t, adminBaseConfig+`
admin:
  listen: "0.0.0.0:8090"
  tokens:
    - {name: viewer, token: "viewer-token", role: viewer}
    - {name: owner, token: "owner-token", role: owner}
observability:
  pprof:
    enabled: true
    listen: "0.0.0.0:8091"
`))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := cfg.AdminPrimaryToken(); got != "owner-token" {
		t.Fatalf("AdminPrimaryToken = %q", got)
	}
	if got := cfg.AdminOperatorToken(); got != "owner-token" {
		t.Fatalf("AdminOperatorToken = %q", got)
	}

	_, err = LoadConfig(writeConfigFile(t, adminBaseConfig+`
admin:
  listen: "0.0.0.0:8090"
  tokens:
    - {name: viewer, token: "viewer-token", role: viewer}
observability:
  pprof:
    enabled: true
    listen: "0.0.0.0:8091"
`))
	if err == nil {
		t.Fatal("pprof without an owner token should fail on non-loopback listen")
	}
}

// TestAdminTokenRulesFeedControl 确认配置层输出的规则可以直接交给 control.New，
// 不会因为旧 token 被规范化两次而触发重复规则错误（#187）。
func TestAdminTokenRulesFeedControl(t *testing.T) {
	cfg, err := LoadConfig(writeConfigFile(t, adminBaseConfig+`
admin:
  listen: "127.0.0.1:8090"
  token: "legacy-owner"
  tokens:
    - {name: viewer, token: "viewer-token", role: viewer}
`))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	rules, err := cfg.AdminTokenRules()
	if err != nil {
		t.Fatalf("AdminTokenRules: %v", err)
	}
	server, err := control.New(control.Config{
		Node: "node-test", Addr: "127.0.0.1:0", Tokens: rules,
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if server == nil {
		t.Fatal("nil server")
	}
}

func TestLoadConfigAdminValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{
			name: "token without listen",
			body: adminBaseConfig + `
admin: {token: "secret"}
`,
		},
		{
			name: "audit path without listen",
			body: adminBaseConfig + `
admin: {audit_path: "data/audit.jsonl"}
`,
		},
		{
			name: "public listen without token",
			body: adminBaseConfig + `
admin: {listen: "0.0.0.0:8090"}
`,
		},
		{
			name: "public listen with named token",
			body: adminBaseConfig + `
admin:
  listen: "0.0.0.0:8090"
  tokens:
    - {name: viewer-bot, token: "v", role: viewer}
`,
			ok: true,
		},
		{
			name: "duplicate token names",
			body: adminBaseConfig + `
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - {name: a, token: "one", role: viewer}
    - {name: a, token: "two", role: operator}
`,
		},
		{
			name: "duplicate secret",
			body: adminBaseConfig + `
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - {name: a, token: "same", role: viewer}
    - {name: b, token: "same", role: operator}
`,
		},
		{
			name: "legacy duplicate secret",
			body: adminBaseConfig + `
admin:
  listen: "127.0.0.1:8090"
  token: "legacy"
  tokens:
    - {name: ops, token: "legacy", role: operator}
`,
		},
		{
			name: "invalid role",
			body: adminBaseConfig + `
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - {name: ops, token: "ops", role: admin}
`,
		},
		{
			name: "zero idempotency ttl",
			body: adminBaseConfig + `
admin:
  listen: "127.0.0.1:8090"
  idempotency_ttl: "0s"
`,
		},
		{
			name: "invalid idempotency ttl",
			body: adminBaseConfig + `
admin:
  listen: "127.0.0.1:8090"
  idempotency_ttl: "soon"
`,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadConfig(writeConfigFile(t, tt.body))
			if tt.ok && err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			if !tt.ok && err == nil {
				t.Fatal("LoadConfig should fail")
			}
		})
	}
}
