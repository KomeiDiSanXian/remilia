package plugin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigSchemaEnumPatternRangeAndSecret(t *testing.T) {
	secretSentinel := "super-secret-value-425"
	schema := []ConfigField{
		{Key: "mode", Type: ConfigTypeString, Enum: []string{"fast", "safe"}},
		{Key: "retries", Type: ConfigTypeInt, Min: new(float64(0)), Max: new(float64(3))},
		{Key: "ratio", Type: ConfigTypeFloat, Min: new(0.0), Max: new(1.0)},
		{Key: "name", Type: ConfigTypeString, Pattern: `^[a-z][a-z0-9_-]*$`, Min: new(float64(2)), Max: new(float64(8))},
		{Key: "aliases", Type: ConfigTypeStringList, Pattern: `^[a-z]+$`, Min: new(float64(1)), Max: new(float64(2))},
		{Key: "token", Type: ConfigTypeSecret, Pattern: `^tok-[0-9]+$`, Secret: true},
	}
	valid, err := ValidateConfig(schema, map[string]any{
		"mode": "fast", "retries": 3, "ratio": 1, "name": "abcde", "aliases": []any{"ab", "cd"}, "token": "tok-123",
	})
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if valid["token"] != "tok-123" {
		t.Fatalf("validated secret = %#v", valid["token"])
	}
	// 边界值必须被接受（闭区间）。
	for _, raw := range []map[string]any{
		{"mode": "fast", "retries": 0, "ratio": 0.0, "name": "ab", "aliases": []any{"x"}},
		{"mode": "safe", "retries": 3, "ratio": 1.0, "name": "abcdefgh", "aliases": []any{"x", "y"}},
	} {
		if _, err := ValidateConfig(schema, raw); err != nil {
			t.Fatalf("boundary config rejected: %v", err)
		}
	}
	cases := []struct {
		name   string
		raw    map[string]any
		want   string
		forbid string
	}{
		{name: "enum reject", raw: map[string]any{"mode": "turbo"}, want: `config key "mode": value "turbo" is not one of [fast, safe]`},
		{name: "int below min", raw: map[string]any{"retries": -1}, want: `config key "retries": value "-1" is less than minimum 0`},
		{name: "int above max", raw: map[string]any{"retries": 4}, want: `config key "retries": value "4" is greater than maximum 3`},
		{name: "float above max", raw: map[string]any{"ratio": 1.5}, want: `config key "ratio": value "1.5" is greater than maximum 1`},
		{name: "string too short", raw: map[string]any{"name": "a"}, want: `config key "name": length 1 is less than minimum 2`},
		{name: "string too long", raw: map[string]any{"name": "abcdefghi"}, want: `config key "name": length 9 is greater than maximum 8`},
		{name: "pattern reject", raw: map[string]any{"name": "Bad"}, want: `config key "name": value "Bad" does not match pattern`},
		{name: "list min", raw: map[string]any{"aliases": []any{}}, want: `config key "aliases": list length 0 is less than minimum 1`},
		{name: "list max", raw: map[string]any{"aliases": []any{"a", "b", "c"}}, want: `config key "aliases": list length 3 is greater than maximum 2`},
		{name: "list element pattern", raw: map[string]any{"aliases": []any{"ok", "Bad"}}, want: `config key "aliases": element 1: value "Bad" does not match pattern`},
		{
			name:   "secret pattern mismatch redacted",
			raw:    map[string]any{"token": secretSentinel},
			want:   `config key "token": value "[REDACTED]" does not match pattern`,
			forbid: secretSentinel,
		},
		{
			name:   "secret enum mismatch redacted",
			raw:    map[string]any{"token": secretSentinel},
			want:   `config key "token": value "[REDACTED]"`,
			forbid: secretSentinel,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "secret enum mismatch redacted" {
				// 使用另一份带 enum 的 secret schema 验证 enum 错误脱敏。
				enumSchema := []ConfigField{{Key: "token", Type: ConfigTypeSecret, Enum: []string{"tok-1"}}}
				_, err := ValidateConfig(enumSchema, tc.raw)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want %q", err, tc.want)
				}
				if strings.Contains(err.Error(), secretSentinel) {
					t.Fatalf("secret leaked in error: %v", err)
				}
				return
			}
			_, err := ValidateConfig(schema, tc.raw)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if tc.forbid != "" && strings.Contains(err.Error(), tc.forbid) {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}
}

func TestConfigSchemaFilePathAndSecretDurationRedaction(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	schema := []ConfigField{
		{Key: "data_file", Type: ConfigTypeFilePath, MustExist: true},
		{Key: "api_token", Type: ConfigTypeSecret},
		{Key: "legacy_secret", Type: ConfigTypeDuration, Secret: true},
	}
	got, err := ValidateConfig(schema, map[string]any{"data_file": file})
	if err != nil {
		t.Fatalf("valid file path rejected: %v", err)
	}
	if got["data_file"] != file {
		t.Fatalf("data_file = %#v", got["data_file"])
	}
	cases := []struct {
		name string
		raw  map[string]any
		want string
	}{
		{name: "empty path", raw: map[string]any{"data_file": " "}, want: "expected non-empty file path"},
		{name: "control path", raw: map[string]any{"data_file": "bad\x00path"}, want: "invalid control characters"},
		{name: "dot path", raw: map[string]any{"data_file": "."}, want: "must name a file"},
		{name: "missing path", raw: map[string]any{"data_file": filepath.Join(dir, "missing.txt")}, want: "does not exist"},
		{name: "directory path", raw: map[string]any{"data_file": dir}, want: "is a directory"},
		{name: "secret duration redacted", raw: map[string]any{"legacy_secret": "not-a-duration-secret"}, want: "invalid duration [REDACTED]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateConfig(schema, tc.raw)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			for _, value := range tc.raw {
				if s, ok := value.(string); ok && s == "not-a-duration-secret" && strings.Contains(err.Error(), s) {
					t.Fatalf("secret duration leaked: %v", err)
				}
			}
		})
	}
	// secret file_path 错误不泄漏路径值
	secretPathSchema := []ConfigField{{Key: "credential_file", Type: ConfigTypeFilePath, Secret: true, MustExist: true}}
	secretPath := filepath.Join(dir, "very-secret-missing-file.pem")
	_, err = ValidateConfig(secretPathSchema, map[string]any{"credential_file": secretPath})
	if err == nil || !strings.Contains(err.Error(), "[REDACTED]") || strings.Contains(err.Error(), "very-secret-missing-file") {
		t.Fatalf("secret file path error = %v", err)
	}
}

func TestConfigSchemaConditionalRequiredAndWhen(t *testing.T) {
	schema := []ConfigField{
		{Key: "mode", Type: ConfigTypeString, Default: "local", Enum: []string{"local", "remote", "webhook"}},
		{Key: "endpoint", Type: ConfigTypeString, Pattern: `^https://`, RequiredIf: &ConfigCondition{Key: "mode", Op: "equals", Value: "remote"}},
		{Key: "secret", Type: ConfigTypeSecret, RequiredIf: &ConfigCondition{Key: "mode", Op: "in", Values: []any{"webhook", "remote"}}},
		{Key: "retry", Type: ConfigTypeInt, Min: new(float64(1)), Max: new(float64(5)), When: &ConfigCondition{Key: "mode", Op: "not_equals", Value: "local"}},
	}
	if _, err := ValidateConfig(schema, map[string]any{"mode": "local", "retry": 0}); err != nil {
		t.Fatalf("When false should skip constraints: %v", err)
	}
	if _, err := ValidateConfig(schema, map[string]any{"mode": "remote", "endpoint": "https://example.com", "secret": "s", "retry": 5}); err != nil {
		t.Fatalf("conditional required valid config rejected: %v", err)
	}
	_, err := ValidateConfig(schema, map[string]any{"mode": "remote", "endpoint": "https://example.com"})
	if err == nil || !strings.Contains(err.Error(), `required config key "secret" is missing (required when "mode" in`) {
		t.Fatalf("conditional required error = %v", err)
	}
	_, err = ValidateConfig(schema, map[string]any{"mode": "remote"})
	if err == nil || !strings.Contains(err.Error(), `required config key "endpoint" is missing (required when "mode" equals "remote")`) {
		t.Fatalf("endpoint conditional required error = %v", err)
	}
	_, err = ValidateConfig(schema, map[string]any{"mode": "remote", "endpoint": "http://bad", "secret": "s"})
	if err == nil || !strings.Contains(err.Error(), "does not match pattern") {
		t.Fatalf("pattern error = %v", err)
	}
	_, err = ValidateConfig(schema, map[string]any{"mode": "webhook", "secret": "s", "retry": 0})
	if err == nil || !strings.Contains(err.Error(), `config key "retry": value "0" is less than minimum 1`) {
		t.Fatalf("When true constraint error = %v", err)
	}
	// empty/non_empty 条件
	emptySchema := []ConfigField{
		{Key: "prefix", Type: ConfigTypeString},
		{Key: "suffix", Type: ConfigTypeString, RequiredIf: &ConfigCondition{Key: "prefix", Op: "empty"}},
		{Key: "extra", Type: ConfigTypeString, RequiredIf: &ConfigCondition{Key: "prefix", Op: "non_empty"}},
	}
	if _, err := ValidateConfig(emptySchema, map[string]any{}); err == nil || !strings.Contains(err.Error(), `"suffix"`) {
		t.Fatalf("empty condition required error = %v", err)
	}
	if _, err := ValidateConfig(emptySchema, map[string]any{"prefix": "p"}); err == nil || !strings.Contains(err.Error(), `"extra"`) {
		t.Fatalf("non_empty condition required error = %v", err)
	}
	// Default 可满足 required_if（条件基于显式值或默认值的有效配置求值）。
	defaultSchema := []ConfigField{
		{Key: "mode", Type: ConfigTypeString, Default: "remote"},
		{Key: "endpoint", Type: ConfigTypeString, Default: "https://default.example", RequiredIf: &ConfigCondition{Key: "mode", Op: "equals", Value: "remote"}},
	}
	got, err := ValidateConfig(defaultSchema, nil)
	if err != nil {
		t.Fatalf("default satisfies required_if rejected: %v", err)
	}
	if got["endpoint"] != "https://default.example" {
		t.Fatalf("endpoint default = %#v", got["endpoint"])
	}
}

func TestConfigSchemaExtendedDefinitionRejectsInvalidMetadata(t *testing.T) {
	cases := []struct {
		name   string
		schema []ConfigField
		want   string
	}{
		{name: "bad regex", schema: []ConfigField{{Key: "a", Type: ConfigTypeString, Pattern: "["}}, want: "invalid pattern"},
		{name: "both pattern regex", schema: []ConfigField{{Key: "a", Type: ConfigTypeString, Pattern: "a", Regex: "b"}}, want: "aliases"},
		{name: "pattern wrong type", schema: []ConfigField{{Key: "a", Type: ConfigTypeInt, Pattern: "1"}}, want: "not supported"},
		{name: "enum wrong type", schema: []ConfigField{{Key: "a", Type: ConfigTypeStringList, Enum: []string{"x"}}}, want: "enum is not supported"},
		{name: "enum duplicate", schema: []ConfigField{{Key: "a", Type: ConfigTypeString, Enum: []string{"x", "x"}}}, want: "duplicate"},
		{name: "enum invalid int", schema: []ConfigField{{Key: "a", Type: ConfigTypeInt, Enum: []string{"x"}}}, want: "not a valid int"},
		{name: "min greater max", schema: []ConfigField{{Key: "a", Type: ConfigTypeInt, Min: new(float64(5)), Max: new(float64(1))}}, want: "greater than max"},
		{name: "min wrong type", schema: []ConfigField{{Key: "a", Type: ConfigTypeBool, Min: new(float64(1))}}, want: "min/max is not supported"},
		{name: "must exist wrong type", schema: []ConfigField{{Key: "a", Type: ConfigTypeString, MustExist: true}}, want: "must_exist"},
		{name: "condition unknown key", schema: []ConfigField{{Key: "a", Type: ConfigTypeString, RequiredIf: &ConfigCondition{Key: "missing"}}}, want: "unknown key"},
		{name: "condition self ref", schema: []ConfigField{{Key: "a", Type: ConfigTypeString, When: &ConfigCondition{Key: "a"}}}, want: "itself"},
		{name: "condition bad op", schema: []ConfigField{
			{Key: "a", Type: ConfigTypeString},
			{Key: "b", Type: ConfigTypeString, RequiredIf: &ConfigCondition{Key: "a", Op: "matches"}},
		}, want: "unknown condition op"},
		{name: "condition missing key", schema: []ConfigField{{Key: "a", Type: ConfigTypeString, RequiredIf: &ConfigCondition{}}}, want: "condition key is required"},
		{name: "condition in without values", schema: []ConfigField{
			{Key: "a", Type: ConfigTypeString},
			{Key: "b", Type: ConfigTypeString, RequiredIf: &ConfigCondition{Key: "a", Op: "in"}},
		}, want: "requires values"},
		{name: "default violates enum", schema: []ConfigField{{Key: "a", Type: ConfigTypeString, Default: "bad", Enum: []string{"ok"}}}, want: "invalid default"},
		{name: "default violates min", schema: []ConfigField{{Key: "a", Type: ConfigTypeInt, Default: 0, Min: new(float64(1))}}, want: "invalid default"},
		{name: "default violates pattern", schema: []ConfigField{{Key: "a", Type: ConfigTypeString, Default: "Bad", Pattern: "^[a-z]+$"}}, want: "invalid default"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfigSchema(tc.schema)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateConfigSchema error = %v, want %q", err, tc.want)
			}
		})
	}
	// 别名与 int/float/bool enum 正常。
	if err := ValidateConfigSchema([]ConfigField{
		{Key: "a", Type: ConfigTypeString, Regex: "^x$"},
		{Key: "b", Type: ConfigTypeInt, Enum: []string{"1", "2"}},
		{Key: "c", Type: "filepath"},
	}); err != nil {
		t.Fatalf("valid extended schema rejected: %v", err)
	}
}

func TestRegistryValidatePluginConfigsReportsPathAndRedactsSecret(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("secret-conf", ScopeAccount),
			ConfigSchema: []ConfigField{
				{Key: "mode", Type: ConfigTypeString, Enum: []string{"a", "b"}},
				{Key: "token", Type: ConfigTypeSecret, Pattern: `^tok-[0-9]+$`},
			},
			Setup: func(*Context) (any, error) { return "ok", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	secret := "tok-invalid-secret-value"
	err := reg.ValidatePluginConfigs(map[string]map[string]any{
		"secret-conf": {"mode": "a", "token": secret},
	})
	if err == nil {
		t.Fatal("invalid secret config accepted")
	}
	if !strings.Contains(err.Error(), `plugin: config "secret-conf"`) || !strings.Contains(err.Error(), `config key "token"`) {
		t.Fatalf("error lacks actionable path: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("secret value leaked in validation error: %v", err)
	}

	// Host 启动路径与 --check 使用同一校验语义，错误包含路径且不泄漏 secret。
	account := identityForTest()
	host, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Config: map[string]map[string]any{
			"secret-conf": {"mode": "a", "token": secret},
		},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	err = host.Start(context.Background())
	if err == nil {
		t.Fatal("Host.Start accepted invalid secret config")
	}
	if !strings.Contains(err.Error(), `plugin: config "secret-conf"`) || !strings.Contains(err.Error(), `config key "token"`) {
		t.Fatalf("Host.Start error lacks actionable path: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("Host.Start error leaked secret: %v", err)
	}
}
