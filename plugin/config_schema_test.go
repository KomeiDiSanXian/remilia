package plugin

import (
	"context"
	"maps"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func sampleConfigSchema() []ConfigField {
	return []ConfigField{
		{Key: "name", Type: ConfigTypeString, Required: true, Description: "名称"},
		{Key: "limit", Type: ConfigTypeInt, Default: 10},
		{Key: "ratio", Type: ConfigTypeFloat},
		{Key: "enabled", Type: ConfigTypeBool, Default: true},
		{Key: "timeout", Type: ConfigTypeDuration, Default: "5s"},
		{Key: "tags", Type: ConfigTypeStringList},
		{Key: "extra", Type: ConfigTypeAny},
	}
}

func TestValidateConfig(t *testing.T) {
	tests := []struct {
		name    string
		raw     map[string]any
		want    map[string]any
		wantErr string
	}{
		{
			name: "defaults are filled",
			raw:  map[string]any{"name": "x"},
			want: map[string]any{"name": "x", "limit": 10, "enabled": true, "timeout": "5s"},
		},
		{
			name: "int accepts integral float",
			raw:  map[string]any{"name": "x", "limit": float64(7)},
			want: map[string]any{"name": "x", "limit": 7, "enabled": true, "timeout": "5s"},
		},
		{
			name: "float accepts int",
			raw:  map[string]any{"name": "x", "ratio": 3},
			want: map[string]any{"name": "x", "limit": 10, "ratio": float64(3), "enabled": true, "timeout": "5s"},
		},
		{
			name: "string list normalizes any slice",
			raw:  map[string]any{"name": "x", "tags": []any{"a", "b"}},
			want: map[string]any{"name": "x", "limit": 10, "enabled": true, "timeout": "5s", "tags": []string{"a", "b"}},
		},
		{
			name: "null value falls back to default",
			raw:  map[string]any{"name": "x", "limit": nil},
			want: map[string]any{"name": "x", "limit": 10, "enabled": true, "timeout": "5s"},
		},
		{
			name: "any accepts unknown shape",
			raw:  map[string]any{"name": "x", "extra": map[string]any{"a": 1}},
			want: map[string]any{"name": "x", "limit": 10, "enabled": true, "timeout": "5s", "extra": map[string]any{"a": 1}},
		},
		{
			name:    "unknown key",
			raw:     map[string]any{"name": "x", "typo": 1},
			wantErr: `unknown config key(s) "typo" (allowed:`,
		},
		{
			name:    "missing required",
			raw:     map[string]any{"limit": 1},
			wantErr: `required config key "name" is missing`,
		},
		{
			name:    "wrong string type",
			raw:     map[string]any{"name": 42},
			wantErr: `config key "name": expected string, got int`,
		},
		{
			name:    "fractional int rejected",
			raw:     map[string]any{"name": "x", "limit": 1.5},
			wantErr: `config key "limit": expected int, got float64`,
		},
		{
			name:    "invalid duration",
			raw:     map[string]any{"name": "x", "timeout": "soon"},
			wantErr: `config key "timeout": invalid duration "soon"`,
		},
		{
			name:    "list element must be string",
			raw:     map[string]any{"name": "x", "tags": []any{"a", 2}},
			wantErr: `config key "tags": element 1: expected string, got int`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawBefore := make(map[string]any, len(tc.raw))
			maps.Copy(rawBefore, tc.raw)
			got, err := ValidateConfig(sampleConfigSchema(), tc.raw)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateConfig: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("config = %#v, want %#v", got, tc.want)
			}
			// 原始 map 不得被修改（多个 Host 共享同一份配置会并发校验）。
			if !reflect.DeepEqual(tc.raw, rawBefore) {
				t.Fatalf("raw config was mutated: %#v, want %#v", tc.raw, rawBefore)
			}
		})
	}
}

func TestValidateConfigDoesNotAliasRaw(t *testing.T) {
	raw := map[string]any{"name": "x"}
	got, err := ValidateConfig(sampleConfigSchema(), raw)
	if err != nil {
		t.Fatalf("ValidateConfig: %v", err)
	}
	got["name"] = "mutated"
	if raw["name"] != "x" {
		t.Fatalf("validated config aliases raw map: %#v", raw)
	}
	if _, exists := raw["limit"]; exists {
		t.Fatalf("default leaked into raw config: %#v", raw)
	}
}

func TestValidateConfigNormalizesDefaults(t *testing.T) {
	schema := []ConfigField{
		{Key: "limit", Type: ConfigTypeInt, Default: float64(3)},
		{Key: "tags", Type: ConfigTypeStringList, Default: []any{"a", "b"}},
	}
	got, err := ValidateConfig(schema, nil)
	if err != nil {
		t.Fatalf("ValidateConfig: %v", err)
	}
	if limit, ok := got["limit"].(int); !ok || limit != 3 {
		t.Fatalf("limit = %#v (%T), want int 3", got["limit"], got["limit"])
	}
	if tags, ok := got["tags"].([]string); !ok || len(tags) != 2 || tags[0] != "a" {
		t.Fatalf("tags = %#v (%T), want []string{a b}", got["tags"], got["tags"])
	}
}

func TestValidateConfigEmptySchemaPassesThrough(t *testing.T) {
	raw := map[string]any{"anything": 1}
	got, err := ValidateConfig(nil, raw)
	if err != nil {
		t.Fatalf("ValidateConfig: %v", err)
	}
	if !reflect.DeepEqual(got, raw) {
		t.Fatalf("config = %#v, want %#v", got, raw)
	}
}

func TestValidateConfigSchemaDefinition(t *testing.T) {
	tests := []struct {
		name    string
		schema  []ConfigField
		wantErr string
	}{
		{name: "empty key", schema: []ConfigField{{Key: " ", Type: ConfigTypeString}}, wantErr: "empty key"},
		{
			name:    "duplicate key",
			schema:  []ConfigField{{Key: "a", Type: ConfigTypeString}, {Key: "a", Type: ConfigTypeInt}},
			wantErr: `duplicate key "a"`,
		},
		{name: "unknown type", schema: []ConfigField{{Key: "a", Type: "maps"}}, wantErr: `unknown config type "maps"`},
		{
			name:    "required with default",
			schema:  []ConfigField{{Key: "a", Type: ConfigTypeInt, Required: true, Default: 1}},
			wantErr: "required field must not declare a default",
		},
		{
			name:    "bad default type",
			schema:  []ConfigField{{Key: "a", Type: ConfigTypeInt, Default: "1"}},
			wantErr: `config key "a": expected int, got string`,
		},
		{name: "v1 []string alias", schema: []ConfigField{{Key: "a", Type: "[]string"}}},
		{name: "v1 float64 alias", schema: []ConfigField{{Key: "a", Type: "float64"}}},
		{name: "v1 map alias", schema: []ConfigField{{Key: "a", Type: "map"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConfigSchema(tc.schema)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestRegistryRejectsInvalidConfigSchema(t *testing.T) {
	reg := NewRegistry()
	err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest:     testManifest("bad-schema", ScopeAccount),
			ConfigSchema: []ConfigField{{Key: "x", Type: "not-a-type"}},
		}
	})
	if err == nil || !strings.Contains(err.Error(), "unknown config type") {
		t.Fatalf("Register err = %v, want schema error", err)
	}
}

func TestHostRejectsBadConfigBeforeSetup(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var setups, activates atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest:     testManifest("conf", ScopeAccount),
			ConfigSchema: []ConfigField{{Key: "mode", Type: ConfigTypeString, Required: true}},
			Setup: func(*Context) (any, error) {
				setups.Add(1)
				return "conf", nil
			},
			Activate: func(*Context) error {
				activates.Add(1)
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Config:   map[string]map[string]any{"conf": {"mode": 42}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	err = h.Start(ctx)
	if err == nil || !strings.Contains(err.Error(), `plugin: config "conf"`) {
		t.Fatalf("Start err = %v, want config error", err)
	}
	if setups.Load() != 0 || activates.Load() != 0 {
		t.Fatalf("setups=%d activates=%d, want 0/0", setups.Load(), activates.Load())
	}
	if _, ok := h.Get("conf"); ok {
		t.Fatal("bad config must not produce an instance")
	}
}

func TestHostRejectsUnknownConfigKey(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest:     testManifest("conf", ScopeAccount),
			ConfigSchema: []ConfigField{{Key: "mode", Type: ConfigTypeString}},
			Setup:        func(*Context) (any, error) { return "conf", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Config:   map[string]map[string]any{"conf": {"mode": "fast", "mdoe": "typo"}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err == nil || !strings.Contains(err.Error(), `unknown config key(s) "mdoe"`) {
		t.Fatalf("Start err = %v, want unknown key error", err)
	}
}

func TestHostAppliesConfigDefaultsAndKeepsReservedKeys(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var seen map[string]any
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("conf", ScopeAccount),
			ConfigSchema: []ConfigField{
				{Key: "limit", Type: ConfigTypeInt, Default: 5},
				{Key: "timeout", Type: ConfigTypeDuration, Default: "2s"},
			},
			Setup: func(pctx *Context) (any, error) {
				seen = pctx.Config
				return "conf", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		// enabled 是配置层保留键，不参与未知键校验，但插件仍能读到。
		Config: map[string]map[string]any{"conf": {"enabled": false}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if got := seen["limit"]; got != 5 {
		t.Fatalf("limit = %#v, want 5", got)
	}
	if got := seen["timeout"]; got != "2s" {
		t.Fatalf("timeout = %#v, want 2s", got)
	}
	if got, ok := seen["enabled"].(bool); !ok || got {
		t.Fatalf("enabled = %#v, want false", seen["enabled"])
	}
}
