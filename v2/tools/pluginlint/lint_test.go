package main

import (
	"go/parser"
	"go/token"
	"testing"
)

func lintSource(t *testing.T, src string) []Finding {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	return LintFile(fset, file)
}

func TestLintFile(t *testing.T) {
	src := `package sample

import "errors"

const version = "1"

var ErrBoom = errors.New("boom")
var errWrapped = errors.New("wrapped")
var _ = func() any { return nil }()

var counter int
var cache = map[string]int{}
var client = newClient()

//pluginlint:allow: legacy singleton is read-only after init
var legacy = newLegacy()

func newClient() any { return nil }
func newLegacy() any { return nil }
`
	findings := lintSource(t, src)
	got := make(map[string]bool, len(findings))
	for _, f := range findings {
		got[f.Name] = true
	}
	for _, want := range []string{"counter", "cache", "client"} {
		if !got[want] {
			t.Fatalf("missing finding for %s: %+v", want, findings)
		}
	}
	for _, unwanted := range []string{"version", "ErrBoom", "errWrapped", "_", "legacy"} {
		if got[unwanted] {
			t.Fatalf("unexpected finding for %s: %+v", unwanted, findings)
		}
	}
}

func TestLintFileSpecCommentAllow(t *testing.T) {
	src := `package sample

var (
	//pluginlint:allow
	singleton = 1
)
`
	if findings := lintSource(t, src); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none", findings)
	}
}
