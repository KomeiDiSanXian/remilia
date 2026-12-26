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

// runtimeImportViolations 返回 runtime 导入列表中违反窄端口/层边界契约的包
// （#626/#627/#778）。允许根抽象（spool/effect/state/lease/media/connector 等），
// 禁止具体后端实现、plugin 及上层编排/控制面包。
func runtimeImportViolations(imports []string) []string {
	forbiddenPrefixes := []string{
		modulePath + "/plugin",
		modulePath + "/effect/fileoutbox",
		modulePath + "/effect/redisoutbox",
		modulePath + "/spool/wal",
		modulePath + "/spool/redisstream",
		modulePath + "/state/filestore",
		modulePath + "/state/sqlitestore",
		modulePath + "/state/redisstore",
		modulePath + "/state/encrypted",
		modulePath + "/lease/filelease",
		modulePath + "/lease/etcdlease",
		modulePath + "/lease/k8slease",
		modulePath + "/lease/redislease",
		modulePath + "/media/cache",
		modulePath + "/connector/",
		modulePath + "/internal/app",
		modulePath + "/control",
		modulePath + "/doctor",
		modulePath + "/builtin",
		modulePath + "/cmd",
		modulePath + "/tools",
	}
	var violations []string
	for _, imp := range imports {
		for _, prefix := range forbiddenPrefixes {
			matched := imp == prefix || strings.HasPrefix(imp, prefix+"/")
			if strings.HasSuffix(prefix, "/") {
				matched = strings.HasPrefix(imp, prefix)
			}
			if matched {
				violations = append(violations, imp)
				break
			}
		}
	}
	return violations
}

// TestRuntimeImportsAreNarrow626627778 验证 runtime 不依赖 plugin 包或具体
// spool/effect/state/lease 后端与上层编排包（#626/#627/#778）；spool 配额分类与
// 媒体预处理通过 runtime 自有端口/后端中立哨兵完成。
func TestRuntimeImportsAreNarrow626627778(t *testing.T) {
	imports := packageImports(t)
	runtimeImports := imports[modulePath+"/runtime"]
	if len(runtimeImports) == 0 {
		t.Fatalf("runtime imports not found")
	}
	if violations := runtimeImportViolations(runtimeImports); len(violations) > 0 {
		t.Errorf("runtime imports violate boundary contract (#778): %v", violations)
	}
}

// TestRuntimeImportGuard778 用 synthetic 导入证明边界守卫会拒绝新增的具体
// 后端与上层编排依赖，而不是只对当前依赖集碰巧通过（#778）。
func TestRuntimeImportGuard778(t *testing.T) {
	allowed := []string{
		modulePath + "/clock",
		modulePath + "/connector",
		modulePath + "/effect",
		modulePath + "/engine",
		modulePath + "/event",
		modulePath + "/identity",
		modulePath + "/lease",
		modulePath + "/media",
		modulePath + "/observability",
		modulePath + "/qos",
		modulePath + "/scheduler",
		modulePath + "/spool",
		modulePath + "/state",
		modulePath + "/transport",
	}
	if violations := runtimeImportViolations(allowed); len(violations) != 0 {
		t.Fatalf("allowed narrow imports rejected: %v", violations)
	}
	forbidden := []string{
		modulePath + "/plugin",
		modulePath + "/plugin/wasm",
		modulePath + "/effect/fileoutbox",
		modulePath + "/effect/redisoutbox",
		modulePath + "/spool/wal",
		modulePath + "/spool/redisstream",
		modulePath + "/state/filestore",
		modulePath + "/state/sqlitestore",
		modulePath + "/state/redisstore",
		modulePath + "/state/encrypted",
		modulePath + "/lease/filelease",
		modulePath + "/lease/etcdlease",
		modulePath + "/lease/k8slease",
		modulePath + "/lease/redislease",
		modulePath + "/media/cache",
		modulePath + "/connector/webhook",
		modulePath + "/internal/app",
		modulePath + "/control",
		modulePath + "/doctor",
		modulePath + "/builtin/ai",
		modulePath + "/cmd/remilia",
		modulePath + "/tools/pluginlint",
	}
	for _, imp := range forbidden {
		if got := runtimeImportViolations([]string{imp}); len(got) != 1 || got[0] != imp {
			t.Errorf("runtimeImportViolations([%q]) = %v, want [%q]", imp, got, imp)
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
