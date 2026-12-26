package main

import (
	"strings"
	"testing"
)

// 回归 #778：架构文档必须保留 Runtime/AccountManager/AccountRuntime 边界
// 审计答案与已批准窄依赖，api-stability 必须引用该边界。
func TestRuntimeBoundaryDocs778(t *testing.T) {
	arch := readRepoFile(t, "docs", "v2", "architecture.md")
	for _, want := range []string{
		"## 1.2 Runtime / AccountManager / AccountRuntime 职责边界",
		"Runtime 是否直接持有所有具体基础设施实现",
		"AccountManager 是否同时负责资源创建、运行协调和业务状态",
		"AccountRuntime 是否能独立管理自身生命周期",
		"模块之间是否通过明确接口协作，而不是通过 Runtime 传递依赖",
		"是否存在循环依赖，或只有通过 Runtime 才能访问某项能力",
		"已批准窄依赖清单",
		"TestRuntimeImportsAreNarrow626627778",
		"TestRuntimeImportGuard778",
		"runtime → connector",
	} {
		if !strings.Contains(arch, want) {
			t.Errorf("docs/v2/architecture.md missing boundary audit content %q", want)
		}
	}
	api := readRepoFile(t, "docs", "v2", "api-stability.md")
	for _, want := range []string{
		"architecture.md",
		"职责边界与已批准窄依赖",
	} {
		if !strings.Contains(strings.ToLower(api), strings.ToLower(want)) {
			t.Errorf("docs/v2/api-stability.md missing boundary reference %q", want)
		}
	}
}
