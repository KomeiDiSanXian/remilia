// Package schema 定义 v2 持久化状态记录的版本/schema 校验契约。
//
// 约定：
//   - 记录是 JSON 对象且带整数 `schema_version` 字段时，属于版本化记录；
//   - 缺少 `schema_version` 的历史/未版本化记录按 legacy（版本 0）读取，
//     由拥有者在下次写入时升级到当前版本；
//   - `schema_version` 高于当前二进制支持的上限时返回 [ErrFutureVersion]
//     （fail closed），调用方必须保留原始字节，不得覆盖或删除；
//   - JSON 损坏或 `schema_version` 非整数返回 [ErrCorrupt]；
//   - 未知 namespace/非 JSON 数据不在此层判断（由具体组件/插件解释）。
//
// 当前版本化记录清单（见 docs/v2/compatibility.md）：
//   - fsm：session JSON schema_version=1
//   - scheduler：job / claim JSON schema_version=1
//   - jobs / job（builtin/jobs）：job JSON schema_version=1
//   - ai.session / ai.policy / ai.budget：schema_version=1
//   - ai.kb：document / index meta / index document schema_version=1
package schema

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	// LegacyVersion 表示缺少 schema_version 字段的历史记录版本。
	LegacyVersion = 0
	// CurrentVersion 是通用当前版本（各组件已知最高兼容版本为 1）。
	CurrentVersion = 1
)

var (
	// ErrFutureVersion 表示记录 schema_version 高于当前二进制支持版本。
	ErrFutureVersion = errors.New("state/schema: unsupported future schema version")
	// ErrCorrupt 表示记录 JSON 损坏或 schema_version 字段非法。
	ErrCorrupt = errors.New("state/schema: corrupt record")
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

// SupportedVersion 返回已知 namespace 的最高兼容 schema 版本。
func SupportedVersion(namespace string) (int, bool) {
	ns := strings.TrimSpace(namespace)
	if idx := strings.LastIndex(ns, "/"); idx >= 0 {
		ns = ns[idx+1:]
	}
	switch ns {
	case "fsm", "scheduler", "jobs", "job",
		"ai.session", "ai.policy", "ai.budget", "ai.kb":
		return CurrentVersion, true
	default:
		return 0, false
	}
}

// Inspect 返回版本化记录的 schema_version；缺少字段返回 LegacyVersion。
// 不兼容/损坏时返回带 namespace/key 的 *Error。
func Inspect(namespace, key string, raw []byte) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return LegacyVersion, nil
	}
	var probe map[string]jsonx.RawMessage
	if err := jsonx.Unmarshal(trimmed, &probe); err != nil {
		if _, known := SupportedVersion(namespace); known {
			ver := LegacyVersion
			sup, _ := SupportedVersion(namespace)
			return 0, &Error{Issues: []Issue{{
				Namespace: namespace, Key: key, SchemaVersion: ver, Supported: sup,
				Reason: "corrupt", Err: fmt.Errorf("%w: invalid JSON", ErrCorrupt),
			}}}
		}
		return LegacyVersion, nil
	}
	rawVersion, ok := probe["schema_version"]
	if !ok {
		return LegacyVersion, nil
	}
	ver, err := parseVersion(rawVersion)
	if err != nil {
		sup, _ := SupportedVersion(namespace)
		return 0, &Error{Issues: []Issue{{
			Namespace: namespace, Key: key, Supported: sup,
			Reason: "corrupt", Err: fmt.Errorf("%w: invalid schema_version", ErrCorrupt),
		}}}
	}
	max, known := SupportedVersion(namespace)
	if !known {
		return ver, nil
	}
	if ver < 0 {
		return ver, &Error{Issues: []Issue{{
			Namespace: namespace, Key: key, SchemaVersion: ver, Supported: max,
			Reason: "corrupt", Err: fmt.Errorf("%w: negative schema_version", ErrCorrupt),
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
