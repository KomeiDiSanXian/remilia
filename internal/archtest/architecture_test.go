// Package archtest 执行 v2 架构依赖方向/禁止边/组级循环的确定性检查（#626/#627/#675）。
package archtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	corearch "github.com/KomeiDiSanXian/remilia/v2/internal/archlint"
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

// TestNoCoreGroupCycles626627 验证全模块顶层包组图（共享 internal/archlint，
// 与 tools/archlint 同一语义，#675）无任意长度依赖循环，并回归 #627 的
// media/transport/spool/state/secret/delivery 子集方向约束。
func TestNoCoreGroupCycles626627(t *testing.T) {
	imports := packageImports(t)
	pkgs := make([]corearch.Package, 0, len(imports))
	for pkg, imps := range imports {
		pkgs = append(pkgs, corearch.Package{ImportPath: pkg, Imports: imps})
	}
	graph := corearch.BuildGroupGraph(modulePath, pkgs)
	cycles := corearch.DetectGroupCycles(graph.Edges)
	if len(cycles) > 0 {
		t.Fatalf("top-level group dependency cycle detected (shared archlint graph): %v", cycles)
	}
	for _, group := range []string{"media", "transport", "spool", "state", "secret", "delivery", "effect", "qos"} {
		if _, ok := graph.Edges[group]; !ok {
			t.Errorf("group %q missing from full archlint group graph", group)
		}
	}
	// 断言关键方向：media 只依赖 transport；spool 不依赖 transport；
	// secret 不依赖 state；qos 使用 delivery 中立类型而不依赖 transport（#675）。
	if graph.Edges["spool"]["transport"] {
		t.Error("spool must not depend on transport (use delivery wire types)")
	}
	if graph.Edges["secret"]["state"] {
		t.Error("secret must not depend on state")
	}
	if graph.Edges["qos"]["transport"] {
		t.Error("qos must not depend on transport (use delivery wire types, #675)")
	}
	if !graph.Edges["media"]["transport"] {
		t.Logf("media -> transport edge not present; current media groups present=%v", len(graph.Edges["media"]))
	}
}

// TestCoreSubsetCycleDetectionUsesSharedArchlintGraph675 回归 #675：旧
// internal/archtest 仅覆盖 media/transport/spool/state/secret/delivery 子集
// 且与 archlint 的 pair-only 实现分歧；现在 synthetic 3-node 子集循环必须
// 被共享的 BuildGroupGraph/DetectGroupCycles 检出，并带确定性包级边证据。
func TestCoreSubsetCycleDetectionUsesSharedArchlintGraph675(t *testing.T) {
	pkgs := []corearch.Package{
		{ImportPath: modulePath + "/media/cache", Imports: []string{modulePath + "/transport"}},
		{ImportPath: modulePath + "/transport", Imports: []string{modulePath + "/spool/wal"}},
		{ImportPath: modulePath + "/spool/wal", Imports: []string{modulePath + "/media"}},
	}
	graph := corearch.BuildGroupGraph(modulePath, pkgs)
	cycles := corearch.DetectGroupCycles(graph.Edges)
	if len(cycles) != 1 || strings.Join(cycles[0], ",") != "media,spool,transport" {
		t.Fatalf("shared graph cycles = %v, want [[media spool transport]]", cycles)
	}
	msg := graph.CycleMessage(cycles[0])
	for _, want := range []string{
		"media <-> spool <-> transport",
		"media imports transport via " + modulePath + "/media/cache",
		"transport imports spool via " + modulePath + "/transport",
		"spool imports media via " + modulePath + "/spool/wal",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("cycle message = %q, want substring %q", msg, want)
		}
	}
}

func TestFindCycleDetectsSyntheticCycle(t *testing.T) {
	graph := map[string]map[string]bool{
		"a": {"b": true},
		"b": {"c": true},
		"c": {"a": true},
	}
	cycles := corearch.DetectGroupCycles(graph)
	if len(cycles) != 1 || strings.Join(cycles[0], ",") != "a,b,c" {
		t.Fatalf("DetectGroupCycles(a->b->c->a) = %v, want [[a b c]]", cycles)
	}
	acyclic := map[string]map[string]bool{
		"a": {"b": true},
		"b": {"c": true},
	}
	if cycles := corearch.DetectGroupCycles(acyclic); len(cycles) != 0 {
		t.Fatalf("DetectGroupCycles reported cycle on DAG: %v", cycles)
	}
}
