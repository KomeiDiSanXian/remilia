package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// Package 是从 go list 提取的最小包信息。
type Package struct {
	ImportPath   string   `json:"import_path"`
	Dir          string   `json:"dir,omitempty"`
	Imports      []string `json:"imports,omitempty"`
	TestImports  []string `json:"test_imports,omitempty"`
	XTestImports []string `json:"x_test_imports,omitempty"`
}

// Finding 是一条架构违规。
type Finding struct {
	Rule    string `json:"rule"`
	Package string `json:"package"`
	Import  string `json:"import,omitempty"`
	Message string `json:"message"`
}

// CycleAllow 是一条历史包组循环的显式 allowlist 记录。
type CycleAllow struct {
	Groups       []string `json:"groups"`
	Owner        string   `json:"owner"`
	RemovalIssue string   `json:"removal_issue"`
	Plan         string   `json:"plan"`
	Key          string   `json:"-"`
}

// AllowlistStatus 是当前生效或过期的 allowlist 条目状态。
type AllowlistStatus struct {
	Key          string   `json:"key"`
	Groups       []string `json:"groups"`
	Owner        string   `json:"owner"`
	RemovalIssue string   `json:"removal_issue"`
	Plan         string   `json:"plan"`
	Stale        bool     `json:"stale,omitempty"`
}

// Report 是确定性检查结果。
type Report struct {
	ModulePath  string            `json:"module_path"`
	Packages    int               `json:"packages"`
	Findings    []Finding         `json:"findings"`
	Allowlisted []AllowlistStatus `json:"allowlisted,omitempty"`
	// Errors 保留兼容字段；发现违规时 Findings 非空。
	Errors int `json:"errors"`
}

// JSON 返回确定性缩进 JSON（带换行）。
func (r Report) JSON() ([]byte, error) {
	raw, err := jsonx.MarshalIndent(r)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// DefaultAllowedCycles 返回当前显式 allowlist 的历史组循环。
//
// 任何新增循环都必须修复，而不是直接追加到该列表；每项都有 owner 与移除
// 计划，历史循环修复后条目必须删除（否则 stale-cycle-allowlist 会让检查失败）。
func DefaultAllowedCycles() []CycleAllow {
	return []CycleAllow{
		{
			Groups:       []string{"media", "transport"},
			Owner:        "plugin & transport maintainers",
			RemovalIssue: "#651",
			Plan:         "Move shared media address/download types below transport or invert adapter media imports; remove this allowlist entry once the transport adapters no longer import media.",
		},
		{
			Groups:       []string{"spool", "transport"},
			Owner:        "plugin & transport maintainers",
			RemovalIssue: "#651",
			Plan:         "Move spool delivery/cursor contracts into a shared lower-level package (or make transport depend only on interfaces) so spool and transport do not import each other; remove this allowlist entry when the cycle is broken.",
		},
	}
}

// Options 覆盖检查设置。
type Options struct {
	AllowCycles []CycleAllow
}

// Run 在 dir 上执行 go list 并检查架构规则。
func Run(ctx context.Context, dir string) (Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	modulePath, err := ModulePath(ctx, dir)
	if err != nil {
		return Report{}, err
	}
	pkgs, err := LoadPackages(ctx, dir)
	if err != nil {
		return Report{}, err
	}
	return Check(modulePath, pkgs, Options{AllowCycles: DefaultAllowedCycles()}), nil
}

// ModulePath 读取目录所属 Go module 路径。
func ModulePath(ctx context.Context, dir string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	out, err := runGoList(ctx, dir, "list", "-m", "-f", "{{.Path}}")
	if err != nil {
		return "", err
	}
	modulePath := strings.TrimSpace(out)
	if modulePath == "" || modulePath == "command-line-arguments" {
		return "", fmt.Errorf("archlint: %q is not inside a Go module", dir)
	}
	return modulePath, nil
}

// LoadPackages 通过 go list 读取模块内全部包及导入关系。
//
// 仅使用 go list 的纯文本模板输出（不依赖 encoding/json），并同时收集
// Imports/TestImports/XTestImports 以覆盖测试文件导入规则。
func LoadPackages(ctx context.Context, dir string) ([]Package, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	const format = `{{.ImportPath}}	{{.Dir}}	{{range .Imports}}{{.}},{{end}}	{{range .TestImports}}{{.}},{{end}}	{{range .XTestImports}}{{.}},{{end}}{{println}}`
	out, err := runGoList(ctx, dir, "list", "-e", "-f", format, "./...")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(out, "\n")
	pkgs := make([]Package, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) != 5 {
			return nil, fmt.Errorf("archlint: unexpected go list output %q", line)
		}
		pkg := Package{
			ImportPath:   strings.TrimSpace(parts[0]),
			Dir:          strings.TrimSpace(parts[1]),
			Imports:      splitImportList(parts[2]),
			TestImports:  splitImportList(parts[3]),
			XTestImports: splitImportList(parts[4]),
		}
		if pkg.ImportPath == "" {
			return nil, fmt.Errorf("archlint: go list returned package without import path")
		}
		pkgs = append(pkgs, pkg)
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].ImportPath < pkgs[j].ImportPath })
	return pkgs, nil
}

func runGoList(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("archlint: go %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}

func splitImportList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for item := range strings.SplitSeq(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

func moduleRelative(modulePath, importPath string) (string, bool) {
	if importPath == modulePath {
		return "", true
	}
	prefix := modulePath + "/"
	if after, ok := strings.CutPrefix(importPath, prefix); ok {
		return after, true
	}
	return "", false
}

func topGroup(rel string) string {
	if rel == "" {
		return "(root)"
	}
	parts := strings.Split(rel, "/")
	if len(parts) > 1 && parts[0] == "internal" {
		// internal 各子包职责独立（jsonx/testutil/app/replay/logbuf/ttlmap），
		// 不合并成一个巨型组，避免把内部工具依赖误报成组级循环。
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

func isUnder(rel, prefix string) bool {
	return rel == prefix || strings.HasPrefix(rel, prefix+"/")
}

// Check 执行全部架构规则并返回确定性报告。
func Check(modulePath string, packages []Package, opts Options) Report {
	pkgs := append([]Package(nil), packages...)
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].ImportPath < pkgs[j].ImportPath })
	report := Report{ModulePath: modulePath, Packages: len(pkgs), Findings: make([]Finding, 0)}

	add := func(rule, pkg, imp, format string, args ...any) {
		report.Findings = append(report.Findings, Finding{
			Rule: rule, Package: pkg, Import: imp, Message: fmt.Sprintf(format, args...),
		})
	}

	// 1) encoding/json 仅允许 internal/jsonx 及其自身测试使用。
	jsonxPkg := modulePath + "/internal/jsonx"
	for _, pkg := range pkgs {
		if pkg.ImportPath == jsonxPkg {
			continue
		}
		seenImports := make(map[string]bool)
		all := make([]string, 0, len(pkg.Imports)+len(pkg.TestImports)+len(pkg.XTestImports))
		all = append(all, pkg.Imports...)
		all = append(all, pkg.TestImports...)
		all = append(all, pkg.XTestImports...)
		sort.Strings(all)
		for _, imp := range all {
			if seenImports[imp] {
				continue
			}
			seenImports[imp] = true
			if imp == "encoding/json" {
				add("encoding-json-ban", pkg.ImportPath, imp,
					"direct encoding/json import is forbidden; use %s", jsonxPkg)
			}
		}
	}

	// 2) 非 cmd/ 包不得依赖 cmd/ 包；库代码不得依赖可执行入口。
	for _, pkg := range pkgs {
		rel, inModule := moduleRelative(modulePath, pkg.ImportPath)
		if !inModule {
			continue
		}
		selfInCmd := isUnder(rel, "cmd")
		for _, imp := range pkg.Imports {
			impRel, ok := moduleRelative(modulePath, imp)
			if !ok {
				continue
			}
			if isUnder(impRel, "cmd") && !selfInCmd {
				add("cmd-not-imported", pkg.ImportPath, imp,
					"non-cmd package must not import executable package %s", imp)
			}
		}
	}

	// 3) 基础抽象包不得依赖具体后端、插件、应用编排。
	coreRoots := map[string]bool{
		modulePath + "/clock":        true,
		modulePath + "/identity":     true,
		modulePath + "/event":        true,
		modulePath + "/effect":       true,
		modulePath + "/state":        true,
		modulePath + "/spool":        true,
		modulePath + "/lease":        true,
		modulePath + "/transport":    true,
		modulePath + "/plugin/trust": true,
	}
	concreteRelPrefixes := []string{
		"builtin", "cmd", "runtime", "engine", "command", "fsm", "scheduler", "job",
		"middleware", "workflow", "ai", "media", "egress", "qos", "interaction",
		"connector", "observability", "control", "doctor", "internal/app",
		"state/filestore", "state/sqlitestore", "state/redisstore", "state/encrypted",
		"state/migrate", "spool/wal", "spool/redisstream", "lease/filelease",
		"lease/redislease", "lease/etcdlease", "lease/k8slease", "effect/fileoutbox",
		"effect/redisoutbox", "plugin/wasm", "plugin/pkgmgr", "plugin/scaffold",
	}
	for _, pkg := range pkgs {
		if !coreRoots[pkg.ImportPath] {
			continue
		}
		for _, imp := range pkg.Imports {
			impRel, ok := moduleRelative(modulePath, imp)
			if !ok {
				continue
			}
			if matchesAnyPrefix(impRel, concreteRelPrefixes) {
				add("core-no-concrete-backends", pkg.ImportPath, imp,
					"core abstraction package must not import concrete backend/plugin/application package %s", imp)
			}
		}
	}

	// 4) manifest-core 辅助包不得依赖应用编排/AI/state/lease。
	manifestCore := []string{
		"plugin/trust",
		"plugin/scaffold",
		"plugin/wasm/sdk",
	}
	manifestForbidden := []string{
		"engine", "fsm", "scheduler", "job", "ai", "state", "lease", "runtime",
		"builtin", "cmd", "internal/app", "control", "doctor", "workflow",
		"media", "egress", "qos", "interaction", "connector", "observability",
		"plugin/wasm/harness", "plugin/pkgmgr",
	}
	for _, pkg := range pkgs {
		rel, ok := moduleRelative(modulePath, pkg.ImportPath)
		if !ok || !matchesAnyExactOrPrefix(rel, manifestCore) {
			continue
		}
		for _, imp := range pkg.Imports {
			impRel, ok := moduleRelative(modulePath, imp)
			if !ok {
				continue
			}
			if matchesAnyPrefix(impRel, manifestForbidden) {
				add("manifest-core-isolation", pkg.ImportPath, imp,
					"manifest-core package must not depend on %s", imp)
			}
		}
	}

	// 5) 基础层方向：低层组不得依赖应用编排层组。
	lowGroups := map[string]bool{
		"clock": true, "identity": true, "event": true, "effect": true,
		"state": true, "spool": true, "lease": true, "transport": true,
	}
	highGroups := map[string]bool{
		"runtime": true, "engine": true, "command": true, "fsm": true,
		"scheduler": true, "job": true, "middleware": true, "workflow": true,
		"ai": true, "builtin": true, "cmd": true, "control": true, "doctor": true,
		"observability": true, "interaction": true, "connector": true, "qos": true,
	}
	for _, pkg := range pkgs {
		rel, ok := moduleRelative(modulePath, pkg.ImportPath)
		if !ok {
			continue
		}
		selfGroup := topGroup(rel)
		if !lowGroups[selfGroup] || rel != selfGroup {
			// 规则约束基础组的根包；其具体后端子包（如 effect/redisoutbox）
			// 允许依赖上层调度/QoS 策略，不改变抽象层方向。
			continue
		}
		for _, imp := range pkg.Imports {
			impRel, ok := moduleRelative(modulePath, imp)
			if !ok {
				continue
			}
			impGroup := topGroup(impRel)
			if highGroups[impGroup] && impGroup != selfGroup {
				add("core-layer-direction", pkg.ImportPath, imp,
					"layer %s must not depend on higher-layer group %s (%s)", selfGroup, impGroup, imp)
			}
		}
	}

	// 6) 顶层包组循环检测（生产导入）。allowlist 以组集合精确匹配。
	graph := make(map[string]map[string]bool)
	edgePackages := make(map[string]string) // "a->b" -> example package edge
	for _, pkg := range pkgs {
		rel, ok := moduleRelative(modulePath, pkg.ImportPath)
		if !ok {
			continue
		}
		from := topGroup(rel)
		if graph[from] == nil {
			graph[from] = make(map[string]bool)
		}
		for _, imp := range pkg.Imports {
			impRel, ok := moduleRelative(modulePath, imp)
			if !ok {
				continue
			}
			to := topGroup(impRel)
			if to == from {
				continue
			}
			graph[from][to] = true
			key := from + "->" + to
			if edgePackages[key] == "" || pkg.ImportPath < edgePackages[key] {
				edgePackages[key] = pkg.ImportPath
			}
		}
	}
	cycles := detectGroupCycles(graph)
	allowByKey := make(map[string]CycleAllow, len(opts.AllowCycles))
	for _, allow := range opts.AllowCycles {
		groups := append([]string(nil), allow.Groups...)
		sort.Strings(groups)
		allow.Groups = groups
		allow.Key = strings.Join(groups, ",")
		allowByKey[allow.Key] = allow
	}
	used := make(map[string]bool, len(allowByKey))
	for _, cycle := range cycles {
		key := strings.Join(cycle, ",")
		if allow, ok := allowByKey[key]; ok {
			used[key] = true
			report.Allowlisted = append(report.Allowlisted, AllowlistStatus{
				Key: key, Groups: cycle, Owner: allow.Owner,
				RemovalIssue: allow.RemovalIssue, Plan: allow.Plan,
			})
			continue
		}
		var msg strings.Builder
		msg.WriteString("group dependency cycle detected: " + strings.Join(cycle, " <-> "))
		for i, from := range cycle {
			to := cycle[(i+1)%len(cycle)]
			if i == len(cycle)-1 {
				// SCC 内边未必按排序顺序成环；补充真实边证据。
				for _, next := range cycle {
					if graph[from][next] && edgePackages[from+"->"+next] != "" {
						msg.WriteString(fmt.Sprintf(" (%s imports %s via %s)", from, next, edgePackages[from+"->"+next]))
						break
					}
				}
				continue
			}
			if graph[from][to] && edgePackages[from+"->"+to] != "" {
				msg.WriteString(fmt.Sprintf(" (%s imports %s via %s)", from, to, edgePackages[from+"->"+to]))
				break
			}
		}
		anchor := modulePath
		if pk, ok := edgePackages[cycle[0]+"->"+cycle[1]]; ok && pk != "" {
			anchor = pk
		}
		add("group-cycle", anchor, "", "%s", msg.String())
	}
	for _, allow := range opts.AllowCycles {
		groups := append([]string(nil), allow.Groups...)
		sort.Strings(groups)
		key := strings.Join(groups, ",")
		if used[key] {
			continue
		}
		status := AllowlistStatus{
			Key: key, Groups: groups, Owner: allow.Owner,
			RemovalIssue: allow.RemovalIssue, Plan: allow.Plan, Stale: true,
		}
		report.Allowlisted = append(report.Allowlisted, status)
		add("stale-cycle-allowlist", modulePath, "",
			"allowlisted group cycle %s no longer exists; remove its allowlist entry (owner=%s issue=%s)",
			key, allow.Owner, allow.RemovalIssue)
	}

	sort.Slice(report.Findings, func(i, j int) bool {
		a, b := report.Findings[i], report.Findings[j]
		if a.Rule != b.Rule {
			return a.Rule < b.Rule
		}
		if a.Package != b.Package {
			return a.Package < b.Package
		}
		if a.Import != b.Import {
			return a.Import < b.Import
		}
		return a.Message < b.Message
	})
	sort.Slice(report.Allowlisted, func(i, j int) bool { return report.Allowlisted[i].Key < report.Allowlisted[j].Key })
	report.Errors = len(report.Findings)
	return report
}

func matchesAnyPrefix(rel string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if isUnder(rel, prefix) {
			return true
		}
	}
	return false
}

func matchesAnyExactOrPrefix(rel string, prefixes []string) bool {
	return matchesAnyPrefix(rel, prefixes)
}

// detectGroupCycles 返回直接互相导入的顶层包组对（按组名排序）。
//
// v2 的高层包组之间本就存在大量单向依赖与间接路径；本规则以可执行的
// 组级“互导环”（A -> B 且 B -> A）作为历史遗留允许项，避免把整个应用
// 编排 SCC 变成一个无法逐项移除的 allowlist 黑洞。
func detectGroupCycles(graph map[string]map[string]bool) [][]string {
	var cycles [][]string
	seen := make(map[string]bool)
	for a, edges := range graph {
		for b := range edges {
			if a >= b || !graph[b][a] {
				continue
			}
			key := a + "," + b
			if seen[key] {
				continue
			}
			seen[key] = true
			pair := []string{a, b}
			sort.Strings(pair)
			cycles = append(cycles, pair)
		}
	}
	sort.Slice(cycles, func(i, j int) bool {
		return strings.Join(cycles[i], ",") < strings.Join(cycles[j], ",")
	})
	return cycles
}

// ensure imported by tests when file built alone.
var _ = jsonx.Marshal
var _ = exec.CommandContext
