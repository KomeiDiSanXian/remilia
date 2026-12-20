package main

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	corearch "github.com/KomeiDiSanXian/remilia/v2/internal/archlint"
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

// 回归 #675：任意长度 SCC 循环检测（2/3/4 节点、自环、无环、确定性排序）。
func TestDetectGroupCyclesSyntheticLengthsSelfLoopNoCycleAndDeterminism(t *testing.T) {
	cases := []struct {
		name  string
		graph map[string]map[string]bool
		want  [][]string
	}{
		{
			name: "two nodes",
			graph: map[string]map[string]bool{
				"a": {"b": true},
				"b": {"a": true},
			},
			want: [][]string{{"a", "b"}},
		},
		{
			name: "three nodes",
			graph: map[string]map[string]bool{
				"a": {"b": true},
				"b": {"c": true},
				"c": {"a": true},
			},
			want: [][]string{{"a", "b", "c"}},
		},
		{
			name: "four nodes with redundant edges",
			graph: map[string]map[string]bool{
				"a": {"b": true, "c": true},
				"b": {"c": true},
				"c": {"d": true},
				"d": {"a": true, "b": true},
			},
			want: [][]string{{"a", "b", "c", "d"}},
		},
		{
			name: "self loop",
			graph: map[string]map[string]bool{
				"a": {"a": true},
			},
			want: [][]string{{"a"}},
		},
		{
			name: "no cycle DAG",
			graph: map[string]map[string]bool{
				"a": {"b": true, "c": true},
				"b": {"c": true},
				"c": {"d": true},
			},
			want: nil,
		},
		{
			name: "multiple SCCs deterministic order",
			graph: map[string]map[string]bool{
				"z": {"y": true},
				"y": {"z": true},
				"a": {"b": true},
				"b": {"c": true},
				"c": {"a": true},
			},
			want: [][]string{{"a", "b", "c"}, {"y", "z"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := corearch.DetectGroupCycles(tc.graph)
			if tc.want == nil {
				if len(got) != 0 {
					t.Fatalf("DetectGroupCycles = %v, want no cycles", got)
				}
			} else if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("DetectGroupCycles = %v, want %v", got, tc.want)
			}
			// Repeated calls independent of Go map iteration order.
			for range 20 {
				again := corearch.DetectGroupCycles(tc.graph)
				if !reflect.DeepEqual(again, got) {
					t.Fatalf("DetectGroupCycles not deterministic: %v vs %v", again, got)
				}
			}
		})
	}
}

// 回归 #675：Check 对 3/4 节点循环生成稳定 finding、子包边归并到顶层组，
// 且消息包含每条 SCC 生产依赖边的确定性包级证据；测试专用导入不构成循环。
func TestCheckReportsMultiNodeCyclesWithPackageEdgeEvidence(t *testing.T) {
	const module = "example.com/m"
	cases := []struct {
		name      string
		pkgs      []Package
		wantKey   string
		wantGroup string
		wantEdges []string
	}{
		{
			name: "three nodes with subpackage edges",
			pkgs: []Package{
				{ImportPath: module + "/alpha/sub", Imports: []string{module + "/beta"}},
				{ImportPath: module + "/beta", Imports: []string{module + "/gamma"}},
				{ImportPath: module + "/gamma", Imports: []string{module + "/alpha"}},
			},
			wantKey:   "alpha,beta,gamma",
			wantGroup: "alpha <-> beta <-> gamma",
			wantEdges: []string{
				"alpha imports beta via " + module + "/alpha/sub",
				"beta imports gamma via " + module + "/beta",
				"gamma imports alpha via " + module + "/gamma",
			},
		},
		{
			name: "four nodes",
			pkgs: []Package{
				{ImportPath: module + "/g1", Imports: []string{module + "/g2"}},
				{ImportPath: module + "/g2", Imports: []string{module + "/g3"}},
				{ImportPath: module + "/g3", Imports: []string{module + "/g4"}},
				{ImportPath: module + "/g4", Imports: []string{module + "/g1"}},
			},
			wantKey:   "g1,g2,g3,g4",
			wantGroup: "g1 <-> g2 <-> g3 <-> g4",
			wantEdges: []string{
				"g1 imports g2 via " + module + "/g1",
				"g2 imports g3 via " + module + "/g2",
				"g3 imports g4 via " + module + "/g3",
				"g4 imports g1 via " + module + "/g4",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := Check(module, tc.pkgs, Options{})
			if len(report.Findings) != 1 || report.Findings[0].Rule != "group-cycle" {
				t.Fatalf("findings = %+v, want one group-cycle", report.Findings)
			}
			f := report.Findings[0]
			if f.Package == module || f.Package == "" {
				t.Fatalf("group-cycle anchor package = %q, want evidence package", f.Package)
			}
			if !strings.Contains(f.Message, tc.wantGroup) {
				t.Fatalf("msg = %q, want %q", f.Message, tc.wantGroup)
			}
			for _, edge := range tc.wantEdges {
				if !strings.Contains(f.Message, edge) {
					t.Errorf("msg = %q, missing edge evidence %q", f.Message, edge)
				}
			}
			allowed := Check(module, tc.pkgs, Options{AllowCycles: []CycleAllow{
				{Groups: strings.Split(tc.wantKey, ","), Owner: "test", RemovalIssue: "#675", Plan: "none"},
			}})
			if len(allowed.Findings) != 0 || len(allowed.Allowlisted) != 1 || allowed.Allowlisted[0].Stale || allowed.Allowlisted[0].Key != tc.wantKey {
				t.Fatalf("allowlist mismatch: findings=%+v allowlisted=%+v", allowed.Findings, allowed.Allowlisted)
			}
			// Reverse input order produces byte-identical report (deterministic evidence).
			reversed := slices.Clone(tc.pkgs)
			slices.Reverse(reversed)
			originalJSON, err := report.JSON()
			if err != nil {
				t.Fatal(err)
			}
			reversedJSON, err := Check(module, reversed, Options{}).JSON()
			if err != nil {
				t.Fatal(err)
			}
			if string(originalJSON) != string(reversedJSON) {
				t.Fatalf("multi-node cycle report not deterministic:\n%s\n%s", originalJSON, reversedJSON)
			}
		})
	}

	t.Run("test imports excluded from cycle graph", func(t *testing.T) {
		pkgs := []Package{
			{ImportPath: module + "/x", TestImports: []string{module + "/y"}},
			{ImportPath: module + "/y", Imports: []string{module + "/x"}},
		}
		report := Check(module, pkgs, Options{})
		if len(report.Findings) != 0 {
			t.Fatalf("test-only import formed group cycle: %+v", report.Findings)
		}
	})
}

// 回归 #675：testdata/cycles 真实 go list fixture 含 3 节点循环，Run 必须
// 报告非零 errors、确定性包级边证据，allowlist 精确匹配后可消除 finding。
func TestFixtureModuleThreeNodeCycleDetected(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join("testdata", "cycles")
	report, err := Run(ctx, dir)
	if err != nil {
		t.Fatalf("Run fixture: %v", err)
	}
	if report.Errors != 1 || len(report.Findings) != 1 {
		t.Fatalf("fixture report findings = %+v errors=%d, want one group-cycle", report.Findings, report.Errors)
	}
	f := report.Findings[0]
	if f.Rule != "group-cycle" || f.Package != "fixture.example/cycles/alpha" {
		t.Fatalf("fixture finding = %+v, want group-cycle anchored at alpha", f)
	}
	for _, want := range []string{
		"alpha <-> beta <-> gamma",
		"alpha imports beta via fixture.example/cycles/alpha",
		"beta imports gamma via fixture.example/cycles/beta",
		"gamma imports alpha via fixture.example/cycles/gamma",
	} {
		if !strings.Contains(f.Message, want) {
			t.Errorf("fixture message = %q, want %q", f.Message, want)
		}
	}
	module, err := ModulePath(ctx, dir)
	if err != nil {
		t.Fatalf("ModulePath fixture: %v", err)
	}
	pkgs, err := LoadPackages(ctx, dir)
	if err != nil {
		t.Fatalf("LoadPackages fixture: %v", err)
	}
	allowed := Check(module, pkgs, Options{AllowCycles: []CycleAllow{
		{Groups: []string{"gamma", "alpha", "beta"}, Owner: "fixture", RemovalIssue: "#675", Plan: "test"},
	}})
	if len(allowed.Findings) != 0 || len(allowed.Allowlisted) != 1 || allowed.Allowlisted[0].Stale ||
		allowed.Allowlisted[0].Key != "alpha,beta,gamma" {
		t.Fatalf("fixture allowlist result: findings=%+v allowlisted=%+v", allowed.Findings, allowed.Allowlisted)
	}
	stale := Check(module, pkgs, Options{AllowCycles: []CycleAllow{
		{Groups: []string{"alpha", "beta"}, Owner: "fixture", RemovalIssue: "#675", Plan: "test"},
	}})
	staleCount := 0
	for _, finding := range stale.Findings {
		if finding.Rule == "stale-cycle-allowlist" {
			staleCount++
		}
	}
	if staleCount != 1 {
		t.Fatalf("stale allowlist findings = %+v, want one stale-cycle-allowlist", stale.Findings)
	}
}
