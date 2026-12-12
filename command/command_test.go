package command

import "testing"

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
