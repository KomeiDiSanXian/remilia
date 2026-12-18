package jsonx

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMarshalDeterministicKeyOrder 验证 map 键顺序确定、struct 字段按声明顺序输出。
// 错误实现（例如改用无序 map 迭代或混入 encoding/json v1）会导致输出随运行变化或顺序漂移。
func TestMarshalDeterministicKeyOrder(t *testing.T) {
	type ordered struct {
		Z string `json:"z"`
		A int    `json:"a"`
		M string `json:"m"`
	}

	got, err := Marshal(ordered{Z: "last", A: 1, M: "mid"})
	if err != nil {
		t.Fatalf("Marshal struct: %v", err)
	}
	if want := `{"z":"last","a":1,"m":"mid"}`; string(got) != want {
		t.Fatalf("struct Marshal = %s, want %s", got, want)
	}

	value := map[string]any{
		"b": 2,
		"a": 1,
		"C": map[string]any{"z": true, "a": nil},
	}
	const want = `{"C":{"a":null,"z":true},"a":1,"b":2}`

	// 并发重复调用验证共享 options 只读且输出稳定。
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, marshalErr := Marshal(value)
			if marshalErr != nil {
				errs <- marshalErr
				return
			}
			if string(out) != want {
				errs <- &mismatchError{got: string(out), want: want}
				return
			}
		}()
	}
	wg.Wait()
	close(errs)
	for marshalErr := range errs {
		t.Fatal(marshalErr)
	}
}

type mismatchError struct {
	got  string
	want string
}

func (e *mismatchError) Error() string {
	return "unexpected deterministic output: got " + e.got + ", want " + e.want
}

// TestMarshalIndentKeepsDeterministicOrder 验证 MarshalIndent 使用两空格缩进且字段顺序与 Marshal 一致。
func TestMarshalIndentKeepsDeterministicOrder(t *testing.T) {
	value := struct {
		B int   `json:"b"`
		A []int `json:"a"`
	}{B: 1, A: []int{2, 3}}

	got, err := MarshalIndent(value)
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	const want = "{\n  \"b\": 1,\n  \"a\": [\n    2,\n    3\n  ]\n}"
	if string(got) != want {
		t.Fatalf("MarshalIndent =\n%s\nwant:\n%s", got, want)
	}
	if strings.HasSuffix(string(got), "\n") {
		t.Fatal("MarshalIndent must not append a trailing newline")
	}

	compact, err := Marshal(value)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(compact) != `{"b":1,"a":[2,3]}` {
		t.Fatalf("Marshal = %s", compact)
	}
}

// TestDurationNumericStringAndNullForms 覆盖 duration 的纳秒数字、字符串与 null 语义。
func TestDurationNumericStringAndNullForms(t *testing.T) {
	cases := []struct {
		name string
		in   time.Duration
		want string
	}{
		{"positive", 1500 * time.Millisecond, `{"d":1500000000}`},
		{"negative", -2 * time.Second, `{"d":-2000000000}`},
		{"zero", 0, `{"d":0}`},
	}
	for _, tc := range cases {
		t.Run("marshal/"+tc.name, func(t *testing.T) {
			got, err := Marshal(struct {
				D time.Duration `json:"d"`
			}{D: tc.in})
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("Marshal = %s, want %s", got, tc.want)
			}
		})
	}

	t.Run("unmarshal numeric", func(t *testing.T) {
		var out struct {
			D time.Duration `json:"d"`
		}
		if err := Unmarshal([]byte(`{"d":1500000000}`), &out); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if out.D != 1500*time.Millisecond {
			t.Fatalf("D = %v, want 1500ms", out.D)
		}
	})

	t.Run("unmarshal string", func(t *testing.T) {
		var out struct {
			D time.Duration `json:"d"`
		}
		if err := Unmarshal([]byte(`{"d":"1h30m"}`), &out); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if out.D != 90*time.Minute {
			t.Fatalf("D = %v, want 90m", out.D)
		}
	})

	t.Run("unmarshal null keeps existing value", func(t *testing.T) {
		out := struct {
			D time.Duration `json:"d"`
		}{D: 5 * time.Second}
		if err := Unmarshal([]byte(`{"d":null}`), &out); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if out.D != 5*time.Second {
			t.Fatalf("D = %v, want 5s preserved", out.D)
		}
	})

	malformed := []struct {
		name string
		raw  string
	}{
		{"invalid duration string", `{"d":"nope"}`},
		{"unknown unit", `{"d":"1x"}`},
		{"float number", `{"d":1.5}`},
		{"boolean", `{"d":true}`},
		{"object", `{"d":{}}`},
		{"overflow", `{"d":9223372036854775808}`},
	}
	for _, tc := range malformed {
		t.Run("unmarshal error/"+tc.name, func(t *testing.T) {
			out := struct {
				D time.Duration `json:"d"`
			}{D: 7 * time.Second}
			if err := Unmarshal([]byte(tc.raw), &out); err == nil {
				t.Fatalf("Unmarshal(%s) succeeded, want error", tc.raw)
			}
			if out.D != 7*time.Second {
				t.Fatalf("failed decode mutated D to %v", out.D)
			}
		})
	}
}

// TestUnmarshalIgnoresUnknownMembersAndRejectsMalformed 验证未知成员按包契约忽略，
// 但类型错误、重复键、截断输入和非法 UTF-8 必须返回错误。
func TestUnmarshalIgnoresUnknownMembersAndRejectsMalformed(t *testing.T) {
	type nested struct {
		Known string `json:"known"`
	}
	type schema struct {
		Name   string `json:"name"`
		Nested nested `json:"nested"`
	}

	var out schema
	if err := Unmarshal([]byte(`{"name":"ok","extra":1,"nested":{"known":"yes","future":[1,2]}}`), &out); err != nil {
		t.Fatalf("Unmarshal with unknown members: %v", err)
	}
	if out.Name != "ok" || out.Nested.Known != "yes" {
		t.Fatalf("known fields not decoded: %+v", out)
	}

	malformed := []struct {
		name string
		raw  string
	}{
		{"empty", ``},
		{"truncated", `{"name":`},
		{"trailing garbage", `{"name":"ok"} {"name":"again"}`},
		{"invalid utf8", "{\"name\":\"\xff\"}"},
		{"wrong type", `{"name":42}`},
		{"duplicate key", `{"name":"a","name":"b"}`},
		{"duplicate escaped key", `{"name":"a","\u006eame":"b"}`},
		{"nested duplicate key", `{"nested":{"known":"a","known":"b"}}`},
		{"top-level array", `[]`},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			var target schema
			if err := Unmarshal([]byte(tc.raw), &target); err == nil {
				t.Fatalf("Unmarshal(%s) succeeded, want error", tc.raw)
			}
		})
	}
}

// TestUnmarshalCaseFoldedKeysAreStrict 验证 v2 默认大小写严格匹配：
// 大写的未知成员被忽略，不会覆盖精确匹配字段，也不会因大小写折叠报歧义。
func TestUnmarshalCaseFoldedKeysAreStrict(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}
	var out payload
	if err := Unmarshal([]byte(`{"name":"lower","Name":"upper","NAME":"upper2"}`), &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Name != "lower" {
		t.Fatalf("Name = %q, want lower (case-sensitive match)", out.Name)
	}

	var upperOnly payload
	if err := Unmarshal([]byte(`{"Name":"upper"}`), &upperOnly); err != nil {
		t.Fatalf("Unmarshal upper-only: %v", err)
	}
	if upperOnly.Name != "" {
		t.Fatalf("Name = %q, want empty for non-exact case", upperOnly.Name)
	}

	// map 键保持原样且仍按确定顺序输出。
	var mapsOut map[string]int
	if err := Unmarshal([]byte(`{"name":1,"Name":2}`), &mapsOut); err != nil {
		t.Fatalf("Unmarshal map: %v", err)
	}
	if len(mapsOut) != 2 || mapsOut["name"] != 1 || mapsOut["Name"] != 2 {
		t.Fatalf("map decoded = %v", mapsOut)
	}
}

// TestNilAndEmptyCollections 验证 v2 语义下 nil/空 slice 与 map 的编码和往返行为。
func TestNilAndEmptyCollections(t *testing.T) {
	type collections struct {
		NilSlice   []int          `json:"nil_slice"`
		EmptySlice []int          `json:"empty_slice"`
		NilMap     map[string]int `json:"nil_map"`
		EmptyMap   map[string]int `json:"empty_map"`
	}
	got, err := Marshal(collections{EmptySlice: []int{}, EmptyMap: map[string]int{}})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	const want = `{"nil_slice":[],"empty_slice":[],"nil_map":{},"empty_map":{}}`
	if string(got) != want {
		t.Fatalf("Marshal = %s, want %s", got, want)
	}

	var decoded collections
	if err := Unmarshal([]byte(`{"nil_slice":null,"nil_map":null,"empty_slice":[],"empty_map":{}}`), &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded.NilSlice != nil || decoded.NilMap != nil {
		t.Fatalf("null should decode to nil: %+v", decoded)
	}
	if decoded.EmptySlice == nil || len(decoded.EmptySlice) != 0 {
		t.Fatalf("[] should decode to non-nil empty slice: %#v", decoded.EmptySlice)
	}
	if decoded.EmptyMap == nil || len(decoded.EmptyMap) != 0 {
		t.Fatalf("{} should decode to non-nil empty map: %#v", decoded.EmptyMap)
	}

	type omissions struct {
		Flag   bool           `json:"flag,omitempty"`
		Count  int            `json:"count,omitempty"`
		EmptyS []int          `json:"empty_s,omitempty"`
		NilS   []int          `json:"nil_s,omitempty"`
		NilZ   []int          `json:"nil_z,omitzero"`
		EmptyZ []int          `json:"empty_z,omitzero"`
		EmptyM map[string]int `json:"empty_m,omitempty"`
	}
	omitted, err := Marshal(omissions{EmptyS: []int{}, EmptyZ: []int{}, EmptyM: map[string]int{}})
	if err != nil {
		t.Fatalf("Marshal omissions: %v", err)
	}
	// v2 语义：omitempty 只省略 null/""/{}/[]，不省略 false/0；omitzero 只省略零值 nil slice。
	if string(omitted) != `{"flag":false,"count":0,"empty_z":[]}` {
		t.Fatalf("omitempty/omitzero semantics changed: %s", omitted)
	}
}

// TestByteArrayEncoding 验证 [N]byte 以 base64 字符串编码并拒绝非法输入。
func TestByteArrayEncoding(t *testing.T) {
	type payload struct {
		Hash [4]byte `json:"hash"`
	}
	got, err := Marshal(payload{Hash: [4]byte{1, 2, 3, 4}})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(got) != `{"hash":"AQIDBA=="}` {
		t.Fatalf("Marshal [4]byte = %s, want base64 string", got)
	}

	var roundTrip payload
	if err := Unmarshal(got, &roundTrip); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if roundTrip.Hash != [4]byte{1, 2, 3, 4} {
		t.Fatalf("round-trip = %v", roundTrip.Hash)
	}

	for _, raw := range []string{
		`{"hash":"!!!!"}`,
		`{"hash":"AQID"}`,
		`{"hash":[1,2,3,4]}`,
	} {
		var out payload
		if err := Unmarshal([]byte(raw), &out); err == nil {
			t.Fatalf("Unmarshal(%s) succeeded, want error", raw)
		}
	}
}

// TestMarshalUnsupportedReturnsError 验证不可序列化类型返回错误而不是 panic 或静默输出。
func TestMarshalUnsupportedReturnsError(t *testing.T) {
	if _, err := Marshal(make(chan int)); err == nil {
		t.Fatal("Marshal(chan) succeeded, want error")
	}
	if _, err := Marshal(func() {}); err == nil {
		t.Fatal("Marshal(func) succeeded, want error")
	}
}
