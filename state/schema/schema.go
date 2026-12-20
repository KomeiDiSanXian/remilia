// Package schema 定义 v2 持久化状态记录的版本/schema 校验契约。
//
// 约定：
//   - 记录是 JSON 对象且带整数 `schema_version` 字段时，属于版本化记录；
//   - 已知 namespace 的记录必须带当前版本 `schema_version`；缺少字段或
//     `schema_version=0`（v2.0 前预发布数据）返回 [ErrMissingSchemaVersion]，
//     不再按 legacy 0 静默升级（#679）；
//   - `schema_version` 高于当前二进制支持的上限时返回 [ErrFutureVersion]
//     （fail closed），调用方必须保留原始字节，不得覆盖或删除；
//   - 已知 namespace/key 形状的记录为空、空白、非 JSON 对象（null/数组/数字/
//     字符串）或 JSON 损坏、`schema_version` 非整数时返回 [ErrCorrupt]；
//   - 未知 namespace/未知 key 形状不在此层判断（由具体组件/插件解释）；这些
//     形状的非对象/非 JSON 数据保持 legacy 兼容行为。
//
// 记录按完整 namespace（账号键 tenant/platform/account 前缀之后）与 key 形状解析；
// 插件子命名空间（例如 <account>/my.ns/ai.kb 或 <account>/plugin/<plugin>/...）
// 不会被按末尾路径段误分类为核心状态。
//
// 当前版本化记录清单（见 docs/v2/compatibility.md）：
//   - fsm：session JSON schema_version=1
//   - scheduler：job / claim JSON schema_version=1
//   - jobs / job（builtin/jobs）：job JSON schema_version=1
//   - ai.session / ai.policy / ai.budget：schema_version=1
//   - ai.kb：document（key `doc:` 前缀）schema_version=2；索引 meta/document
//     （key `idx:` 前缀）schema_version=1
//   - ai.quota：账号配额 usage/policy（key `account:` 前缀）schema_version=1
//   - interaction：AI 审批记录（key `approval:` 前缀）schema_version=1；
//     interaction token 记录（key `token:`）未带 schema_version，不在此层校验
//   - connector:<name>：轮询游标（key `cursor`）schema_version=1
//
// 显式记录但不在此层校验（schema_version 字段缺失或不属于 state/schema）：
//   - fsm-end：tombstone 十进制字符串，不是 JSON 对象
//   - qos：持久化桶使用 `schema` 字段而非 `schema_version`
//   - identity / permission / acl / 其它内置插件状态：当前无 schema_version 字段
//   - plugin 运行时状态：由 plugin.Manifest.StateSchemaVersion 与
//     plugin/state_schema.go 校验
package schema

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	// LegacyVersion 表示缺少 schema_version 字段的未版本化/未知 namespace 记录版本。
	// 已知 namespace 不再接受该版本（#679）。
	LegacyVersion = 0
	// CurrentVersion 是大多数版本化记录的当前版本（1）；ai.kb 文档为 2，见规则表。
	CurrentVersion = 1
)

var (
	// ErrFutureVersion 表示记录 schema_version 高于当前二进制支持版本。
	ErrFutureVersion = errors.New("state/schema: unsupported future schema version")
	// ErrCorrupt 表示记录 JSON 损坏或 schema_version 字段非法。
	ErrCorrupt = errors.New("state/schema: corrupt record")
	// ErrMissingSchemaVersion 表示已知 namespace 的记录缺少 schema_version
	// （v2.0 前预发布数据不保证兼容；调用方必须保留原始字节，不得覆盖）。
	ErrMissingSchemaVersion = errors.New("state/schema: missing schema_version")
)

// Issue 描述一条记录的 schema 不兼容/损坏诊断（不含记录值）。
type Issue struct {
	Namespace     string `json:"namespace"`
	Key           string `json:"key"`
	SchemaVersion int    `json:"schema_version"`
	Supported     int    `json:"supported"`
	Reason        string `json:"reason"`
	Err           error  `json:"-"`
}

// Error 汇总多条 schema 诊断并返回 typed sentinel。
type Error struct {
	Issues []Issue
}

func (e *Error) Error() string {
	if e == nil || len(e.Issues) == 0 {
		return ErrFutureVersion.Error()
	}
	first := e.Issues[0]
	msg := fmt.Sprintf("state/schema: %s record %s/%s schema_version=%d supported=%d: %s",
		strings.TrimSpace(first.Reason), first.Namespace, first.Key,
		first.SchemaVersion, first.Supported, first.Err)
	if len(e.Issues) > 1 {
		msg += fmt.Sprintf(" (+%d more)", len(e.Issues)-1)
	}
	return msg
}

func (e *Error) Unwrap() error {
	if e == nil || len(e.Issues) == 0 {
		return ErrFutureVersion
	}
	return e.Issues[0].Err
}

var namespaceVersions = map[string]int{
	"fsm":         1,
	"scheduler":   1,
	"jobs":        1,
	"job":         1,
	"ai.session":  1,
	"ai.policy":   1,
	"ai.budget":   1,
	"ai.quota":    1,
	"ai.kb":       2, // 文档 v2；索引 v1 通过 SupportedVersionFor 按 key 解析
	"interaction": 1,
}

// logicalStateNamespace 从完整记录 namespace 中解析逻辑 namespace。
//
// 账号状态记录使用规范四段布局 <tenant>/<platform>/<account>/<logical-namespace>，
// 账号键固定 3 段；逻辑 namespace 取前 3 段之后的全部路径，因此
// <account>/my.ns/ai.kb 会解析为 my.ns/ai.kb（未知），不会被降级成 ai.kb。
// tenant 可以是任意非空值（包括 plugin/wasm/connector 或以 @ 开头），规范四段
// 账号路径始终解析；保留的 @node/@cluster 根前缀属于 node/cluster 插件作用域
// 状态，不被当作账号前缀。#702
//
// 该解析不会误分类合法的插件作用域布局：native/builtin 根状态为
// plugin/<plugin>/<namespace>（3 段），WASM 账号状态为
// wasm/<tenant>/<platform>/<account>/<plugin>/<namespace>（6 段，剥离后仍为
// 3 段未知逻辑路径），node/cluster 使用 @node/... 与 @cluster/... 根前缀；
// 账号内插件子命名空间（<account>/plugin/<plugin>/... 等）剥离账号前缀后
// 以 plugin 开头，不是已知核心 namespace。同时保留直接逻辑 namespace（无前缀）
// 的调用形态，以及历史单元测试使用的 acct/<logical> 单段前缀简写。
func logicalStateNamespace(namespace string) string {
	ns := strings.TrimSpace(namespace)
	if ns == "" {
		return ""
	}
	parts := strings.Split(ns, "/")
	switch len(parts) {
	case 1:
		return parts[0]
	case 2:
		// 兼容既有 schema 单元测试/工具使用的 acct/<logical> 简写；其它二段
		// 路径（如 my.ns/ai.kb、@cluster/scheduler）保留完整形态按未知处理。
		if parts[0] == "acct" && parts[1] != "" {
			return parts[1]
		}
		return ns
	default:
		if len(parts) < 4 || !looksLikeAccountPrefix(parts[:3]) {
			return ns
		}
		return strings.Join(parts[3:], "/")
	}
}

func looksLikeAccountPrefix(parts []string) bool {
	if len(parts) != 3 {
		return false
	}
	if slices.Contains(parts, "") {
		return false
	}
	// @node/<node-id>/... 与 @cluster/... 是保留的 node/cluster 插件作用域
	// 物理 namespace 根；即使 tenant 看起来像 @tenant，这两类根也不能当作账号。
	// 其它 @ 前缀 tenant（例如 @tenant/onebot/10001/fsm）是规范账号路径，
	// 在物理布局上与 @node/@cluster 不重叠（ValidPluginScopeNamespace 只接受
	// 这两类根）。
	switch parts[0] {
	case "@node", "@cluster":
		return false
	}
	// 仅 platform/account 段拒绝 @ 前缀，避免把异常插件路径误判为账号键。
	if strings.HasPrefix(parts[1], "@") || strings.HasPrefix(parts[2], "@") {
		return false
	}
	return true
}

func isConnectorLogicalNamespace(logical string) bool {
	if !strings.HasPrefix(logical, "connector:") {
		return false
	}
	name := strings.TrimPrefix(logical, "connector:")
	return name != "" && !strings.Contains(name, "/")
}

func exactNamespaceVersion(logical string) (int, bool) {
	version, ok := namespaceVersions[logical]
	return version, ok
}

// SupportedVersion 返回已知 namespace 的最高兼容 schema 版本。
//
// ai.kb 同时包含 v2 文档与 v1 索引记录，本函数返回该 namespace 的最大支持版本 2；
// 需要按记录 key 精确分辨时使用 [SupportedVersionFor]。
func SupportedVersion(namespace string) (int, bool) {
	logical := logicalStateNamespace(namespace)
	if logical == "" {
		return 0, false
	}
	if version, ok := exactNamespaceVersion(logical); ok {
		return version, true
	}
	if isConnectorLogicalNamespace(logical) {
		return 1, true
	}
	return 0, false
}

// SupportedVersionFor 按完整 namespace 与 key 形状返回该记录的最高兼容 schema 版本。
//
// 未知 namespace 或已知 namespace 中未定义的 key 形状返回 (0, false)，表示
// state/schema 不校验该记录（由具体组件/插件负责任务内版本校验）。
func SupportedVersionFor(namespace, key string) (int, bool) {
	logical := logicalStateNamespace(namespace)
	if logical == "" {
		return 0, false
	}
	switch logical {
	case "ai.kb":
		switch {
		case strings.HasPrefix(key, "doc:"):
			return 2, true
		case strings.HasPrefix(key, "idx:"):
			return 1, true
		default:
			return 0, false
		}
	case "interaction":
		if strings.HasPrefix(key, "approval:") {
			return 1, true
		}
		return 0, false
	}
	if version, ok := exactNamespaceVersion(logical); ok {
		return version, true
	}
	if isConnectorLogicalNamespace(logical) {
		if key == "cursor" {
			return 1, true
		}
		return 0, false
	}
	return 0, false
}

// Inspect 返回版本化记录的 schema_version；未知 namespace/key 形状缺少字段
// 返回 LegacyVersion，已知记录缺少字段返回 ErrMissingSchemaVersion。
// 已知形状的空值/非对象/损坏 JSON 返回 *Error 包裹 ErrCorrupt；不兼容/损坏
// 时返回带 namespace/key 的 *Error。
func Inspect(namespace, key string, raw []byte) (int, error) {
	max, known := SupportedVersionFor(namespace, key)
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if known {
			return 0, newCorruptError(namespace, key, max, "empty record")
		}
		return LegacyVersion, nil
	}
	if trimmed[0] != '{' {
		if known {
			return 0, newCorruptError(namespace, key, max, "record is not a JSON object")
		}
		return LegacyVersion, nil
	}
	var probe map[string]jsonx.RawMessage
	if err := jsonx.Unmarshal(trimmed, &probe); err != nil {
		if known {
			return 0, newCorruptError(namespace, key, max, "invalid JSON")
		}
		return LegacyVersion, nil
	}
	rawVersion, ok := probe["schema_version"]
	if !ok {
		if known {
			return 0, &Error{Issues: []Issue{{
				Namespace: namespace, Key: key, SchemaVersion: LegacyVersion, Supported: max,
				Reason: "missing_schema_version", Err: fmt.Errorf("%w (want %d)", ErrMissingSchemaVersion, max),
			}}}
		}
		return LegacyVersion, nil
	}
	ver, err := parseVersion(rawVersion)
	if err != nil {
		sup, _ := SupportedVersionFor(namespace, key)
		return 0, &Error{Issues: []Issue{{
			Namespace: namespace, Key: key, SchemaVersion: ver, Supported: sup,
			Reason: "corrupt", Err: fmt.Errorf("%w: invalid schema_version", ErrCorrupt),
		}}}
	}
	if !known {
		return ver, nil
	}
	if ver < 0 {
		return ver, &Error{Issues: []Issue{{
			Namespace: namespace, Key: key, SchemaVersion: ver, Supported: max,
			Reason: "corrupt", Err: fmt.Errorf("%w: negative schema_version", ErrCorrupt),
		}}}
	}
	if ver == LegacyVersion {
		return ver, &Error{Issues: []Issue{{
			Namespace: namespace, Key: key, SchemaVersion: ver, Supported: max,
			Reason: "missing_schema_version", Err: fmt.Errorf("%w: schema_version 0 is not supported (want %d)", ErrMissingSchemaVersion, max),
		}}}
	}
	if ver > max {
		return ver, &Error{Issues: []Issue{{
			Namespace: namespace, Key: key, SchemaVersion: ver, Supported: max,
			Reason: "incompatible", Err: fmt.Errorf("%w: got %d want <= %d", ErrFutureVersion, ver, max),
		}}}
	}
	return ver, nil
}

func newCorruptError(namespace, key string, supported int, detail string) *Error {
	return &Error{Issues: []Issue{{
		Namespace: namespace, Key: key, SchemaVersion: LegacyVersion, Supported: supported,
		Reason: "corrupt", Err: fmt.Errorf("%w: %s", ErrCorrupt, detail),
	}}}
}

func parseVersion(raw jsonx.RawMessage) (int, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text[0] == '"' {
		if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
			// 拒绝字符串形式的版本号，保持严格 schema。
			return 0, errors.New("schema_version must be an integer")
		}
		return 0, errors.New("schema_version must be an integer")
	}
	// 拒绝小数/指数等非整数值。
	if strings.ContainsAny(text, ".eE") {
		return 0, errors.New("schema_version must be an integer")
	}
	return strconv.Atoi(text)
}

// Check 校验单条记录；无问题时返回 nil。
func Check(namespace, key string, raw []byte) error {
	_, err := Inspect(namespace, key, raw)
	return err
}

// InspectEntries 批量检查记录并返回全部 Issue（确定性按 namespace/key 排序由调用方输入顺序决定）。
func InspectEntries(entries []Entry) []Issue {
	var issues []Issue
	for _, entry := range entries {
		if _, err := Inspect(entry.Namespace, entry.Key, entry.Value); err != nil {
			if schemaErr, ok := errors.AsType[*Error](err); ok {
				issues = append(issues, schemaErr.Issues...)
			}
		}
	}
	return issues
}

// Entry 是 InspectEntries 的最小输入。
type Entry struct {
	Namespace string
	Key       string
	Value     []byte
}
