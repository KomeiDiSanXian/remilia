package command

import (
	"reflect"
	"testing"
)

func TestParseWithPrefix(t *testing.T) {
	inv, ok := Parse("/ban @alice 10 --reason='spam link' -silent", "/")
	if !ok {
		t.Fatal("Parse failed")
	}
	if inv.Name != "ban" || len(inv.Args) != 2 || inv.Args[0] != "@alice" || inv.Args[1] != "10" {
		t.Fatalf("unexpected invocation: %+v", inv)
	}
	if v, ok := inv.Flag("reason"); !ok || v != "spam link" {
		t.Fatalf("reason = %q %v", v, ok)
	}
	if !inv.BoolFlag("silent") {
		t.Fatalf("silent flag missing: %+v", inv)
	}
	if inv.Sub != "@alice" {
		t.Fatalf("sub = %q", inv.Sub)
	}
}

func TestParseRejectsMissingPrefix(t *testing.T) {
	if _, ok := Parse("ban alice", "/"); ok {
		t.Fatal("missing prefix should not parse")
	}
	if _, ok := Parse("/", "/"); ok {
		t.Fatal("empty command should not parse")
	}
}

func TestParseBareCommand(t *testing.T) {
	inv, ok := Parse("ping", "")
	if !ok || inv.Name != "ping" {
		t.Fatalf("bare parse = %+v %v", inv, ok)
	}
}

func TestParseQuotesAndNegatives(t *testing.T) {
	inv, ok := Parse(`/set "hello world" -5 --flag -- key`, "/")
	if !ok {
		t.Fatal("Parse failed")
	}
	if len(inv.Args) != 3 || inv.Args[0] != "hello world" || inv.Args[1] != "-5" || inv.Args[2] != "key" {
		t.Fatalf("args = %+v", inv.Args)
	}
	if !inv.BoolFlag("flag") {
		t.Fatalf("flag missing: %+v", inv)
	}
}

func TestParseUnterminatedQuote(t *testing.T) {
	if _, ok := Parse(`/say "oops`, "/"); ok {
		t.Fatal("unterminated quote should fail")
	}
}

// TestParseSingleTokenQuotesAndEscapesMatchWhitespace574 覆盖 #574：
// 无空白的单 token 输入也必须走引号/转义词法，而不能被快速路径原样接受。
func TestParseSingleTokenQuotesAndEscapesMatchWhitespace574(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		prefix   string
		wantOK   bool
		wantName string
		wantArgs []string
	}{
		{name: "empty quotes no prefix rejected", input: `""`, prefix: "", wantOK: false},
		{name: "empty quotes with arg rejected", input: `"" arg`, prefix: "", wantOK: false},
		{name: "quoted single token name", input: `"ping"`, prefix: "", wantOK: true, wantName: "ping"},
		{name: "quoted single token with arg", input: `"ping" arg`, prefix: "", wantOK: true, wantName: "ping", wantArgs: []string{"arg"}},
		{name: "unterminated quote single token rejected", input: `"oops`, prefix: "", wantOK: false},
		{name: "unterminated quote with arg rejected", input: `"oops arg`, prefix: "", wantOK: false},
		{name: "empty quoted prefixed command rejected", input: `/"` + `"`, prefix: "/", wantOK: false},
		{name: "empty quoted prefixed command with arg rejected", input: `/"` + `" arg`, prefix: "/", wantOK: false},
		{name: "quoted prefixed command", input: `/"ping"`, prefix: "/", wantOK: true, wantName: "ping"},
		{name: "quoted prefixed command with arg", input: `/"ping" arg`, prefix: "/", wantOK: true, wantName: "ping", wantArgs: []string{"arg"}},
		{name: "escaped single token name", input: `p\i\n\g`, prefix: "", wantOK: true, wantName: "ping"},
		{name: "escaped quote is literal", input: `\"ping\"`, prefix: "", wantOK: true, wantName: `"ping"`},
		{name: "single quotes single token", input: `'ping'`, prefix: "", wantOK: true, wantName: "ping"},
		{name: "normal bare token unchanged", input: `ping`, prefix: "", wantOK: true, wantName: "ping"},
		{name: "trailing backslash single token", input: `ping\`, prefix: "", wantOK: true, wantName: `ping\`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv, ok := Parse(tc.input, tc.prefix)
			if ok != tc.wantOK {
				t.Fatalf("Parse(%q, %q) ok = %v, want %v (inv=%+v)", tc.input, tc.prefix, ok, tc.wantOK, inv)
			}
			if !ok {
				if !reflect.DeepEqual(inv, Invocation{}) {
					t.Fatalf("rejected Parse returned non-zero %+v", inv)
				}
				return
			}
			if inv.Name != tc.wantName {
				t.Fatalf("Name = %q, want %q", inv.Name, tc.wantName)
			}
			if len(inv.Args) != len(tc.wantArgs) {
				t.Fatalf("Args = %#v, want %#v", inv.Args, tc.wantArgs)
			}
			for i, want := range tc.wantArgs {
				if inv.Args[i] != want {
					t.Fatalf("Args[%d] = %q, want %q", i, inv.Args[i], want)
				}
			}
			again, okAgain := Parse(tc.input, tc.prefix)
			if !okAgain || again.Name != inv.Name || len(again.Args) != len(inv.Args) {
				t.Fatalf("Parse not deterministic for %q: %+v vs %+v", tc.input, inv, again)
			}
		})
	}
}

func TestParseRepeatedFlagOverrideResetsBoolFlags539(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantFlags map[string]string
		wantBool  map[string]bool
		wantArgs  []string
	}{
		{
			name:      "bare then explicit false",
			input:     "/cmd --ban --ban=false",
			wantFlags: map[string]string{"ban": "false"},
			wantBool:  map[string]bool{},
		},
		{
			name:      "explicit false then bare",
			input:     "/cmd --ban=false --ban",
			wantFlags: map[string]string{"ban": "true"},
			wantBool:  map[string]bool{"ban": true},
		},
		{
			name:      "repeated explicit last wins",
			input:     "/cmd --ban --ban=0 --ban=1",
			wantFlags: map[string]string{"ban": "1"},
			wantBool:  map[string]bool{},
		},
		{
			name:      "bare then explicit true is still explicit",
			input:     "/cmd --ban --ban=true",
			wantFlags: map[string]string{"ban": "true"},
			wantBool:  map[string]bool{},
		},
		{
			name:      "explicit empty then bare",
			input:     "/cmd --ban= --ban",
			wantFlags: map[string]string{"ban": "true"},
			wantBool:  map[string]bool{"ban": true},
		},
		{
			name:      "bare then explicit empty",
			input:     "/cmd --ban --ban=",
			wantFlags: map[string]string{"ban": ""},
			wantBool:  map[string]bool{},
		},
		{
			name:      "double dash ends flag parsing",
			input:     "/cmd --ban -- --ban=false",
			wantFlags: map[string]string{"ban": "true"},
			wantBool:  map[string]bool{"ban": true},
			wantArgs:  []string{"--ban=false"},
		},
		{
			name:     "flags disabled after double dash",
			input:    "/cmd -- --ban --ban=false",
			wantArgs: []string{"--ban", "--ban=false"},
		},
		{
			name:      "repeated explicit string last wins",
			input:     "/cmd --reason=a --reason=b",
			wantFlags: map[string]string{"reason": "b"},
			wantBool:  map[string]bool{},
		},
		{
			name:      "explicit false overrides earlier bare and explicit",
			input:     "/cmd --ban=false --ban --ban=false",
			wantFlags: map[string]string{"ban": "false"},
			wantBool:  map[string]bool{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv, ok := Parse(tc.input, "/")
			if !ok {
				t.Fatalf("Parse(%q) failed", tc.input)
			}
			if inv.Name != "cmd" {
				t.Fatalf("Name = %q, want cmd", inv.Name)
			}
			if len(inv.Flags) != len(tc.wantFlags) {
				t.Fatalf("Flags = %#v, want %#v", inv.Flags, tc.wantFlags)
			}
			for name, want := range tc.wantFlags {
				if got, ok := inv.Flags[name]; !ok || got != want {
					t.Fatalf("Flags[%q] = %q %v, want %q", name, got, ok, want)
				}
			}
			for name, bare := range tc.wantBool {
				if got := inv.BoolFlags[name]; got != bare {
					t.Fatalf("BoolFlags[%q] = %v, want %v", name, got, bare)
				}
				if got := inv.BoolFlag(name); got != bare {
					t.Fatalf("BoolFlag(%q) = %v, want %v", name, got, bare)
				}
			}
			for name, bare := range inv.BoolFlags {
				if bare && !tc.wantBool[name] {
					t.Fatalf("unexpected BoolFlags[%q] = true; flags=%#v", name, inv.Flags)
				}
				if bare && inv.Flags[name] != "true" {
					t.Fatalf("BoolFlags[%q] stale: Flags[%q] = %q", name, name, inv.Flags[name])
				}
			}
			if len(inv.Args) != len(tc.wantArgs) {
				t.Fatalf("Args = %#v, want %#v", inv.Args, tc.wantArgs)
			}
			for i, want := range tc.wantArgs {
				if inv.Args[i] != want {
					t.Fatalf("Args[%d] = %q, want %q", i, inv.Args[i], want)
				}
			}
		})
	}
}

func TestDefinitionNames(t *testing.T) {
	d := Definition{Name: "perm", Aliases: []string{"permission", "perm", ""}}
	names := d.Names()
	if len(names) != 2 || names[0] != "perm" || names[1] != "permission" {
		t.Fatalf("names = %+v", names)
	}
	if err := d.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := (Definition{Name: "a b"}).Validate(); err == nil {
		t.Fatal("whitespace name should fail")
	}
}
