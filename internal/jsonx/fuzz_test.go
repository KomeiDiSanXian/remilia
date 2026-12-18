package jsonx

import (
	"bytes"
	"testing"
	"time"
)

func FuzzJSONDurationAndRawRoundTrip(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"d":1500000000,"r":{"b":2,"a":1},"n":7}`),
		[]byte(`{"d":"1h2m3s","r":[1,2,3],"n":-1}`),
		[]byte(`{"d":"-500ms","r":"text","n":0}`),
		[]byte(`{"d":"bad","r":null,"n":1}`),
		[]byte(`{"d":null,"r":true,"n":2}`),
		[]byte(`{"d":9223372036854775807,"r":1.5e3,"n":9}`),
		[]byte(`{"d":"2562047h47m16.854775807s","r":"\u0000\ud800","n":3}`),
		[]byte(`{"d":"1s","d":"2s","r":{},"n":1}`),
		[]byte(`{"d":`),
		[]byte(`[]`),
		[]byte(`null`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		var payload struct {
			D time.Duration `json:"d"`
			R RawMessage    `json:"r"`
			N int           `json:"n"`
		}
		if err := Unmarshal(data, &payload); err != nil {
			return
		}
		if len(payload.R) > 0 && !payload.R.IsValid() {
			t.Fatalf("accepted invalid RawMessage: %q", payload.R)
		}
		raw1, err := Marshal(payload)
		if err != nil {
			t.Fatalf("Marshal(decoded payload): %v", err)
		}
		raw2, err := Marshal(payload)
		if err != nil {
			t.Fatalf("Marshal second time: %v", err)
		}
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("JSON encoding is not deterministic:\n%s\n%s", raw1, raw2)
		}
		var round struct {
			D time.Duration `json:"d"`
			R RawMessage    `json:"r"`
			N int           `json:"n"`
		}
		if err := Unmarshal(raw1, &round); err != nil {
			t.Fatalf("round-trip Unmarshal: %v\n%s", err, raw1)
		}
		if round.D != payload.D || round.N != payload.N {
			t.Fatalf("round-trip mismatch: got %+v want %+v", round, payload)
		}
	})

	_ = time.Duration(0)
}

func TestJSONXMarshalIndentDeterministic(t *testing.T) {
	for _, v := range []any{
		map[string]any{"z": 1, "a": []any{true, nil, "x"}},
		struct {
			B int `json:"b"`
			A int `json:"a"`
		}{B: 2, A: 1},
	} {
		first, err := MarshalIndent(v)
		if err != nil {
			t.Fatalf("MarshalIndent: %v", err)
		}
		second, err := MarshalIndent(v)
		if err != nil {
			t.Fatalf("MarshalIndent second: %v", err)
		}
		if !bytes.Equal(first, second) {
			t.Fatalf("MarshalIndent not deterministic:\n%s\n%s", first, second)
		}
		var out map[string]any
		if err := Unmarshal(first, &out); err != nil {
			t.Fatalf("indented output invalid: %v\n%s", err, first)
		}
	}
}
