package app

import (
	"maps"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestExternalPluginExtendedConfigSchemaYAMLAndSecretCollection(t *testing.T) {
	body := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
external_plugins:
  - name: weather
    path: ./weather.wasm
    capabilities: [config]
    config_schema:
      - key: mode
        type: string
        enum: [fast, safe]
        default: fast
      - key: retries
        type: int
        min: 1
        max: 5
        default: 3
      - key: tags
        type: string_list
        min: 1
        max: 3
      - key: api_token
        type: secret
        secret: true
        pattern: '^tok-[0-9]+$'
      - key: data_file
        type: file_path
        must_exist: false
      - key: fallback_chat
        type: string
        required_if:
          key: mode
          op: equals
          value: safe
        when:
          key: mode
          op: not_equals
          value: fast
plugins:
  weather:
    mode: safe
    api_token: "tok-12345"
    data_file: "./data.txt"
    tags: [a]
    fallback_chat: "12345"
`
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(cfg.ExternalPlugins) != 1 || len(cfg.ExternalPlugins[0].ConfigSchema) != 6 {
		t.Fatalf("schema fields = %+v", cfg.ExternalPlugins)
	}
	schema := cfg.ExternalPlugins[0].ConfigSchema
	if err := plugin.ValidateConfigSchema(schema); err != nil {
		t.Fatalf("ValidateConfigSchema: %v", err)
	}
	validated, err := plugin.ValidateConfig(schema, cfg.Plugins["weather"])
	if err != nil {
		t.Fatalf("ValidateConfig valid: %v", err)
	}
	if validated["api_token"] != "tok-12345" || validated["mode"] != "safe" {
		t.Fatalf("validated = %#v", validated)
	}
	// secret 字段值必须进入脱敏集合（错误/日志遮罩）。
	secrets := CollectConfigSecrets(cfg)
	found := false
	for _, secret := range secrets {
		if secret == "tok-12345" {
			found = true
		}
	}
	if !found {
		t.Fatalf("CollectConfigSecrets missing schema secret; got %v", secrets)
	}
	if redacted := RedactSecrets("token tok-12345 leaked", secrets); strings.Contains(redacted, "tok-12345") {
		t.Fatalf("RedactSecrets leaked plugin secret: %q", redacted)
	}
	// secret 值不满足 pattern 时错误脱敏。
	invalid := map[string]any(schemaToMap(cfg.Plugins["weather"]))
	invalid["api_token"] = "tok-invalid-secret-value"
	invalid["fallback_chat"] = "12345"
	if _, err := plugin.ValidateConfig(schema, invalid); err == nil {
		t.Fatal("invalid secret schema value accepted")
	} else {
		if !strings.Contains(err.Error(), `config key "api_token"`) || strings.Contains(err.Error(), "tok-invalid-secret-value") {
			t.Fatalf("secret validation error = %v", err)
		}
	}
}

func schemaToMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

func TestExternalPluginExtendedConfigSchemaRejectsInvalidMetadata(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
external_plugins:
  - name: weather
    path: ./weather.wasm
    config_schema:
`
	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "bad regex", body: "      - {key: a, type: string, pattern: '['}\n", want: "invalid pattern"},
		{name: "min max", body: "      - {key: a, type: int, min: 5, max: 1}\n", want: "greater than max"},
		{name: "unknown condition key", body: "      - {key: a, type: string, required_if: {key: b, value: x}}\n", want: "unknown key"},
		{name: "bad enum", body: "      - {key: a, type: int, enum: [abc]}\n", want: "not a valid int"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(base + tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseConfig error = %v, want %q", err, tc.want)
			}
		})
	}
}
