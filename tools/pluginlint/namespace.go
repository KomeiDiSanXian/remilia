package main

import (
	"fmt"
	"sort"

	core "github.com/KomeiDiSanXian/remilia/v2/plugin/core"
)

// CheckStateNamespaces 检查跨 Manifest 的 state namespace 声明冲突与保留名称。
//
// 单个 Manifest 的语法/保留核心/内置归属校验已由 plugin.Manifest.Validate
// 完成；这里补充同一次扫描中不同插件之间重复声明同一 namespace 的检查。
func CheckStateNamespaces(manifests []ManifestInfo) []LockIssue {
	owners := make(map[string]ManifestInfo)
	var issues []LockIssue
	sorted := append([]ManifestInfo(nil), manifests...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Manifest.Name != sorted[j].Manifest.Name {
			return sorted[i].Manifest.Name < sorted[j].Manifest.Name
		}
		return sorted[i].Pos.String() < sorted[j].Pos.String()
	})
	for _, info := range sorted {
		var namespaces []string
		namespaces = append(namespaces, info.Manifest.StateNamespaces...)
		namespaces = append(namespaces, info.Manifest.RebuildableStateNamespaces...)
		for _, namespace := range namespaces {
			if err := core.ValidateStateNamespace(namespace); err != nil {
				issues = append(issues, LockIssue{
					Pos: info.Pos, Plugin: info.Manifest.Name,
					Message: fmt.Sprintf("state namespace %q: %v", namespace, err),
				})
				continue
			}
			if owner, ok := core.BuiltinStateNamespaceOwner(namespace); ok && owner != info.Manifest.Name {
				issues = append(issues, LockIssue{
					Pos: info.Pos, Plugin: info.Manifest.Name,
					Message: fmt.Sprintf("state namespace %q is reserved for builtin plugin %q", namespace, owner),
				})
				continue
			}
			if prev, dup := owners[namespace]; dup && prev.Manifest.Name != info.Manifest.Name {
				issues = append(issues, LockIssue{
					Pos: info.Pos, Plugin: info.Manifest.Name,
					Message: fmt.Sprintf("state namespace %q is already claimed by plugin %q (%s)",
						namespace, prev.Manifest.Name, prev.Pos),
				})
				continue
			}
			owners[namespace] = info
		}
	}
	return issues
}
