package app

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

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
