// Package archlint 提供 tools/archlint 与 internal/archtest 共享的顶层包组
// 依赖图构建、任意长度循环检测与确定性包级边证据语义（#675）。
//
// 两个检查入口必须复用这里的 ModuleRelative/TopGroup/BuildGroupGraph/
// DetectGroupCycles，禁止各自维护子集或 pair-only 循环判断，否则 CI 与
// archtest 可能出现分歧。
package archlint

import (
	"fmt"
	"sort"
	"strings"
)

// Package 是从 go list 获取的最小包信息。
type Package struct {
	ImportPath   string   `json:"import_path"`
	Dir          string   `json:"dir,omitempty"`
	Imports      []string `json:"imports,omitempty"`
	TestImports  []string `json:"test_imports,omitempty"`
	XTestImports []string `json:"x_test_imports,omitempty"`
}

// GroupGraph 是顶层包组依赖图及其确定性包级边证据。
//
// Edges["a"]["b"] 表示存在从组 a 到组 b 的生产导入边；EdgePackages["a->b"]
// 是产生该边的最小 ImportPath（按字符串排序），用于稳定报告定位。
type GroupGraph struct {
	Edges        map[string]map[string]bool
	EdgePackages map[string]string
}

// ModuleRelative 返回 importPath 相对 modulePath 的路径；模块外返回 false。
func ModuleRelative(modulePath, importPath string) (string, bool) {
	if importPath == modulePath {
		return "", true
	}
	prefix := modulePath + "/"
	if after, ok := strings.CutPrefix(importPath, prefix); ok {
		return after, true
	}
	return "", false
}

// TopGroup 把模块相对路径映射为顶层包组；internal/<subpkg> 各自成组。
func TopGroup(rel string) string {
	if rel == "" {
		return "(root)"
	}
	parts := strings.Split(rel, "/")
	if len(parts) > 1 && parts[0] == "internal" {
		// internal 子包按职责独立成组（jsonx/testutil/app/replay/logbuf/ttlmap 等），
		// 不能合并为一个大组，否则内部子包之间报错会被掩盖。
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

// BuildGroupGraph 从生产 Imports 构建全模块顶层包组依赖图。
//
// 只使用 Imports（不包含 TestImports/XTestImports）：测试专用导入不构成
// 生产架构边界。子包导入通过 TopGroup 归并到所属顶层组。
func BuildGroupGraph(modulePath string, packages []Package) GroupGraph {
	graph := GroupGraph{
		Edges:        make(map[string]map[string]bool),
		EdgePackages: make(map[string]string),
	}
	ensureNode := func(group string) {
		if graph.Edges[group] == nil {
			graph.Edges[group] = make(map[string]bool)
		}
	}
	for _, pkg := range packages {
		rel, ok := ModuleRelative(modulePath, pkg.ImportPath)
		if !ok {
			continue
		}
		from := TopGroup(rel)
		ensureNode(from)
		for _, imp := range pkg.Imports {
			impRel, ok := ModuleRelative(modulePath, imp)
			if !ok {
				continue
			}
			to := TopGroup(impRel)
			ensureNode(to)
			if to == from {
				continue
			}
			graph.Edges[from][to] = true
			key := from + "->" + to
			if prev := graph.EdgePackages[key]; prev == "" || pkg.ImportPath < prev {
				graph.EdgePackages[key] = pkg.ImportPath
			}
		}
	}
	return graph
}

// DetectGroupCycles 返回所有顶层包组循环 SCC（含自环），每项内组名排序，
// 列表本身按逗号连接键字典序排序，保证与 map 遍历顺序无关。
//
// 使用确定性 Tarjan 强连通分量检测，覆盖任意长度（2、3、4+ 节点）循环。
func DetectGroupCycles(graph map[string]map[string]bool) [][]string {
	nodes := make([]string, 0, len(graph))
	seenNodes := make(map[string]bool)
	addNode := func(node string) {
		if node == "" || seenNodes[node] {
			return
		}
		seenNodes[node] = true
		nodes = append(nodes, node)
	}
	for from, edges := range graph {
		addNode(from)
		for to := range edges {
			addNode(to)
		}
	}
	sort.Strings(nodes)

	index := 0
	indices := make(map[string]int, len(nodes))
	low := make(map[string]int, len(nodes))
	onStack := make(map[string]bool, len(nodes))
	var stack []string
	var cycles [][]string

	var strongConnect func(v string)
	strongConnect = func(v string) {
		indices[v] = index
		low[v] = index
		index++
		stack = append(stack, v)
		onStack[v] = true

		neighbors := make([]string, 0, len(graph[v]))
		for next := range graph[v] {
			neighbors = append(neighbors, next)
		}
		sort.Strings(neighbors)
		for _, w := range neighbors {
			if _, visited := indices[w]; !visited {
				strongConnect(w)
				if low[w] < low[v] {
					low[v] = low[w]
				}
			} else if onStack[w] && indices[w] < low[v] {
				low[v] = indices[w]
			}
		}

		if low[v] != indices[v] {
			return
		}
		var comp []string
		for {
			w := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			onStack[w] = false
			comp = append(comp, w)
			if w == v {
				break
			}
		}
		sort.Strings(comp)
		if len(comp) > 1 || graph[comp[0]][comp[0]] {
			cycles = append(cycles, comp)
		}
	}

	for _, node := range nodes {
		if _, visited := indices[node]; !visited {
			strongConnect(node)
		}
	}
	sort.Slice(cycles, func(i, j int) bool {
		return strings.Join(cycles[i], ",") < strings.Join(cycles[j], ",")
	})
	return cycles
}

type cycleEdgeEvidence struct {
	from string
	to   string
	pkg  string
}

func (g GroupGraph) cycleEvidence(cycle []string) []cycleEdgeEvidence {
	inCycle := make(map[string]bool, len(cycle))
	for _, group := range cycle {
		inCycle[group] = true
	}
	var evidence []cycleEdgeEvidence
	for _, from := range cycle {
		for to := range g.Edges[from] {
			if !inCycle[to] {
				continue
			}
			evidence = append(evidence, cycleEdgeEvidence{
				from: from,
				to:   to,
				pkg:  g.EdgePackages[from+"->"+to],
			})
		}
	}
	sort.Slice(evidence, func(i, j int) bool {
		if evidence[i].from != evidence[j].from {
			return evidence[i].from < evidence[j].from
		}
		return evidence[i].to < evidence[j].to
	})
	return evidence
}

// CycleMessage 返回稳定的 group-cycle 错误文本，包含组列表与 SCC 内每条
// 生产依赖边的包级证据（按 from/to 排序）。
func (g GroupGraph) CycleMessage(cycle []string) string {
	var msg strings.Builder
	msg.WriteString("group dependency cycle detected: ")
	msg.WriteString(strings.Join(cycle, " <-> "))
	evidence := g.cycleEvidence(cycle)
	if len(evidence) > 0 {
		msg.WriteString(" (")
		for i, edge := range evidence {
			if i > 0 {
				msg.WriteString("; ")
			}
			if edge.pkg == "" {
				fmt.Fprintf(&msg, "%s imports %s", edge.from, edge.to)
			} else {
				fmt.Fprintf(&msg, "%s imports %s via %s", edge.from, edge.to, edge.pkg)
			}
		}
		msg.WriteString(")")
	}
	return msg.String()
}

// AnchorPackage 返回该循环证据中的稳定锚点包（最小包 ImportPath）；
// 无可用证据时返回空串，由调用方回退到模块路径。
func (g GroupGraph) AnchorPackage(cycle []string) string {
	anchor := ""
	for _, edge := range g.cycleEvidence(cycle) {
		if edge.pkg == "" {
			continue
		}
		if anchor == "" || edge.pkg < anchor {
			anchor = edge.pkg
		}
	}
	return anchor
}
