package command

import (
	"reflect"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func FuzzCommandTextParse(f *testing.F) {
	for _, seed := range []string{
		"",
		"/ping",
		"/ping hello world",
		"/mute @user 15m --reason=spam --silent",
		"/cmd -- --not-a-flag value",
		`/say "hello world" 'single' escaped\ value`,
		`/bad "unterminated`,
		`/quote "a \"b\"" trailing\`,
		"  /cmd\targ\r\n--flag",
		"//double",
		"\"\" 0",
		"\xff\xfe",
		"\x00",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, content string) {
		if len(content) > 64<<10 {
			return
		}
		for _, prefix := range []string{"", "/", "!!"} {
			inv, ok := Parse(content, prefix)
			if !ok {
				if !reflect.DeepEqual(inv, Invocation{}) {
					t.Fatalf("Parse(%q, %q) rejected but returned non-zero %+v", content, prefix, inv)
				}
				continue
			}
			if inv.Name == "" {
				t.Fatalf("Parse(%q, %q) accepted empty command name: %+v", content, prefix, inv)
			}
			again, ok2 := Parse(content, prefix)
			if !ok2 || !reflect.DeepEqual(inv, again) {
				t.Fatalf("Parse is not deterministic for %q prefix %q: %+v vs %+v ok=%v", content, prefix, inv, again, ok2)
			}
			if len(inv.Args) > 0 && inv.Sub != inv.Args[0] {
				t.Fatalf("Sub = %q, want first arg %q", inv.Sub, inv.Args[0])
			}
			for name := range inv.BoolFlags {
				if !inv.BoolFlags[name] {
					t.Fatalf("BoolFlags[%q] = false", name)
				}
				if _, present := inv.Flags[name]; !present {
					t.Fatalf("BoolFlags[%q] has no Flags entry", name)
				}
			}
		}
	})
}

// TestCommandParseRejectsEmptyQuotedName is the deterministic regression for
// the empty-name invocation found while fuzzing #403: a leading quoted empty
// token was accepted as a command with Name="".
func TestCommandParseRejectsEmptyQuotedName(t *testing.T) {
	for _, input := range []string{`"" 0`, `  "" arg`, `'' arg`} {
		inv, ok := Parse(input, "")
		if ok || inv.Name != "" {
			t.Fatalf("Parse(%q) = %+v ok=%v, want rejected empty name", input, inv, ok)
		}
	}
	inv, ok := Parse(`/cmd "" 0`, "/")
	if !ok || inv.Name != "cmd" || len(inv.Args) != 2 || inv.Args[0] != "" || inv.Args[1] != "0" {
		t.Fatalf("quoted empty argument = %+v ok=%v", inv, ok)
	}
}

func FuzzCommandDefinitionBind(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"definition":{"name":"remind","arguments":[{"name":"target","type":"user","required":true},{"name":"count","type":"int","default":"1","min":1,"max":10},{"name":"delay","type":"duration","default":"5m"}]},"invocation":{"name":"remind","args":["@alice","3","10s"]}}`),
		[]byte(`{"definition":{"name":"mode","arguments":[{"name":"m","choices":["fast","slow"],"required":true}]},"invocation":{"name":"mode","args":["turbo"]}}`),
		[]byte(`{"definition":{"name":"code","arguments":[{"name":"c","pattern":"^[a-z]+$","required":true}]},"invocation":{"name":"code","args":["ab1"]}}`),
		[]byte(`{"definition":{"name":"both","arguments":[{"name":"x","type":"int","min":5,"max":1}]},"invocation":{"name":"both","args":["3"]}}`),
		[]byte(`{"definition":{"name":"bad","arguments":[{"name":"x","type":"int","pattern":"["}]},"invocation":{"name":"bad","args":["3"]}}`),
		[]byte(`{"definition":{"name":"optfirst","arguments":[{"name":"a"},{"name":"b","type":"bool","required":true}]},"invocation":{"name":"optfirst","args":["1","true"]}}`),
		[]byte(`{"definition":{"name":"extra","arguments":[{"name":"a"}]},"invocation":{"name":"extra","args":["1","2"]}}`),
		[]byte(`{"definition":{"name":" "},"invocation":{"name":" ","args":["x"]}}`),
		[]byte(`{"definition":{"name":"dur","arguments":[{"name":"d","type":"duration","required":true}]},"invocation":{"name":"dur","args":["NaN"]}}`),
		[]byte(`{`),
		[]byte(`null`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		var wire struct {
			Definition Definition `json:"definition"`
			Invocation Invocation `json:"invocation"`
		}
		if err := jsonx.Unmarshal(data, &wire); err != nil {
			return
		}
		// Definition.Validate must be deterministic and safe on arbitrary JSON.
		verr1 := wire.Definition.Validate()
		verr2 := wire.Definition.Validate()
		if (verr1 == nil) != (verr2 == nil) {
			t.Fatalf("Definition.Validate not deterministic: %v vs %v", verr1, verr2)
		}
		bound, err := wire.Definition.Bind(wire.Invocation)
		if err != nil {
			if bound.Validated() {
				t.Fatalf("Bind returned validated bound with error %v: %+v", err, bound)
			}
			return
		}
		if verr1 != nil {
			t.Fatalf("Bind accepted invalid definition (%v): %+v", verr1, wire.Definition)
		}
		if !bound.Validated() {
			t.Fatal("successful Bind did not mark Bound validated")
		}
		if bound.Len() != len(wire.Definition.Arguments) {
			t.Fatalf("Bound.Len = %d, want %d", bound.Len(), len(wire.Definition.Arguments))
		}
		pos := bound.Positional()
		if len(pos) != len(wire.Definition.Arguments) {
			t.Fatalf("Positional len = %d, want %d", len(pos), len(wire.Definition.Arguments))
		}
		for i, v := range pos {
			at, ok := bound.At(i)
			if !ok || !reflect.DeepEqual(at, v) {
				t.Fatalf("At(%d) = %+v ok=%v, want %+v", i, at, ok, v)
			}
			looked, ok := bound.Lookup(v.Name)
			if !ok || !reflect.DeepEqual(looked, v) {
				t.Fatalf("Lookup(%q) = %+v ok=%v, want %+v", v.Name, looked, ok, v)
			}
			if v.Name != wire.Definition.Arguments[i].Name {
				t.Fatalf("positional[%d].Name = %q, want %q", i, v.Name, wire.Definition.Arguments[i].Name)
			}
		}
	})
}
