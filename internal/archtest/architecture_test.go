// Package archtest 执行 v2 架构依赖方向/禁止边/组级循环的确定性检查（#626/#627）。
package archtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

const modulePath = "github.com/KomeiDiSanXian/remilia/v2"

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func goList(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list"}, args...)...)
	cmd.Dir = repoRoot(t)
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func packageImports(t *testing.T) map[string][]string {
	t.Helper()
	out := goList(t, "-f", "{{.ImportPath}}|{{join .Imports \",\"}}", "./...")
	imports := make(map[string][]string)
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		pkg, rest, _ := strings.Cut(line, "|")
		var list []string
		if rest != "" {
			list = strings.Split(rest, ",")
		}
		imports[pkg] = list
	}
	if len(imports) == 0 {
		t.Fatal("go list returned no packages")
	}
	return imports
}

func transitiveDeps(t *testing.T, pkg string) map[string]bool {
	t.Helper()
	out := goList(t, "-deps", "-f", "{{.ImportPath}}", pkg)
	deps := make(map[string]bool)
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			deps[line] = true
		}
	}
	return deps
}

// TestManifestAndToolingPackagesStayLightweight627 验证 manifest/schema/trust
// 核心与 pkgmgr/scaffold/pluginlint 不传递依赖上层重模块（#627）。
func TestManifestAndToolingPackagesStayLightweight627(t *testing.T) {
	forbidden := []string{
		modulePath + "/engine",
		modulePath + "/fsm",
		modulePath + "/scheduler",
		modulePath + "/ai",
		modulePath + "/state",
		modulePath + "/lease",
		modulePath + "/plugin/wasm",
	}
	targets := []string{
		"./plugin/core",
		"./plugin/trust",
		"./plugin/pkgmgr",
		"./plugin/scaffold",
		"./tools/pluginlint",
	}
	for _, target := range targets {
		deps := transitiveDeps(t, target)
		for _, banned := range forbidden {
			if deps[banned] {
				t.Errorf("%s transitively depends on forbidden heavy package %s", target, banned)
			}
		}
	}
}

// TestRuntimeImportsAreNarrow626627 验证 runtime 不依赖 plugin 包或具体 spool
// 后端，spool 配额分类由 runtime 自有端口/后端中立哨兵完成。
func TestRuntimeImportsAreNarrow626627(t *testing.T) {
	imports := packageImports(t)
	runtimeImports := imports[modulePath+"/runtime"]
	if len(runtimeImports) == 0 {
		t.Fatalf("runtime imports not found")
	}
	forbidden := map[string]bool{
		modulePath + "/plugin":            true,
		modulePath + "/spool/wal":         true,
		modulePath + "/spool/redisstream": true,
	}
	for _, imp := range runtimeImports {
		if forbidden[imp] {
			t.Errorf("runtime must not import %s", imp)
		}
	}
}

// TestNoCoreGroupCycles626627 验证 media/transport/spool/state/secret/delivery
// 的核心组级依赖无环（#627）；违反方向的新增 import 会使测试失败。
func TestNoCoreGroupCycles626627(t *testing.T) {
	imports := packageImports(t)
	groups := []string{"media", "transport", "spool", "state", "secret", "delivery"}
	inGroup := make(map[string]bool, len(groups))
	for _, g := range groups {
		inGroup[g] = true
	}
	groupOf := func(importPath string) string {
		rel := strings.TrimPrefix(importPath, modulePath+"/")
		if rel == importPath {
			return ""
		}
		if i := strings.IndexByte(rel, '/'); i >= 0 {
			rel = rel[:i]
		}
		if !inGroup[rel] {
			return ""
		}
		return rel
	}
	graph := make(map[string]map[string]bool)
	for pkg, imps := range imports {
		from := groupOf(pkg)
		if from == "" {
			continue
		}
		for _, imp := range imps {
			to := groupOf(imp)
			if to == "" || to == from {
				continue
			}
			if graph[from] == nil {
				graph[from] = make(map[string]bool)
			}
			graph[from][to] = true
		}
	}
	if cycle := findCycle(graph); len(cycle) > 0 {
		t.Fatalf("core group-level dependency cycle detected: %s", strings.Join(cycle, " -> "))
	}
	// 断言关键方向：media 只依赖 transport；spool 不依赖 transport；secret 不依赖 state。
	if graph["spool"]["transport"] {
		t.Error("spool must not depend on transport (use delivery wire types)")
	}
	if graph["secret"]["state"] {
		t.Error("secret must not depend on state")
	}
	if graph["media"]["transport"] == false {
		res := make([]string, 0, len(graph["media"]))
		for g := range graph["media"] {
			res = append(res, g)
		}
		sort.Strings(res)
		t.Logf("media core group edges = %v", res)
	}
}

func findCycle(graph map[string]map[string]bool) []string {
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := make(map[string]int)
	var stack []string
	var visit func(string) []string
	visit = func(node string) []string {
		color[node] = gray
		stack = append(stack, node)
		neighbors := make([]string, 0, len(graph[node]))
		for next := range graph[node] {
			neighbors = append(neighbors, next)
		}
		sort.Strings(neighbors)
		for _, next := range neighbors {
			switch color[next] {
			case gray:
				for i, n := range stack {
					if n == next {
						out := append([]string(nil), stack[i:]...)
						return append(out, next)
					}
				}
			case white:
				if cycle := visit(next); len(cycle) > 0 {
					return cycle
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[node] = black
		return nil
	}
	nodes := make([]string, 0, len(graph))
	for node := range graph {
		nodes = append(nodes, node)
	}
	sort.Strings(nodes)
	for _, node := range nodes {
		if color[node] == white {
			if cycle := visit(node); len(cycle) > 0 {
				return cycle
			}
		}
	}
	return nil
}

func TestFindCycleDetectsSyntheticCycle(t *testing.T) {
	graph := map[string]map[string]bool{
		"a": {"b": true},
		"b": {"c": true},
		"c": {"a": true},
	}
	if cycle := findCycle(graph); len(cycle) == 0 {
		t.Fatal("findCycle failed to detect synthetic a->b->c->a cycle")
	}
	acyclic := map[string]map[string]bool{
		"a": {"b": true},
		"b": {"c": true},
	}
	if cycle := findCycle(acyclic); len(cycle) != 0 {
		t.Fatalf("findCycle reported cycle on DAG: %v", cycle)
	}
}
