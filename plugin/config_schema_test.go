package plugin

import (
	"context"
	"maps"
	"math"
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

// #539：ConfigTypeInt 的 float64 转换必须按 [MinInt, -MinInt) 半开范围校验，
// 在 int 边界拒绝溢出输入且接受合法边界值，避免 int(f) 回绕。
func TestValidateConfigIntFloatBoundaryNoOverflow539(t *testing.T) {
	schema := []ConfigField{{Key: "n", Type: ConfigTypeInt}}
	minInt := float64(math.MinInt)
	upperExclusive := -minInt
	maxValidFloat := math.Trunc(math.Nextafter(upperExclusive, 0))

	valid := []struct {
		name string
		in   any
		want int
	}{
		{name: "int min boundary", in: minInt, want: math.MinInt},
		{name: "largest valid float", in: maxValidFloat, want: int(maxValidFloat)},
		{name: "zero", in: float64(0), want: 0},
		{name: "negative zero", in: math.Copysign(0, -1), want: 0},
		{name: "positive float", in: float64(42), want: 42},
		{name: "int max", in: math.MaxInt, want: math.MaxInt},
		{name: "int min", in: math.MinInt, want: math.MinInt},
		{name: "int64 min", in: int64(math.MinInt), want: math.MinInt},
		{name: "uint max int", in: uint(math.MaxInt), want: math.MaxInt},
		{name: "uint64 max int", in: uint64(math.MaxInt), want: math.MaxInt},
		{name: "float32 integral", in: float32(3), want: 3},
	}
	for _, tc := range valid {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			got, err := ValidateConfig(schema, map[string]any{"n": tc.in})
			if err != nil {
				t.Fatalf("ValidateConfig(%v) = %v", tc.in, err)
			}
			n, ok := got["n"].(int)
			if !ok || n != tc.want {
				t.Fatalf("n = %#v (%T), want int %d", got["n"], got["n"], tc.want)
			}
		})
	}

	invalid := []struct {
		name string
		in   any
	}{
		{name: "2^63 boundary", in: upperExclusive},
		{name: "above exclusive upper", in: math.Nextafter(upperExclusive, math.Inf(1))},
		{name: "twice upper", in: upperExclusive * 2},
		{name: "below min by one ulp", in: math.Nextafter(minInt, math.Inf(-1))},
		{name: "twice min", in: minInt * 2},
		{name: "max float64", in: math.MaxFloat64},
		{name: "min float64", in: -math.MaxFloat64},
		{name: "nan", in: math.NaN()},
		{name: "pos inf", in: math.Inf(1)},
		{name: "neg inf", in: math.Inf(-1)},
		{name: "fraction", in: 1.5},
		{name: "negative fraction", in: -0.5},
		{name: "float32 upper boundary", in: float32(upperExclusive)},
		{name: "uint64 too large", in: uint64(math.MaxInt) + 1},
	}
	for _, tc := range invalid {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			got, err := ValidateConfig(schema, map[string]any{"n": tc.in})
			if err == nil {
				t.Fatalf("ValidateConfig(%v) accepted out-of-range value: %#v", tc.in, got)
			}
			if got != nil {
				t.Fatalf("failed ValidateConfig returned output: %#v", got)
			}
			if !strings.Contains(err.Error(), "expected int") {
				t.Fatalf("error = %v, want expected int type error", err)
			}
		})
	}

	// 默认值也走同一转换路径，越界默认值必须在 schema 编译阶段失败而不是回绕。
	for _, def := range []any{upperExclusive, math.NaN(), math.Inf(1), 1.5} {
		err := ValidateConfigSchema([]ConfigField{{Key: "n", Type: ConfigTypeInt, Default: def}})
		if err == nil || !strings.Contains(err.Error(), "invalid default") {
			t.Fatalf("default %v err = %v, want invalid default", def, err)
		}
	}

	// Registry/Host/--check 共享的 ValidatePluginConfigs 路径必须一致拒绝。
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest:     testManifest("int-conf", ScopeAccount),
			ConfigSchema: schema,
			Setup:        func(*Context) (any, error) { return "ok", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := reg.ValidatePluginConfigs(map[string]map[string]any{
		"int-conf": {"n": upperExclusive},
	}); err == nil || !strings.Contains(err.Error(), `plugin: config "int-conf"`) || !strings.Contains(err.Error(), "expected int") {
		t.Fatalf("ValidatePluginConfigs overflow err = %v", err)
	}
	if err := reg.ValidatePluginConfigs(map[string]map[string]any{
		"int-conf": {"n": minInt},
	}); err != nil {
		t.Fatalf("ValidatePluginConfigs min boundary rejected: %v", err)
	}
}

func TestValidateConfigFloatRejectsNonFinite574(t *testing.T) {
	nonFinite := []struct {
		name string
		in   any
	}{
		{name: "nan", in: math.NaN()},
		{name: "pos inf", in: math.Inf(1)},
		{name: "neg inf", in: math.Inf(-1)},
		{name: "float32 nan", in: float32(math.NaN())},
		{name: "float32 pos inf", in: float32(math.Inf(1))},
		{name: "float32 neg inf", in: float32(math.Inf(-1))},
	}
	schemas := []struct {
		name   string
		schema []ConfigField
	}{
		{name: "no bounds", schema: []ConfigField{{Key: "f", Type: ConfigTypeFloat}}},
		{name: "both bounds", schema: []ConfigField{{Key: "f", Type: ConfigTypeFloat, Min: new(float64(0)), Max: new(float64(10))}}},
		{name: "min only", schema: []ConfigField{{Key: "f", Type: ConfigTypeFloat, Min: new(float64(0))}}},
		{name: "max only", schema: []ConfigField{{Key: "f", Type: ConfigTypeFloat, Max: new(float64(10))}}},
	}
	for _, sc := range schemas {
		t.Run(sc.name, func(t *testing.T) {
			for _, tc := range nonFinite {
				got, err := ValidateConfig(sc.schema, map[string]any{"f": tc.in})
				if err == nil {
					t.Fatalf("ValidateConfig(%s) accepted non-finite value: %#v", tc.name, got)
				}
				if got != nil {
					t.Fatalf("failed ValidateConfig returned output: %#v", got)
				}
				if !strings.Contains(err.Error(), "expected float") {
					t.Fatalf("%s error = %v, want expected float", tc.name, err)
				}
			}
		})
	}

	bounded := []ConfigField{{Key: "f", Type: ConfigTypeFloat, Min: new(float64(0)), Max: new(float64(10))}}
	valid := []struct {
		name string
		in   any
		want float64
	}{
		{name: "zero", in: float64(0), want: 0},
		{name: "negative zero", in: math.Copysign(0, -1), want: 0},
		{name: "min boundary", in: float64(0), want: 0},
		{name: "max boundary", in: float64(10), want: 10},
		{name: "int coerced", in: 3, want: 3},
		{name: "float32", in: float32(2.5), want: 2.5},
		{name: "fraction", in: 5.5, want: 5.5},
	}
	for _, tc := range valid {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			got, err := ValidateConfig(bounded, map[string]any{"f": tc.in})
			if err != nil {
				t.Fatalf("ValidateConfig(%v): %v", tc.in, err)
			}
			f, ok := got["f"].(float64)
			if !ok || f != tc.want {
				t.Fatalf("f = %#v (%T), want float64 %v", got["f"], got["f"], tc.want)
			}
		})
	}
	unbounded := []ConfigField{{Key: "f", Type: ConfigTypeFloat}}
	for _, tc := range []struct {
		name string
		in   float64
	}{
		{name: "max float64", in: math.MaxFloat64},
		{name: "min float64", in: -math.MaxFloat64},
		{name: "smallest nonzero", in: math.SmallestNonzeroFloat64},
	} {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			got, err := ValidateConfig(unbounded, map[string]any{"f": tc.in})
			if err != nil {
				t.Fatalf("ValidateConfig(%v): %v", tc.in, err)
			}
			if f, ok := got["f"].(float64); !ok || f != tc.in {
				t.Fatalf("f = %#v, want %v", got["f"], tc.in)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		in      float64
		wantErr string
	}{
		{name: "below min", in: -0.1, wantErr: "less than minimum"},
		{name: "above max", in: 10.1, wantErr: "greater than maximum"},
	} {
		t.Run("out_of_range_"+tc.name, func(t *testing.T) {
			got, err := ValidateConfig(bounded, map[string]any{"f": tc.in})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || got != nil {
				t.Fatalf("ValidateConfig(%v) = %#v, %v; want %q", tc.in, got, err, tc.wantErr)
			}
		})
	}

	for _, def := range []any{math.NaN(), math.Inf(1), math.Inf(-1), float32(math.NaN())} {
		err := ValidateConfigSchema([]ConfigField{{Key: "f", Type: ConfigTypeFloat, Default: def}})
		if err == nil || !strings.Contains(err.Error(), "invalid default") {
			t.Fatalf("default %v err = %v, want invalid default", def, err)
		}
	}

	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest:     testManifest("float-574", ScopeAccount),
			ConfigSchema: bounded,
			Setup:        func(*Context) (any, error) { return "ok", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	for _, bad := range []any{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if err := reg.ValidatePluginConfigs(map[string]map[string]any{"float-574": {"f": bad}}); err == nil ||
			!strings.Contains(err.Error(), `plugin: config "float-574"`) || !strings.Contains(err.Error(), "expected float") {
			t.Fatalf("ValidatePluginConfigs(%v) err = %v, want expected float", bad, err)
		}
	}
	if err := reg.ValidatePluginConfigs(map[string]map[string]any{"float-574": {"f": 5.5}}); err != nil {
		t.Fatalf("ValidatePluginConfigs valid boundary rejected: %v", err)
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
