package app

import (
	"os"
	"path/filepath"
	"testing"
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
