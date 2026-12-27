package plugin_test

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type typedTestConfig struct {
	Mode        string        `yaml:"mode" plugin:"required;enum=fast,safe;description=运行模式"`
	Timeout     time.Duration `yaml:"timeout" plugin:"default=10s"`
	Retries     int           `yaml:"retries" plugin:"default=3;min=1;max=5"`
	Limit       int64         `yaml:"limit" plugin:"default=100"`
	Unsigned    uint16        `yaml:"unsigned" plugin:"default=7"`
	Ratio       float64       `yaml:"ratio" plugin:"default=0.5;min=0;max=1"`
	EnabledFlag bool          `yaml:"enabled_flag" plugin:"default=true"`
	Tags        []string      `yaml:"tags" plugin:"default=a,b;min=1;max=4"`
	APIKey      string        `yaml:"api_key" plugin:"secret;pattern=^tok-"`
	Cert        string        `yaml:"cert" plugin:"file_path;required_if=mode:equals:safe"`
	Webhook     string        `yaml:"webhook" plugin:"when=mode:not_equals:fast;pattern=^https://"`
	Maybe       *int          `yaml:"maybe"`
	Ignored     string        `yaml:"ignored" plugin:"-"`
	Any         any           `yaml:"anything"`
	MaxTokens   int           `yaml:"max_tokens"`
}

func TestSchemaForDerivesFields793(t *testing.T) {
	schema, err := plugin.SchemaFor[typedTestConfig]()
	if err != nil {
		t.Fatalf("SchemaFor: %v", err)
	}
	byKey := make(map[string]plugin.ConfigField, len(schema))
	for _, field := range schema {
		byKey[field.Key] = field
	}
	if _, ok := byKey["ignored"]; ok {
		t.Fatal("plugin:\"-\" field must be skipped")
	}
	if got := len(schema); got != 14 {
		t.Fatalf("schema fields = %d, want 14 (keys: %v)", got, schemaKeys(schema))
	}
	assertField := func(key, typ string, required, secret bool) plugin.ConfigField {
		t.Helper()
		field, ok := byKey[key]
		if !ok {
			t.Fatalf("schema missing key %q", key)
		}
		if field.Type != typ || field.Required != required || field.Secret != secret {
			t.Fatalf("field %q = type=%q required=%v secret=%v, want %q/%v/%v", key, field.Type, field.Required, field.Secret, typ, required, secret)
		}
		return field
	}
	mode := assertField("mode", plugin.ConfigTypeString, true, false)
	if mode.Description != "运行模式" || !reflect.DeepEqual(mode.Enum, []string{"fast", "safe"}) {
		t.Fatalf("mode metadata = %+v", mode)
	}
	timeout := assertField("timeout", plugin.ConfigTypeDuration, false, false)
	if timeout.Default != "10s" {
		t.Fatalf("timeout metadata = %+v", timeout)
	}
	retries := assertField("retries", plugin.ConfigTypeInt, false, false)
	if retries.Default != 3 || retries.Min == nil || *retries.Min != 1 || retries.Max == nil || *retries.Max != 5 {
		t.Fatalf("retries metadata = %+v", retries)
	}
	assertField("limit", plugin.ConfigTypeInt, false, false)
	assertField("unsigned", plugin.ConfigTypeInt, false, false)
	ratio := assertField("ratio", plugin.ConfigTypeFloat, false, false)
	if ratio.Default != 0.5 {
		t.Fatalf("ratio default = %#v", ratio.Default)
	}
	assertField("enabled_flag", plugin.ConfigTypeBool, false, false)
	tags := assertField("tags", plugin.ConfigTypeStringList, false, false)
	if !reflect.DeepEqual(tags.Default, []string{"a", "b"}) {
		t.Fatalf("tags default = %#v", tags.Default)
	}
	apiKey := assertField("api_key", plugin.ConfigTypeSecret, false, true)
	if !apiKey.IsSecret() || apiKey.Pattern != "^tok-" {
		t.Fatalf("api_key metadata = %+v", apiKey)
	}
	cert := assertField("cert", plugin.ConfigTypeFilePath, false, false)
	if cert.RequiredIf == nil || cert.RequiredIf.Key != "mode" || cert.RequiredIf.Op != "equals" || cert.RequiredIf.Value != "safe" {
		t.Fatalf("cert required_if = %+v", cert.RequiredIf)
	}
	webhook := assertField("webhook", plugin.ConfigTypeString, false, false)
	if webhook.When == nil || webhook.When.Key != "mode" || webhook.When.Op != "not_equals" || webhook.When.Value != "fast" {
		t.Fatalf("webhook when = %+v", webhook.When)
	}
	assertField("maybe", plugin.ConfigTypeInt, false, false)
	assertField("anything", plugin.ConfigTypeAny, false, false)
	assertField("max_tokens", plugin.ConfigTypeInt, false, false)

	if err := plugin.ValidateConfigSchema(schema); err != nil {
		t.Fatalf("derived schema invalid: %v", err)
	}
	if _, err := plugin.SchemaFor[*typedTestConfig](); err != nil {
		t.Fatalf("SchemaFor pointer: %v", err)
	}
}

func TestDecodeConfigDefaultsAndTypes793(t *testing.T) {
	raw := map[string]any{
		"mode":       "fast",
		"api_key":    "tok-1",
		"anything":   map[string]any{"nested": true},
		"enabled":    true, // config-layer reserved key must be tolerated
		"max_tokens": 64,
		"maybe":      9,
	}
	cfg, err := plugin.DecodeConfig[typedTestConfig](raw)
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	if cfg.Mode != "fast" || cfg.Timeout != 10*time.Second || cfg.Retries != 3 || cfg.Limit != 100 ||
		cfg.Unsigned != 7 || cfg.Ratio != 0.5 || !cfg.EnabledFlag || !reflect.DeepEqual(cfg.Tags, []string{"a", "b"}) ||
		cfg.APIKey != "tok-1" || cfg.Cert != "" || cfg.Webhook != "" || cfg.Maybe == nil || *cfg.Maybe != 9 ||
		cfg.MaxTokens != 64 {
		t.Fatalf("decoded config = %+v", cfg)
	}
	if _, ok := cfg.Any.(map[string]any); !ok {
		t.Fatalf("anything = %#v", cfg.Any)
	}
	if _, mutated := raw["timeout"]; mutated {
		t.Fatal("DecodeConfig mutated raw input")
	}

	ptr, err := plugin.DecodeConfig[*typedTestConfig](map[string]any{"mode": "fast", "api_key": "tok-2"})
	if err != nil {
		t.Fatalf("DecodeConfig pointer: %v", err)
	}
	if ptr == nil || ptr.Mode != "fast" || ptr.Maybe != nil {
		t.Fatalf("pointer config = %+v", ptr)
	}

	// Explicit values override defaults and duration/list coercion works.
	cfg, err = plugin.DecodeConfig[typedTestConfig](map[string]any{
		"mode": "safe", "api_key": "tok-3", "cert": "relative/cert.pem",
		"timeout": "45s", "retries": 5, "tags": []any{"x", "y"}, "ratio": 1,
	})
	if err != nil {
		t.Fatalf("DecodeConfig explicit: %v", err)
	}
	if cfg.Timeout != 45*time.Second || cfg.Retries != 5 || !reflect.DeepEqual(cfg.Tags, []string{"x", "y"}) || cfg.Ratio != 1 {
		t.Fatalf("explicit config = %+v", cfg)
	}
}

func TestDecodeConfigValidationParity793(t *testing.T) {
	schema := plugin.MustSchemaFor[typedTestConfig]()
	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: plugin.APIVersion,
				Name:       "typedcfg",
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			ConfigSchema: schema,
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	cases := []struct {
		name    string
		raw     map[string]any
		wantOK  bool
		wantErr string
		secret  string
	}{
		{name: "valid fast", raw: map[string]any{"mode": "fast", "api_key": "tok-1"}, wantOK: true},
		{name: "reserved enabled", raw: map[string]any{"mode": "fast", "api_key": "tok-1", "enabled": false}, wantOK: true},
		{name: "missing required", raw: map[string]any{}, wantErr: `required config key "mode" is missing`},
		{name: "unknown key", raw: map[string]any{"mode": "fast", "api_key": "tok-1", "ignored": "x"}, wantErr: "unknown config key"},
		{name: "wrong type", raw: map[string]any{"mode": "fast", "api_key": "tok-1", "retries": "many"}, wantErr: `config key "retries": expected int`},
		{name: "enum", raw: map[string]any{"mode": "slow", "api_key": "tok-1"}, wantErr: "is not one of"},
		{name: "int min", raw: map[string]any{"mode": "fast", "api_key": "tok-1", "retries": 0}, wantErr: "less than minimum"},
		{name: "int max", raw: map[string]any{"mode": "fast", "api_key": "tok-1", "retries": 6}, wantErr: "greater than maximum"},
		{name: "float finite", raw: map[string]any{"mode": "fast", "api_key": "tok-1", "ratio": math.NaN()}, wantErr: `config key "ratio": expected float`},
		{name: "list max", raw: map[string]any{"mode": "fast", "api_key": "tok-1", "tags": []string{"a", "b", "c", "d", "e"}}, wantErr: "greater than maximum"},
		{name: "secret pattern redacted", raw: map[string]any{"mode": "fast", "api_key": "plain-secret"}, wantErr: "[REDACTED]", secret: "plain-secret"},
		{name: "required_if", raw: map[string]any{"mode": "safe", "api_key": "tok-1"}, wantErr: `required config key "cert" is missing`},
		{name: "file_path non-empty", raw: map[string]any{"mode": "safe", "api_key": "tok-1", "cert": "  "}, wantErr: "expected non-empty file path"},
		{name: "when skipped pattern", raw: map[string]any{"mode": "fast", "api_key": "tok-1", "webhook": "http://insecure"}, wantOK: true},
		{name: "when active pattern", raw: map[string]any{"mode": "safe", "api_key": "tok-1", "cert": "cert.pem", "webhook": "http://insecure"}, wantErr: `does not match pattern`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, decodeErr := plugin.DecodeConfig[typedTestConfig](tc.raw)
			regErr := reg.ValidatePluginConfigs(map[string]map[string]any{"typedcfg": tc.raw})
			if (decodeErr == nil) != (regErr == nil) {
				t.Fatalf("parity mismatch: DecodeConfig err=%v, Registry.ValidatePluginConfigs err=%v", decodeErr, regErr)
			}
			if tc.wantOK {
				if decodeErr != nil {
					t.Fatalf("unexpected error: %v", decodeErr)
				}
				return
			}
			if decodeErr == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(decodeErr.Error(), tc.wantErr) {
				t.Fatalf("DecodeConfig err = %q, want substring %q", decodeErr, tc.wantErr)
			}
			if tc.secret != "" && strings.Contains(decodeErr.Error(), tc.secret) {
				t.Fatalf("secret leaked in DecodeConfig error: %v", decodeErr)
			}
		})
	}
}

func TestDecodeConfigHostSetupAndReloadParity793(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: plugin.APIVersion,
				Name:       "typedcfg",
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			ConfigSchema: plugin.MustSchemaFor[typedTestConfig](),
			Setup: func(pctx *plugin.Context) (any, error) {
				cfg, err := plugin.DecodeConfig[typedTestConfig](pctx.Config)
				if err != nil {
					return nil, err
				}
				return &cfg, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		State:    state.NewMemory(),
		Config: map[string]map[string]any{
			"typedcfg": {"mode": "fast", "api_key": "tok-1", "enabled": true},
		},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	inst, ok := host.Get("typedcfg")
	if !ok {
		t.Fatal("typedcfg instance missing")
	}
	first := inst.(*typedTestConfig)
	if first.Mode != "fast" || first.Timeout != 10*time.Second || first.Tags[0] != "a" {
		t.Fatalf("initial config = %+v", first)
	}

	bad := map[string]any{"mode": "safe", "api_key": "tok-2"} // missing cert
	if err := host.ReloadPluginConfig(ctx, "typedcfg", bad); err == nil || !strings.Contains(err.Error(), `required config key "cert"`) {
		t.Fatalf("ReloadPluginConfig bad err = %v", err)
	}
	inst, _ = host.Get("typedcfg")
	if got := inst.(*typedTestConfig); got.Mode != "fast" || got.APIKey != "tok-1" {
		t.Fatalf("failed reload changed config: %+v", got)
	}

	good := map[string]any{"mode": "safe", "api_key": "tok-3", "cert": "cert.pem", "timeout": "30s"}
	if err := host.ReloadPluginConfig(ctx, "typedcfg", good); err != nil {
		t.Fatalf("ReloadPluginConfig good: %v", err)
	}
	inst, _ = host.Get("typedcfg")
	if got := inst.(*typedTestConfig); got.Mode != "safe" || got.Timeout != 30*time.Second || got.Cert != "cert.pem" {
		t.Fatalf("reloaded config = %+v", got)
	}
}

func TestSchemaForAndMustSchemaForRejectInvalidDefinition793(t *testing.T) {
	type nested struct{ Value string }
	type unsupported struct {
		Nested nested `yaml:"nested"`
	}
	type unsupportedSlice struct {
		Values []int `yaml:"values"`
	}
	type pointerPointer struct {
		Value **string `yaml:"value"`
	}
	type badTag struct {
		Mode string `yaml:"mode" plugin:"unknown=1"`
	}
	type requiredDefault struct {
		Mode string `yaml:"mode" plugin:"required;default=fast"`
	}
	type duplicateKey struct {
		A string `yaml:"same"`
		B string `yaml:"same"`
	}
	type conditionUnknown struct {
		Mode string `yaml:"mode"`
		Cert string `yaml:"cert" plugin:"required_if=missing:equals:x"`
	}
	type conditionSelf struct {
		Mode string `yaml:"mode" plugin:"required_if=mode:equals:x"`
	}
	type embedded struct {
		typedTestConfig
		Extra string `yaml:"extra"`
	}
	type emptyConfig struct{}
	type nonStruct string

	cases := []struct {
		name string
		run  func() error
		want string
	}{
		{name: "nested struct", run: func() error { _, err := plugin.SchemaFor[unsupported](); return err }, want: "unsupported field type"},
		{name: "unsupported slice", run: func() error { _, err := plugin.SchemaFor[unsupportedSlice](); return err }, want: "unsupported field type"},
		{name: "pointer pointer", run: func() error { _, err := plugin.SchemaFor[pointerPointer](); return err }, want: "multi-level pointer"},
		{name: "unknown tag", run: func() error { _, err := plugin.SchemaFor[badTag](); return err }, want: `unknown plugin tag option "unknown"`},
		{name: "required default", run: func() error { _, err := plugin.SchemaFor[requiredDefault](); return err }, want: "required and default cannot be combined"},
		{name: "duplicate key", run: func() error { _, err := plugin.SchemaFor[duplicateKey](); return err }, want: `duplicate key "same"`},
		{name: "condition unknown", run: func() error { _, err := plugin.SchemaFor[conditionUnknown](); return err }, want: "references unknown key"},
		{name: "condition self", run: func() error { _, err := plugin.SchemaFor[conditionSelf](); return err }, want: "must not reference the field itself"},
		{name: "embedded", run: func() error { _, err := plugin.SchemaFor[embedded](); return err }, want: "embedded/anonymous"},
		{name: "empty", run: func() error { _, err := plugin.SchemaFor[emptyConfig](); return err }, want: "no exported config fields"},
		{name: "non struct", run: func() error { _, err := plugin.SchemaFor[nonStruct](); return err }, want: "want a struct"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}

	func() {
		defer func() {
			recovered := recover()
			if recovered == nil || !strings.Contains(toString(recovered), "unknown plugin tag option") {
				t.Fatalf("MustSchemaFor panic = %v, want wrapped tag error", recovered)
			}
		}()
		_ = plugin.MustSchemaFor[badTag]()
	}()

	if _, err := plugin.DecodeConfig[badTag](map[string]any{"mode": "x"}); err == nil || !strings.Contains(err.Error(), "unknown plugin tag option") {
		t.Fatalf("DecodeConfig invalid schema err = %v", err)
	}
	if _, err := plugin.DecodeConfig[nonStruct](map[string]any{}); err == nil || !strings.Contains(err.Error(), "want a struct") {
		t.Fatalf("DecodeConfig non-struct err = %v", err)
	}
}

func TestSchemaForConditionalVariantsAndJSONKeys793(t *testing.T) {
	type cfg struct {
		Mode  string `json:"mode" plugin:"required"`
		Admin string `json:"admin" plugin:"required_if=mode:in:admin,operator;when=mode:not_in:guest,banned"`
		Note  string `json:"note" plugin:"when=admin:non_empty"`
		Flag  string `json:"flag" plugin:"when=note:empty"`
	}
	schema, err := plugin.SchemaFor[cfg]()
	if err != nil {
		t.Fatalf("SchemaFor: %v", err)
	}
	byKey := map[string]plugin.ConfigField{}
	for _, f := range schema {
		byKey[f.Key] = f
	}
	ri := byKey["admin"].RequiredIf
	if ri == nil || ri.Key != "mode" || ri.Op != "in" || !reflect.DeepEqual(ri.Values, []any{"admin", "operator"}) {
		t.Fatalf("required_if = %+v", ri)
	}
	when := byKey["admin"].When
	if when == nil || when.Key != "mode" || when.Op != "not_in" || !reflect.DeepEqual(when.Values, []any{"guest", "banned"}) {
		t.Fatalf("when = %+v", when)
	}
	if byKey["note"].When == nil || byKey["note"].When.Op != "non_empty" || byKey["flag"].When == nil || byKey["flag"].When.Op != "empty" {
		t.Fatalf("conditional ops = %+v / %+v", byKey["note"].When, byKey["flag"].When)
	}
}

func schemaKeys(schema []plugin.ConfigField) []string {
	out := make([]string, 0, len(schema))
	for _, f := range schema {
		out = append(out, f.Key)
	}
	return out
}

func toString(v any) string { return fmt.Sprint(v) }
