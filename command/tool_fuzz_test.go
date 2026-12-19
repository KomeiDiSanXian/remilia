package command

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func FuzzCommandToolInvocation(f *testing.F) {
	def := weatherToolDefinition()
	for _, seed := range []string{
		`{"city":"Paris"}`,
		`{"city":"Paris","days":5,"verbose":true,"note":"ok"}`,
		`{"city":"Paris","delay":"NaN"}`,
		`{"city":"Paris","delay":"Inf"}`,
		`{"city":"Paris","delay":"1e30"}`,
		`{"city":"Paris","ratio":1e400}`,
		`{"city":123,"days":"x"}`,
		`{"city":"Paris","bogus":1}`,
		`[]`,
		`{broken`,
		`{"city":"` + string(make([]byte, 4096)) + `"}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 64<<10 {
			return
		}
		schema1, err1 := def.ToolSchema()
		schema2, err2 := def.ToolSchema()
		if (err1 == nil) != (err2 == nil) || string(schema1) != string(schema2) {
			t.Fatalf("ToolSchema non-deterministic: (%v,%v) %q vs %q", err1, err2, schema1, schema2)
		}
		inv1, err := def.BuildToolInvocation(jsonx.RawMessage(raw))
		if err != nil {
			return
		}
		inv2, err2 := def.BuildToolInvocation(jsonx.RawMessage(raw))
		if err2 != nil {
			t.Fatalf("BuildToolInvocation non-deterministic success/error: %v", err2)
		}
		if inv1.Name != inv2.Name || len(inv1.Args) != len(inv2.Args) || len(inv1.Flags) != len(inv2.Flags) {
			t.Fatalf("BuildToolInvocation non-deterministic output: %+v vs %+v", inv1, inv2)
		}
		if _, err := def.Bind(inv1); err != nil {
			t.Fatalf("BuildToolInvocation produced value rejected by Bind: %v", err)
		}
		if _, err := def.BindFlags(inv1); err != nil {
			t.Fatalf("BuildToolInvocation produced flags rejected by BindFlags: %v", err)
		}
	})
}
