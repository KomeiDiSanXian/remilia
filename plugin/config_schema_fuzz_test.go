package plugin

import (
	"bytes"
	"math"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

var fuzzConfigSchema = []ConfigField{
	{Key: "mode", Type: ConfigTypeString, Required: true},
	{Key: "count", Type: ConfigTypeInt, Default: 3},
	{Key: "ratio", Type: ConfigTypeFloat, Default: 1.5},
	{Key: "enabled", Type: ConfigTypeBool, Default: false},
	{Key: "timeout", Type: ConfigTypeDuration, Default: "10s"},
	{Key: "tags", Type: ConfigTypeStringList, Default: []any{"a", "b"}},
	{Key: "extra", Type: ConfigTypeAny},
}

var fuzzConfigRaw = map[string]any{
	"mode":    "fast",
	"count":   4,
	"ratio":   2.5,
	"enabled": true,
	"timeout": "5s",
	"tags":    []any{"x", "y"},
	"extra":   map[string]any{"nested": []any{1, "two", true}},
}

func FuzzPluginConfigSchemaValidation(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"mode":"fast","count":4,"ratio":2.5,"enabled":true,"timeout":"5s","tags":["x","y"],"extra":{"k":1}}`),
		[]byte(`{"mode":"fast"}`),
		[]byte(`{"mode":"fast","count":3.5}`),
		[]byte(`{"mode":"fast","count":9.9e18,"ratio":"bad","enabled":false,"timeout":"1h","tags":["a",1]}`),
		[]byte(`{"mode":"fast","count":9223372036854775808}`),
		[]byte(`{"mode":"fast","count":-9223372036854775808}`),
		[]byte(`{"mode":"fast","count":9223372036854774784}`),
		[]byte(`{"mode":"fast","count":-9223372036854775808,"timeout":"0s"}`),
		[]byte(`{"mode":"fast","timeout":123,"extra":null}`),
		[]byte(`{"mode":"fast","unknown":true}`),
		[]byte(`{"count":1}`),
		[]byte(`{}`),
		[]byte(`null`),
		[]byte(`[]`),
		[]byte(`[{"Key":"mode","Type":"string","Required":true},{"Key":"count","Type":"float64","Default":2}]`),
		[]byte(`[{"Key":"x","Type":"[]string","Default":["a","b"]},{"Key":"x","Type":"string"}]`),
		[]byte(`[{"Key":"","Type":"string"}]`),
		[]byte(`[{"Key":"x","Type":"unknown"}]`),
		[]byte(`[{"Key":"x","Type":"string","Required":true,"Default":"v"}]`),
		[]byte(`[{"Key":"x","Type":"int","Default":"bad"}]`),
		[]byte(`[{"Key":"x","Type":"int","Default":9223372036854775808}]`),
		[]byte(`[{"Key":"x","Type":"int","Default":-9223372036854775808}]`),
		[]byte(`[{"Key":"d","Type":"duration","Default":"10s"}]`),
		[]byte(`[{"Key":"l","Type":"string_list","Default":["a",1]}]`),
		[]byte(`{`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
			var schema []ConfigField
			if err := jsonx.Unmarshal(data, &schema); err != nil {
				return
			}
			before, err := jsonx.Marshal(fuzzConfigRaw)
			if err != nil {
				t.Fatalf("Marshal fixed raw: %v", err)
			}
			out1, err1 := ValidateConfig(schema, fuzzConfigRaw)
			after, err := jsonx.Marshal(fuzzConfigRaw)
			if err != nil {
				t.Fatalf("Marshal fixed raw after: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("ValidateConfig mutated caller raw map:\n%s\n%s", before, after)
			}
			out2, err2 := ValidateConfig(schema, fuzzConfigRaw)
			if (err1 == nil) != (err2 == nil) {
				t.Fatalf("ValidateConfig not deterministic: %v vs %v", err1, err2)
			}
			if err1 != nil {
				if out1 != nil || out2 != nil {
					t.Fatalf("failed ValidateConfig returned non-nil output: %+v / %+v", out1, out2)
				}
				return
			}
			raw1, err := jsonx.Marshal(out1)
			if err != nil {
				t.Fatalf("Marshal(schema result): %v", err)
			}
			raw2, err := jsonx.Marshal(out2)
			if err != nil {
				t.Fatalf("Marshal(schema result) second: %v", err)
			}
			if !bytes.Equal(raw1, raw2) {
				t.Fatalf("ValidateConfig output not deterministic:\n%s\n%s", raw1, raw2)
			}
			return
		}
		var raw map[string]any
		if err := jsonx.Unmarshal(data, &raw); err != nil {
			return
		}
		before, err := jsonx.Marshal(raw)
		if err != nil {
			t.Fatalf("Marshal raw: %v", err)
		}
		out1, err1 := ValidateConfig(fuzzConfigSchema, raw)
		after, err := jsonx.Marshal(raw)
		if err != nil {
			t.Fatalf("Marshal raw after: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("ValidateConfig mutated caller raw map:\n%s\n%s", before, after)
		}
		out2, err2 := ValidateConfig(fuzzConfigSchema, raw)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("ValidateConfig not deterministic: %v vs %v", err1, err2)
		}
		if err1 != nil {
			if out1 != nil || out2 != nil {
				t.Fatalf("failed ValidateConfig returned non-nil output: %+v / %+v", out1, out2)
			}
			return
		}
		if countValue, ok := raw["count"].(float64); ok {
			minInt := float64(math.MinInt)
			if math.IsNaN(countValue) || math.IsInf(countValue, 0) || countValue != math.Trunc(countValue) {
				t.Fatalf("ValidateConfig accepted non-integral count %v", countValue)
			}
			if countValue < minInt || countValue >= -minInt {
				t.Fatalf("ValidateConfig accepted out-of-range int float64 %v", countValue)
			}
			gotCount, ok := out1["count"].(int)
			if !ok || float64(gotCount) != countValue {
				t.Fatalf("count = %#v (%T), want exact int %v", out1["count"], out1["count"], countValue)
			}
		}
		allowed := make(map[string]bool, len(fuzzConfigSchema))
		for _, field := range fuzzConfigSchema {
			allowed[field.Key] = true
		}
		for key := range out1 {
			if !allowed[key] {
				t.Fatalf("ValidateConfig kept unknown key %q", key)
			}
		}
		if _, ok := out1["mode"]; !ok {
			t.Fatalf("required key missing from output: %+v", out1)
		}
		if _, ok := out1["mode"].(string); !ok {
			t.Fatalf("mode not coerced to string: %#v", out1["mode"])
		}
		raw1, err := jsonx.Marshal(out1)
		if err != nil {
			t.Fatalf("Marshal(result): %v", err)
		}
		raw2, err := jsonx.Marshal(out2)
		if err != nil {
			t.Fatalf("Marshal(result) second: %v", err)
		}
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("ValidateConfig output not deterministic:\n%s\n%s", raw1, raw2)
		}
	})
}
