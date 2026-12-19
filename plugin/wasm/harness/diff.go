package harness

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// Diff 是一条可操作的 fixture 断言差异（JSON 路径 + 期望/实际）。
type Diff struct {
	Path     string `json:"path,omitempty"`
	Message  string `json:"message"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
}

// String 返回人类可读的一行差异。
func (d Diff) String() string {
	if d.Path == "" {
		return d.Message
	}
	if d.Message != "" {
		return fmt.Sprintf("%s: %s", d.Path, d.Message)
	}
	if d.Expected != "" || d.Actual != "" {
		return fmt.Sprintf("%s: expected %s, got %s", d.Path, d.Expected, d.Actual)
	}
	return d.Path
}

// FormatDiffs 将差异列表格式化为多行文本；空列表返回空串。
func FormatDiffs(diffs []Diff) string {
	if len(diffs) == 0 {
		return ""
	}
	lines := make([]string, len(diffs))
	for i, diff := range diffs {
		lines[i] = "  - " + diff.String()
	}
	return strings.Join(lines, "\n")
}

// normalizeJSON 通过 jsonx 往返把任意结构规范化为 map[string]any/[]any/float64/string/bool/nil，
// 保证期望与实际两侧类型一致（数字统一为 float64，map 键确定排序）。
func normalizeJSON(value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	data, err := jsonx.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out any
	if err := jsonx.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func describeJSON(value any) string {
	if value == nil {
		return "null"
	}
	data, err := jsonx.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%v", value)
	}
	// jsonx 输出不含多余空白；字符串保留引号便于辨认。
	return string(data)
}

// matchSubset 按"期望字段子集"比较 expected 与 actual：
//   - 对象：expected 的每个键都必须存在于 actual 且递归匹配；actual 允许额外字段；
//   - 数组：长度必须一致，逐项按同一规则递归匹配；
//   - 标量：值必须相等。
//
// 用于 effect/host_call 匹配：guest 省略的 id/dedup_key/shard_key 由宿主补齐，
// fixture 只声明需要断言的行为字段；数组长度严格比较以捕获多余/缺失效果或调用。
func matchSubset(expected, actual any, path string, diffs *[]Diff) {
	switch exp := expected.(type) {
	case map[string]any:
		act, ok := actual.(map[string]any)
		if !ok {
			*diffs = append(*diffs, Diff{Path: path, Message: fmt.Sprintf("expected object, got %s", typeName(actual))})
			return
		}
		keys := make([]string, 0, len(exp))
		for key := range exp {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			child := joinPath(path, key)
			actValue, exists := act[key]
			if !exists {
				*diffs = append(*diffs, Diff{Path: child, Message: fmt.Sprintf("missing field (expected %s)", describeJSON(exp[key]))})
				continue
			}
			matchSubset(exp[key], actValue, child, diffs)
		}
	case []map[string]any:
		// 仅用于 programmer-facing 期望列表；转换为 []any 后递归。
		converted := make([]any, len(exp))
		for i, item := range exp {
			converted[i] = map[string]any(item)
		}
		matchSubset(converted, actual, path, diffs)
	case []any:
		act, ok := actual.([]any)
		if !ok {
			*diffs = append(*diffs, Diff{Path: path, Message: fmt.Sprintf("expected array, got %s", typeName(actual))})
			return
		}
		if len(exp) != len(act) {
			*diffs = append(*diffs, Diff{Path: path, Message: fmt.Sprintf("expected %d item(s), got %d (expected %s, got %s)",
				len(exp), len(act), describeJSON(expected), describeJSON(actual))})
			return
		}
		for i := range exp {
			matchSubset(exp[i], act[i], fmt.Sprintf("%s[%d]", path, i), diffs)
		}
	default:
		if !reflect.DeepEqual(expected, actual) {
			*diffs = append(*diffs, Diff{
				Path:     path,
				Expected: describeJSON(expected),
				Actual:   describeJSON(actual),
			})
		}
	}
}

func joinPath(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}

func typeName(value any) string {
	if value == nil {
		return "null"
	}
	switch value.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	default:
		return fmt.Sprintf("%T", value)
	}
}

// compareExact 严格比较期望与实际（用于 state 列表：多余的状态变更必须失败）。
func compareExact(expected, actual any, path string, diffs *[]Diff) {
	switch exp := expected.(type) {
	case map[string]any:
		act, ok := actual.(map[string]any)
		if !ok {
			*diffs = append(*diffs, Diff{Path: path, Message: fmt.Sprintf("expected object, got %s", typeName(actual))})
			return
		}
		keys := make([]string, 0, len(exp)+len(act))
		seen := make(map[string]struct{}, len(exp))
		for key := range exp {
			keys = append(keys, key)
			seen[key] = struct{}{}
		}
		for key := range act {
			if _, ok := seen[key]; !ok {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			child := joinPath(path, key)
			expValue, expOK := exp[key]
			actValue, actOK := act[key]
			if !expOK {
				*diffs = append(*diffs, Diff{Path: child, Message: fmt.Sprintf("unexpected field %s", describeJSON(actValue))})
				continue
			}
			if !actOK {
				*diffs = append(*diffs, Diff{Path: child, Message: fmt.Sprintf("missing field (expected %s)", describeJSON(expValue))})
				continue
			}
			compareExact(expValue, actValue, child, diffs)
		}
	case []any:
		act, ok := actual.([]any)
		if !ok {
			*diffs = append(*diffs, Diff{Path: path, Message: fmt.Sprintf("expected array, got %s", typeName(actual))})
			return
		}
		if len(exp) != len(act) {
			*diffs = append(*diffs, Diff{Path: path, Message: fmt.Sprintf("expected %d item(s), got %d (expected %s, got %s)",
				len(exp), len(act), describeJSON(expected), describeJSON(actual))})
			return
		}
		for i := range exp {
			compareExact(exp[i], act[i], fmt.Sprintf("%s[%d]", path, i), diffs)
		}
	default:
		if !reflect.DeepEqual(expected, actual) {
			*diffs = append(*diffs, Diff{Path: path, Expected: describeJSON(expected), Actual: describeJSON(actual)})
		}
	}
}
