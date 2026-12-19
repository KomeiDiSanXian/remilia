package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 回归 #651：可执行架构/分层检查（禁止导入、组级循环 allowlist 命中与过期报错）。
func TestCheckRejectsForbiddenImportsAndTestEncodingJSON(t *testing.T) {
	const module = "example.com/m"
	pkgs := []Package{
		{
			ImportPath: module + "/a",
			Imports:    []string{"encoding/json", module + "/cmd/tool"},
		},
		{
			ImportPath:  module + "/a",
			TestImports: []string{"encoding/json"},
		},
		{
			ImportPath: module + "/internal/jsonx",
			Imports:    []string{"encoding/json"},
		},
		{
			ImportPath: module + "/cmd/tool",
			Imports:    []string{module + "/a"},
		},
		{
			ImportPath: module + "/state",
			Imports:    []string{module + "/runtime", module + "/state/filestore"},
		},
		{
			ImportPath: module + "/plugin/trust",
			Imports:    []string{module + "/state"},
		},
		{
			ImportPath: module + "/effect",
			Imports:    []string{module + "/qos"},
		},
	}
	report := Check(module, pkgs, Options{})
	got := map[string]bool{}
	for _, f := range report.Findings {
		got[f.Rule+"|"+f.Package+"|"+f.Import] = true
	}
	want := []string{
		"encoding-json-ban|" + module + "/a|encoding/json",
		"cmd-not-imported|" + module + "/a|" + module + "/cmd/tool",
		"core-no-concrete-backends|" + module + "/state|" + module + "/state/filestore",
		"core-no-concrete-backends|" + module + "/state|" + module + "/runtime",
		"manifest-core-isolation|" + module + "/plugin/trust|" + module + "/state",
		"core-layer-direction|" + module + "/effect|" + module + "/qos",
	}
	for _, key := range want {
		if !got[key] {
			t.Errorf("missing finding %q; findings=%+v", key, report.Findings)
		}
	}
	if got["encoding-json-ban|"+module+"/internal/jsonx|encoding/json"] {
		t.Fatal("internal/jsonx must be allowed to import encoding/json")
	}
}

func TestCheckGroupCycleAllowlistStaleAndDeterminism(t *testing.T) {
	const module = "example.com/m"
	pkgs := []Package{
		{ImportPath: module + "/spool", Imports: []string{module + "/transport"}},
		{ImportPath: module + "/transport", Imports: []string{module + "/spool"}},
		{ImportPath: module + "/a", Imports: []string{module + "/b"}},
		{ImportPath: module + "/b", Imports: []string{module + "/a"}},
	}
	allow := []CycleAllow{
		{Groups: []string{"transport", "spool"}, Owner: "test", RemovalIssue: "#1", Plan: "remove"},
	}
	report := Check(module, pkgs, Options{AllowCycles: allow})
	if len(report.Findings) != 1 || report.Findings[0].Rule != "group-cycle" ||
		!strings.Contains(report.Findings[0].Message, "a <-> b") {
		t.Fatalf("findings = %+v, want only unallowlisted a<->b cycle", report.Findings)
	}
	if len(report.Allowlisted) != 1 || report.Allowlisted[0].Stale || report.Allowlisted[0].Key != "spool,transport" {
		t.Fatalf("allowlisted = %+v", report.Allowlisted)
	}

	// 已修复循环后保留 allowlist 条目必须报 stale。
	fixed := []Package{
		{ImportPath: module + "/spool", Imports: []string{module + "/transport"}},
		{ImportPath: module + "/transport"},
	}
	fixedReport := Check(module, fixed, Options{AllowCycles: allow})
	if len(fixedReport.Findings) != 1 || fixedReport.Findings[0].Rule != "stale-cycle-allowlist" {
		t.Fatalf("stale findings = %+v", fixedReport.Findings)
	}

	first, err := Check(module, pkgs, Options{}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	second, err := Check(module, reversePackages(pkgs), Options{}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("report not deterministic:\n%s\n%s", first, second)
	}
}

func reversePackages(in []Package) []Package {
	out := make([]Package, 0, len(in))
	for _, i := range slices.Backward(in) {
		out = append(out, i)
	}
	return out
}

func TestFixtureModuleForbiddenImportAndNewCycle(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join("testdata", "fixtures")
	module, err := ModulePath(ctx, dir)
	if err != nil {
		t.Fatalf("ModulePath fixture: %v", err)
	}
	pkgs, err := LoadPackages(ctx, dir)
	if err != nil {
		t.Fatalf("LoadPackages fixture: %v", err)
	}
	report := Check(module, pkgs, Options{})
	var rules []string
	for _, f := range report.Findings {
		rules = append(rules, f.Rule+"|"+f.Package)
	}
	joined := strings.Join(rules, "\n")
	if !strings.Contains(joined, "encoding-json-ban|fixture.example/archlint/forbiddenjson") {
		t.Fatalf("fixture forbidden encoding/json not reported:\n%s", joined)
	}
	if !strings.Contains(joined, "group-cycle|fixture.example/archlint/cyclex") &&
		!strings.Contains(joined, "group-cycle|fixture.example/archlint/cycley") {
		t.Fatalf("fixture cycle not reported:\n%s", joined)
	}
	if strings.Contains(joined, "internal/jsonx") {
		t.Fatalf("internal/jsonx fixture must be allowed:\n%s", joined)
	}
	// allowlist 后仅剩 encoding/json 违规。
	allowed := Check(module, pkgs, Options{AllowCycles: []CycleAllow{
		{Groups: []string{"cyclex", "cycley"}, Owner: "fixture", RemovalIssue: "#fixture", Plan: "test"},
	}})
	if len(allowed.Findings) != 1 || allowed.Findings[0].Rule != "encoding-json-ban" {
		t.Fatalf("allowlisted fixture findings = %+v", allowed.Findings)
	}
	if len(allowed.Allowlisted) != 1 || allowed.Allowlisted[0].Key != "cyclex,cycley" {
		t.Fatalf("allowlisted = %+v", allowed.Allowlisted)
	}
}

func TestRunFailsClearlyOutsideModule(t *testing.T) {
	dir := t.TempDir()
	if _, err := Run(context.Background(), dir); err == nil {
		t.Fatal("Run outside a Go module must fail")
	}
}
