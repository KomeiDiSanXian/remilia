package core

import (
	"errors"
	"fmt"
	"strings"
)

// StateNamespaceDeclaration 描述一个插件拥有的 state namespace。
type StateNamespaceDeclaration struct {
	Plugin      string `json:"plugin"`
	Namespace   string `json:"namespace"`
	Rebuildable bool   `json:"rebuildable,omitempty"`
}

// ReservedCoreStateNamespaces 返回框架核心保留的 namespace/前缀（每次返回新切片）。
//
// 核心/框架代码直接使用这些 namespace（例如 fsm、scheduler、connector:<name>）；
// 插件 Manifest 不得声明，插件 Context.State 也不得访问。
func ReservedCoreStateNamespaces() []string {
	return []string{
		"fsm", "fsm-end", "scheduler", "qos", "state",
		"cache", "rebuildable",
		"plugin", "wasm", "connector", "identity",
		// 仅由框架/发行版核心工具使用的命名空间：v1 导入器写入的权限导入状态、
		// doctor 只读探测使用的诊断 namespace（#673）。
		"permission-import", "doctor",
	}
}

// IsSharedFrameworkStateNamespace 报告 namespace 是否为框架共享状态空间（#559/#650）：
// 交互 Router 与 AI 审批都使用 interaction namespace 持久化 token/审批记录，
// 需允许参与交互协议的插件直接访问（不映射到 plugin/<name>/ 前缀）。
func IsSharedFrameworkStateNamespace(namespace string) bool {
	namespace = strings.TrimSpace(namespace)
	return namespace == "interaction" || strings.HasPrefix(namespace, "interaction/")
}

// IsReservedCoreStateNamespace 报告 namespace 或其前缀是否属于框架核心保留。
func IsReservedCoreStateNamespace(namespace string) bool {
	namespace = strings.TrimSpace(namespace)
	for _, reserved := range ReservedCoreStateNamespaces() {
		if namespace == reserved || strings.HasPrefix(namespace, reserved+"/") || strings.HasPrefix(namespace, reserved+":") {
			return true
		}
	}
	return false
}

// ValidateStateNamespace 校验插件声明的 namespace 语法。
func ValidateStateNamespace(namespace string) error {
	if namespace == "" {
		return errors.New("state namespace is required")
	}
	if len(namespace) > 64 {
		return fmt.Errorf("state namespace %q exceeds 64 bytes", namespace)
	}
	if IsReservedCoreStateNamespace(namespace) {
		return fmt.Errorf("state namespace %q is reserved for core framework state", namespace)
	}
	for i, r := range namespace {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if i == 0 && (r < 'a' || r > 'z') {
			valid = false
		}
		if !valid {
			return fmt.Errorf("state namespace %q must match ^[a-z][a-z0-9._-]{0,63}$", namespace)
		}
	}
	return nil
}

// BuiltinStateNamespaces 返回内置插件声明的 state namespace 清单（新切片）。
func BuiltinStateNamespaces() []StateNamespaceDeclaration {
	return []StateNamespaceDeclaration{
		{Plugin: "ai", Namespace: "ai.session"},
		{Plugin: "ai", Namespace: "ai.policy"},
		{Plugin: "ai", Namespace: "ai.budget"},
		{Plugin: "ai", Namespace: "ai.kb"},
		{Plugin: "ai", Namespace: "ai.quota"},
		{Plugin: "acl", Namespace: "acl"},
		{Plugin: "antispam", Namespace: "antispam"},
		{Plugin: "autoresponder", Namespace: "autoresponder"},
		{Plugin: "broadcast", Namespace: "broadcast"},
		{Plugin: "customcommands", Namespace: "customcommands"},
		{Plugin: "i18n", Namespace: "i18n"},
		{Plugin: "interactions", Namespace: "interaction"},
		{Plugin: "jobs", Namespace: "jobs"},
		{Plugin: "keywordfilter", Namespace: "keywordfilter"},
		{Plugin: "moderation", Namespace: "moderation"},
		{Plugin: "permission", Namespace: "permission"},
		{Plugin: "pluginctrl", Namespace: "pluginctrl"},
		{Plugin: "ratelimit", Namespace: "ratelimit"},
		{Plugin: "remind", Namespace: "remind"},
		{Plugin: "stats", Namespace: "stats"},
		{Plugin: "subscription", Namespace: "subscription"},
		{Plugin: "updater", Namespace: "updater"},
		{Plugin: "verifycode", Namespace: "verifycode"},
		{Plugin: "welcome", Namespace: "welcome"},
		{Plugin: "workflow", Namespace: "workflow"},
		{Plugin: "workflow", Namespace: "workflow-dedup"},
	}
}

// BuiltinStateNamespaceInfo 返回内置 namespace 声明（含 rebuildable）。
func BuiltinStateNamespaceInfo(namespace string) (StateNamespaceDeclaration, bool) {
	namespace = strings.TrimSpace(namespace)
	for _, decl := range BuiltinStateNamespaces() {
		if namespace == decl.Namespace || strings.HasPrefix(namespace, decl.Namespace+"/") {
			return decl, true
		}
	}
	return StateNamespaceDeclaration{}, false
}

// BuiltinStateNamespaceOwner 返回内置 namespace 的拥有者插件名。
func BuiltinStateNamespaceOwner(namespace string) (string, bool) {
	decl, ok := BuiltinStateNamespaceInfo(namespace)
	if !ok {
		return "", false
	}
	return decl.Plugin, true
}

// ValidateStateNamespaceDeclarations 校验一个 Manifest 的 state namespace 声明。
func ValidateStateNamespaceDeclarations(m Manifest) error {
	seen := make(map[string]bool, len(m.StateNamespaces)+len(m.RebuildableStateNamespaces))
	check := func(namespace string, rebuildable bool) error {
		if err := ValidateStateNamespace(namespace); err != nil {
			return err
		}
		if seen[namespace] {
			return fmt.Errorf("duplicate state namespace %q", namespace)
		}
		seen[namespace] = true
		if owner, ok := BuiltinStateNamespaceOwner(namespace); ok {
			if owner != m.Name || m.Source != SourceBuiltin {
				if owner != m.Name {
					return fmt.Errorf("state namespace %q is reserved for builtin plugin %q", namespace, owner)
				}
				return fmt.Errorf("state namespace %q is reserved for builtin source plugins", namespace)
			}
		}
		_ = rebuildable
		return nil
	}
	for _, namespace := range m.StateNamespaces {
		if err := check(namespace, false); err != nil {
			return err
		}
	}
	for _, namespace := range m.RebuildableStateNamespaces {
		if err := check(namespace, true); err != nil {
			return err
		}
	}
	return nil
}

// DeclaredStateNamespaces 返回插件声明的 namespace 集合（含 rebuildable 标记）。
func DeclaredStateNamespaces(m Manifest) map[string]bool {
	if len(m.StateNamespaces) == 0 && len(m.RebuildableStateNamespaces) == 0 {
		return nil
	}
	out := make(map[string]bool, len(m.StateNamespaces)+len(m.RebuildableStateNamespaces))
	for _, ns := range m.StateNamespaces {
		out[ns] = false
	}
	for _, ns := range m.RebuildableStateNamespaces {
		out[ns] = true
	}
	return out
}
