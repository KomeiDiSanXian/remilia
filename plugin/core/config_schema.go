package core

import (
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// 配置字段的期望类型。ConfigField.Type 取这些值之一（空串等价于 "any"）。
const (
	// ConfigTypeString 表示字符串。
	ConfigTypeString = "string"
	// ConfigTypeInt 表示整数；接受 YAML 解析出的 int 以及取值为整数的 float。
	ConfigTypeInt = "int"
	// ConfigTypeFloat 表示有限浮点数；接受有限 float 以及整数（归一化为 float64），
	// NaN/±Inf 一律拒绝（#574）。
	ConfigTypeFloat = "float"
	// ConfigTypeBool 表示布尔值。
	ConfigTypeBool = "bool"
	// ConfigTypeDuration 表示时长；接受 time.Duration 或可被 time.ParseDuration 解析的字符串。
	ConfigTypeDuration = "duration"
	// ConfigTypeStringList 表示字符串列表；[]any 中元素必须都是字符串（归一化为 []string）。
	ConfigTypeStringList = "string_list"
	// ConfigTypeSecret 表示敏感字符串（#425）；值按 string 处理，校验错误与日志中永不回显原值。
	ConfigTypeSecret = "secret"
	// ConfigTypeFilePath 表示文件路径字符串（#425）；校验非空、无控制字符，可选 must_exist。
	ConfigTypeFilePath = "file_path"
	// ConfigTypeAny 表示不做类型检查。
	ConfigTypeAny = "any"
)

// ConfigCondition 是字段条件校验（#425）：当另一个配置键满足条件时生效。
//
// Op 取值：equals（默认）、not_equals、in、not_in、non_empty、empty。
// 条件比较使用配置值的规范化字符串形式；nil/缺失在 non_empty 下为 false、empty 下为 true。
type ConfigCondition struct {
	// Key 是被比较的另一个 schema 字段键名。
	Key string `yaml:"key" json:"key"`
	// Op 是条件运算符；空串等价于 equals。
	Op string `yaml:"op,omitempty" json:"op,omitempty"`
	// Value 是 equals/not_equals 的比较值。
	Value any `yaml:"value,omitempty" json:"value,omitempty"`
	// Values 是 in/not_in 的候选值集合。
	Values []any `yaml:"values,omitempty" json:"values,omitempty"`
}

// ConfigField 声明 plugins.<name> 的一个配置字段。
//
// 示例：
//
//	ConfigSchema: []plugin.ConfigField{
//	    {Key: "mode", Type: plugin.ConfigTypeString, Required: true, Enum: []string{"fast", "safe"}, Description: "运行模式"},
//	    {Key: "timeout", Type: plugin.ConfigTypeDuration, Default: "10s"},
//	    {Key: "limit", Type: plugin.ConfigTypeInt, Default: 100, Min: plugin.Number(1), Max: plugin.Number(1000)},
//	    {Key: "token", Type: plugin.ConfigTypeSecret, Required: true},
//	    {Key: "cert", Type: plugin.ConfigTypeFilePath, RequiredIf: &plugin.ConfigCondition{Key: "mode", Value: "safe"}},
//	}
type ConfigField struct {
	// Default 是缺省值；仅在 Key 缺失（或为 null）时填入。Required 与 Default 互斥。
	Default any `yaml:"default,omitempty" json:"default,omitempty"`
	// Min 是闭区间下界（#425）：数值型为数值下界；字符串为 rune 长度；string_list 为元素个数。
	Min *float64 `yaml:"min,omitempty" json:"min,omitempty"`
	// Max 是闭区间上界（#425）；语义同 Min。
	Max *float64 `yaml:"max,omitempty" json:"max,omitempty"`
	// RequiredIf 表示条件必填（#425）：条件满足时该键必须显式配置（或由 Default 提供）。
	RequiredIf *ConfigCondition `yaml:"required_if,omitempty" json:"required_if,omitempty"`
	// When 表示条件校验（#425）：条件不满足时跳过 enum/pattern/min/max 校验（类型与转换仍执行）。
	When *ConfigCondition `yaml:"when,omitempty" json:"when,omitempty"`
	re   *regexp.Regexp
	// Key 是配置键名（必填）。
	Key string `yaml:"key" json:"key"`
	// Type 是期望类型，取值见 ConfigType* 常量；空串等价于 ConfigTypeAny。
	// 为便于从 v1 迁移，也接受 "[]string"、"float64"、"map" 写法。
	Type string `yaml:"type,omitempty" json:"type,omitempty"`
	// Description 是面向用户的说明（不参与校验）。
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	// Pattern 是 string/secret/file_path（以及 string_list 每个元素）必须匹配的 Go RE2 正则（#425）。
	Pattern string `yaml:"pattern,omitempty" json:"pattern,omitempty"`
	// Regex 是 Pattern 的别名（YAML/JSON 兼容字段）；两者不能同时设置。
	Regex string `yaml:"regex,omitempty" json:"regex,omitempty"`
	typ   string
	// Enum 限制允许取值（#425）；适用于 string/secret/file_path/int/float/bool。
	Enum []string `yaml:"enum,omitempty" json:"enum,omitempty"`
	// Required 表示该键必须由用户显式配置。
	Required bool `yaml:"required,omitempty" json:"required,omitempty"`
	// Secret 标记该字段值为敏感值（#425）：校验错误、诊断日志与审计不会回显原值。
	Secret bool `yaml:"secret,omitempty" json:"secret,omitempty"`
	// MustExist 仅用于 file_path：为 true 时校验路径存在且是普通文件（#425）。
	MustExist bool `yaml:"must_exist,omitempty" json:"must_exist,omitempty"`
	secret    bool // 归一化后是否按 secret 处理（Type=secret 或 Secret=true）
}

// Number 返回 float64 指针，便于在 ConfigField 中书写 Min/Max 边界。
//
//go:fix inline
func Number(v float64) *float64 { return new(v) }

// IsSecret 报告字段是否应按敏感值脱敏（Type=secret 或 Secret=true）。
func (f ConfigField) IsSecret() bool {
	if f.Secret {
		return true
	}
	typ, err := normalizeConfigType(f.Type)
	return err == nil && typ == ConfigTypeSecret
}

// HostReservedConfigKeys 返回 Host 配置层保留键集合的副本。
//
// "enabled" 用于在 plugins.<name> 中显式停用插件，即使未在 ConfigSchema 中
// 声明也不会被当作未知键拒绝，并会原样保留给插件读取。调用方修改返回值不会
// 影响后续校验。
func HostReservedConfigKeys() map[string]bool {
	return map[string]bool{"enabled": true}
}

// ValidateConfig 按 schema 校验一份插件配置，返回填充默认值后的新 map。
//
// 语义：
//   - schema 为空时不做任何校验，返回 raw 的浅拷贝；
//   - schema 中未声明的键视为错误（未知键），便于在启动前发现拼写错误；
//   - Host 配置层保留键（HostReservedConfigKeys，例如 "enabled"）即使未在
//     schema 中声明也允许出现并原样保留；
//   - 值为 null 等价于缺失：有 Default 填默认值，Required 则报错；
//   - 已知键按声明类型校验，并在必要时归一化（如 float64(3) -> int(3)、[]any -> []string）；
//   - enum/pattern/min/max/secret/file_path 与 required_if/when 条件校验见 ConfigField；
//   - 不会修改 raw；返回值是独立 map，可安全交给插件使用。
//
// schema 定义本身非法（重复键、未知类型、Required+Default、默认值类型不符、
// 非法正则/边界、条件引用未知键等）时也会返回错误；这类错误通常在 Registry.Register
// 阶段就会被拒绝。
func ValidateConfig(schema []ConfigField, raw map[string]any) (map[string]any, error) {
	return validateConfig(schema, raw, HostReservedConfigKeys())
}

// ValidateConfigWithReserved 与 ValidateConfig 相同，并允许调用方声明额外保留键
// 即使未出现在 schema 中也不报未知键；Host 配置层保留键始终生效。
func ValidateConfigWithReserved(schema []ConfigField, raw map[string]any, reserved map[string]bool) (map[string]any, error) {
	merged := HostReservedConfigKeys()
	for key, allowed := range reserved {
		if allowed {
			merged[key] = true
		}
	}
	return validateConfig(schema, raw, merged)
}

// validateConfig 是 ValidateConfig 的内部实现；reserved 中的键即使未在 schema
// 中声明也允许出现（Host 用它放行配置层的保留键，如 "enabled"）。
func validateConfig(schema []ConfigField, raw map[string]any, reserved map[string]bool) (map[string]any, error) {
	fields, keys, err := compileConfigSchema(schema)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(raw))
	maps.Copy(out, raw)
	if len(fields) > 0 {
		var unknown []string
		for key := range raw {
			if _, ok := fields[key]; ok {
				continue
			}
			if reserved[key] {
				continue
			}
			unknown = append(unknown, key)
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return nil, fmt.Errorf("unknown config key(s) %s (allowed: %s)", quoteConfigKeys(unknown), strings.Join(keys, ", "))
		}
	}
	// effective 保存用于条件判断的值：显式值优先，否则使用默认值。
	effective := make(map[string]any, len(keys))
	for _, key := range keys {
		field := fields[key]
		if value, ok := raw[key]; ok && value != nil {
			effective[key] = value
			continue
		}
		if field.Default != nil {
			effective[key] = field.Default
		}
	}
	for _, key := range keys {
		field := fields[key]
		value, ok := raw[key]
		if !ok || value == nil {
			if field.Default != nil {
				if err := validateFieldConstraints(key, field, field.Default, effective); err != nil {
					return nil, err
				}
				out[key] = cloneConfigValue(field.Default)
				continue
			}
			required, why := fieldRequiredFor(field, effective)
			if required {
				if why != "" {
					return nil, fmt.Errorf("required config key %q is missing (%s)", key, why)
				}
				return nil, fmt.Errorf("required config key %q is missing", key)
			}
			delete(out, key)
			continue
		}
		coerced, err := coerceConfigValueTyped(key, field, value)
		if err != nil {
			return nil, err
		}
		if err := validateFieldConstraints(key, field, coerced, effective); err != nil {
			return nil, err
		}
		out[key] = coerced
	}
	return out, nil
}

// compileConfigSchema 校验 schema 定义并返回按 Key 索引的字段与排序后的键列表。
func compileConfigSchema(schema []ConfigField) (map[string]ConfigField, []string, error) {
	fields := make(map[string]ConfigField, len(schema))
	keys := make([]string, 0, len(schema))
	for i, field := range schema {
		key := strings.TrimSpace(field.Key)
		if key == "" {
			return nil, nil, fmt.Errorf("plugin: config schema field[%d] has an empty key", i)
		}
		if _, dup := fields[key]; dup {
			return nil, nil, fmt.Errorf("plugin: config schema has duplicate key %q", key)
		}
		typ, err := normalizeConfigType(field.Type)
		if err != nil {
			return nil, nil, fmt.Errorf("plugin: config schema %q: %w", key, err)
		}
		field.Key = key
		field.Type = typ
		field.secret = field.Secret || typ == ConfigTypeSecret
		field.typ = typ
		if err := compileFieldConstraints(&field); err != nil {
			return nil, nil, fmt.Errorf("plugin: config schema %q: %w", key, err)
		}
		if field.Required && field.Default != nil {
			return nil, nil, fmt.Errorf("plugin: config schema %q: required field must not declare a default", key)
		}
		if field.Default != nil {
			defaultValue, err := coerceConfigValueTyped(key, field, field.Default)
			if err != nil {
				return nil, nil, fmt.Errorf("plugin: config schema %q: invalid default: %w", key, err)
			}
			// 默认值也按声明类型归一化，避免 Config 中出现 float64(3) 这类跨类型值。
			field.Default = defaultValue
		}
		fields[key] = field
		keys = append(keys, key)
	}
	sort.Strings(keys)
	// 条件引用必须在同一 schema 中声明，且不能自引用；同时校验默认值自身满足约束。
	defaults := make(map[string]any, len(keys))
	for _, key := range keys {
		if fields[key].Default != nil {
			defaults[key] = fields[key].Default
		}
	}
	for _, key := range keys {
		field := fields[key]
		for name, cond := range map[string]*ConfigCondition{"required_if": field.RequiredIf, "when": field.When} {
			if cond == nil {
				continue
			}
			if _, ok := fields[cond.Key]; !ok {
				return nil, nil, fmt.Errorf("plugin: config schema %q: %s references unknown key %q", key, name, cond.Key)
			}
			if cond.Key == key {
				return nil, nil, fmt.Errorf("plugin: config schema %q: %s must not reference the field itself", key, name)
			}
		}
		if field.Default != nil {
			if err := validateFieldConstraints(key, field, field.Default, defaults); err != nil {
				return nil, nil, fmt.Errorf("plugin: config schema %q: invalid default: %w", key, err)
			}
		}
	}
	return fields, keys, nil
}

func compileFieldConstraints(field *ConfigField) error {
	// Pattern / Regex 别名。
	if strings.TrimSpace(field.Pattern) != "" && strings.TrimSpace(field.Regex) != "" {
		return fmt.Errorf("pattern and regex are aliases; set only one")
	}
	pattern := strings.TrimSpace(field.Pattern)
	if pattern == "" {
		pattern = strings.TrimSpace(field.Regex)
	}
	if pattern != "" {
		switch field.typ {
		case ConfigTypeString, ConfigTypeSecret, ConfigTypeFilePath, ConfigTypeStringList:
		default:
			return fmt.Errorf("pattern/regex is not supported for type %s", field.typ)
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return fmt.Errorf("invalid pattern %q: %w", pattern, err)
		}
		field.re = re
	}
	// Enum 支持标量类型；校验每个枚举项可解析。
	if len(field.Enum) > 0 {
		switch field.typ {
		case ConfigTypeString, ConfigTypeSecret, ConfigTypeFilePath:
		case ConfigTypeInt:
			for _, item := range field.Enum {
				if _, err := strconv.Atoi(strings.TrimSpace(item)); err != nil {
					return fmt.Errorf("enum value %q is not a valid int", item)
				}
			}
		case ConfigTypeFloat:
			for _, item := range field.Enum {
				if _, err := strconv.ParseFloat(strings.TrimSpace(item), 64); err != nil {
					return fmt.Errorf("enum value %q is not a valid float", item)
				}
			}
		case ConfigTypeBool:
			for _, item := range field.Enum {
				if _, err := strconv.ParseBool(strings.TrimSpace(item)); err != nil {
					return fmt.Errorf("enum value %q is not a valid bool", item)
				}
			}
		default:
			return fmt.Errorf("enum is not supported for type %s", field.typ)
		}
		seen := make(map[string]struct{}, len(field.Enum))
		for _, item := range field.Enum {
			if _, dup := seen[item]; dup {
				return fmt.Errorf("enum contains duplicate value %q", item)
			}
			seen[item] = struct{}{}
		}
	}
	// Min / Max 边界。
	if field.Min != nil || field.Max != nil {
		switch field.typ {
		case ConfigTypeInt, ConfigTypeFloat, ConfigTypeString, ConfigTypeSecret, ConfigTypeFilePath, ConfigTypeStringList:
		default:
			return fmt.Errorf("min/max is not supported for type %s", field.typ)
		}
		if (field.Min != nil && (math.IsNaN(*field.Min) || math.IsInf(*field.Min, 0))) ||
			(field.Max != nil && (math.IsNaN(*field.Max) || math.IsInf(*field.Max, 0))) {
			return fmt.Errorf("min/max must be finite numbers")
		}
		if field.Min != nil && field.Max != nil && *field.Min > *field.Max {
			return fmt.Errorf("min %v is greater than max %v", *field.Min, *field.Max)
		}
	}
	if field.MustExist && field.typ != ConfigTypeFilePath {
		return fmt.Errorf("must_exist is only supported for file_path")
	}
	// 条件结构。
	for name, cond := range map[string]*ConfigCondition{"required_if": field.RequiredIf, "when": field.When} {
		if cond == nil {
			continue
		}
		if _, err := normalizeConfigCondition(*cond); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

type compiledCondition struct {
	key    string
	op     string
	value  string
	values []string
}

func normalizeConfigCondition(cond ConfigCondition) (compiledCondition, error) {
	key := strings.TrimSpace(cond.Key)
	if key == "" {
		return compiledCondition{}, fmt.Errorf("condition key is required")
	}
	op := strings.ToLower(strings.TrimSpace(cond.Op))
	if op == "" {
		op = "equals"
	}
	switch op {
	case "equals", "not_equals":
		return compiledCondition{key: key, op: op, value: scalarString(cond.Value)}, nil
	case "in", "not_in":
		if len(cond.Values) == 0 {
			return compiledCondition{}, fmt.Errorf("condition op %q requires values", op)
		}
		values := make([]string, len(cond.Values))
		for i, v := range cond.Values {
			values[i] = scalarString(v)
		}
		return compiledCondition{key: key, op: op, values: values}, nil
	case "non_empty", "empty":
		return compiledCondition{key: key, op: op}, nil
	default:
		return compiledCondition{}, fmt.Errorf("unknown condition op %q (want equals|not_equals|in|not_in|non_empty|empty)", cond.Op)
	}
}

func conditionMatches(cond *ConfigCondition, effective map[string]any) bool {
	if cond == nil {
		return true
	}
	compiled, err := normalizeConfigCondition(*cond)
	if err != nil {
		return false
	}
	value, ok := effective[compiled.key]
	if !ok || value == nil {
		value = nil
	}
	switch compiled.op {
	case "equals":
		return scalarString(value) == compiled.value
	case "not_equals":
		return scalarString(value) != compiled.value
	case "in":
		actual := scalarString(value)
		return slices.Contains(compiled.values, actual)
	case "not_in":
		actual := scalarString(value)
		return !slices.Contains(compiled.values, actual)
	case "non_empty":
		return !isEmptyConfigValue(value)
	case "empty":
		return isEmptyConfigValue(value)
	default:
		return false
	}
}

func isEmptyConfigValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []string:
		return len(v) == 0
	case []any:
		return len(v) == 0
	default:
		return false
	}
}

func scalarString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case time.Duration:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'g', -1, 32)
	case int:
		return strconv.Itoa(v)
	case int8:
		return strconv.FormatInt(int64(v), 10)
	case int16:
		return strconv.FormatInt(int64(v), 10)
	case int32:
		return strconv.FormatInt(int64(v), 10)
	case int64:
		return strconv.FormatInt(v, 10)
	case uint:
		return strconv.FormatUint(uint64(v), 10)
	case uint8:
		return strconv.FormatUint(uint64(v), 10)
	case uint16:
		return strconv.FormatUint(uint64(v), 10)
	case uint32:
		return strconv.FormatUint(uint64(v), 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	default:
		return fmt.Sprint(v)
	}
}

func fieldRequiredFor(field ConfigField, effective map[string]any) (bool, string) {
	if field.Required {
		return true, ""
	}
	if field.RequiredIf == nil {
		return false, ""
	}
	if !conditionMatches(field.RequiredIf, effective) {
		return false, ""
	}
	compiled, _ := normalizeConfigCondition(*field.RequiredIf)
	return true, fmt.Sprintf("required when %q %s %s", compiled.key, compiled.op, describeCondition(compiled))
}

func describeCondition(compiled compiledCondition) string {
	switch compiled.op {
	case "in", "not_in":
		return "[" + strings.Join(compiled.values, ", ") + "]"
	case "non_empty", "empty":
		return ""
	default:
		return fmt.Sprintf("%q", compiled.value)
	}
}

func validateFieldConstraints(key string, field ConfigField, value any, effective map[string]any) error {
	if !conditionMatches(field.When, effective) {
		return nil
	}
	secret := field.secret
	displayValue := func(s string) string {
		if secret {
			return `"[REDACTED]"`
		}
		return fmt.Sprintf("%q", s)
	}
	// Enum。
	if len(field.Enum) > 0 {
		actual := scalarString(value)
		allowed := false
		for _, item := range field.Enum {
			if actual == item || (field.typ != ConfigTypeString && field.typ != ConfigTypeSecret && field.typ != ConfigTypeFilePath && scalarString(parseEnumScalar(field.typ, item)) == actual) {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("config key %q: value %s is not one of [%s]", key, displayValue(actual), strings.Join(field.Enum, ", "))
		}
	}
	// Pattern / Regex。
	if field.re != nil {
		if field.typ == ConfigTypeStringList {
			items, _ := value.([]string)
			for i, item := range items {
				if !field.re.MatchString(item) {
					return fmt.Errorf("config key %q: element %d: value %s does not match pattern %q", key, i, displayValue(item), field.re.String())
				}
			}
		} else if s, ok := value.(string); ok && !field.re.MatchString(s) {
			return fmt.Errorf("config key %q: value %s does not match pattern %q", key, displayValue(s), field.re.String())
		}
	}
	// Min / Max。
	if field.Min != nil || field.Max != nil {
		switch field.typ {
		case ConfigTypeInt:
			n := float64(value.(int))
			if field.Min != nil && n < *field.Min {
				return fmt.Errorf("config key %q: value %s is less than minimum %s", key, displayValue(scalarString(value)), formatBound(*field.Min))
			}
			if field.Max != nil && n > *field.Max {
				return fmt.Errorf("config key %q: value %s is greater than maximum %s", key, displayValue(scalarString(value)), formatBound(*field.Max))
			}
		case ConfigTypeFloat:
			n := value.(float64)
			if field.Min != nil && n < *field.Min {
				return fmt.Errorf("config key %q: value %s is less than minimum %s", key, displayValue(scalarString(value)), formatBound(*field.Min))
			}
			if field.Max != nil && n > *field.Max {
				return fmt.Errorf("config key %q: value %s is greater than maximum %s", key, displayValue(scalarString(value)), formatBound(*field.Max))
			}
		case ConfigTypeString, ConfigTypeSecret, ConfigTypeFilePath:
			s := value.(string)
			length := float64(utf8.RuneCountInString(s))
			if field.Min != nil && length < *field.Min {
				return fmt.Errorf("config key %q: length %d is less than minimum %s", key, int(length), formatBound(*field.Min))
			}
			if field.Max != nil && length > *field.Max {
				return fmt.Errorf("config key %q: length %d is greater than maximum %s", key, int(length), formatBound(*field.Max))
			}
		case ConfigTypeStringList:
			items := value.([]string)
			length := float64(len(items))
			if field.Min != nil && length < *field.Min {
				return fmt.Errorf("config key %q: list length %d is less than minimum %s", key, len(items), formatBound(*field.Min))
			}
			if field.Max != nil && length > *field.Max {
				return fmt.Errorf("config key %q: list length %d is greater than maximum %s", key, len(items), formatBound(*field.Max))
			}
		}
	}
	// file_path 的 must_exist 校验。
	if field.typ == ConfigTypeFilePath && field.MustExist {
		path := value.(string)
		info, err := os.Stat(path)
		displayPath := path
		if secret {
			displayPath = "[REDACTED]"
		}
		if err != nil {
			if secret {
				return fmt.Errorf("config key %q: file path %q does not exist or is not readable", key, displayPath)
			}
			return fmt.Errorf("config key %q: file path %q does not exist or is not readable: %v", key, displayPath, err)
		}
		if info.IsDir() {
			return fmt.Errorf("config key %q: file path %q is a directory, want a file", key, displayPath)
		}
	}
	return nil
}

func parseEnumScalar(typ, item string) any {
	switch typ {
	case ConfigTypeInt:
		if n, err := strconv.Atoi(strings.TrimSpace(item)); err == nil {
			return n
		}
	case ConfigTypeFloat:
		if f, err := strconv.ParseFloat(strings.TrimSpace(item), 64); err == nil {
			return f
		}
	case ConfigTypeBool:
		if b, err := strconv.ParseBool(strings.TrimSpace(item)); err == nil {
			return b
		}
	}
	return item
}

func formatBound(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// ValidateConfigSchema 只校验 ConfigField 列表定义本身是否合法（键非空/不重复、
// 类型受支持、Required 与 Default 不冲突、默认值类型与约束正确、条件引用有效）。
func ValidateConfigSchema(schema []ConfigField) error {
	return validateConfigSchema(schema)
}

// validateConfigSchema 只校验 schema 定义本身（Registry.Register 用于快速失败）。
func validateConfigSchema(schema []ConfigField) error {
	_, _, err := compileConfigSchema(schema)
	return err
}

func normalizeConfigType(typ string) (string, error) {
	switch t := strings.ToLower(strings.TrimSpace(typ)); t {
	case "", ConfigTypeAny:
		return ConfigTypeAny, nil
	case ConfigTypeString:
		return ConfigTypeString, nil
	case ConfigTypeInt:
		return ConfigTypeInt, nil
	case ConfigTypeFloat:
		return ConfigTypeFloat, nil
	case ConfigTypeBool:
		return ConfigTypeBool, nil
	case ConfigTypeDuration:
		return ConfigTypeDuration, nil
	case ConfigTypeStringList:
		return ConfigTypeStringList, nil
	case ConfigTypeSecret:
		return ConfigTypeSecret, nil
	case ConfigTypeFilePath:
		return ConfigTypeFilePath, nil
	case "filepath", "path":
		// 兼容简写。
		return ConfigTypeFilePath, nil
	case "[]string":
		// 兼容 v1 写法。
		return ConfigTypeStringList, nil
	case "float64":
		// 兼容 v1 写法。
		return ConfigTypeFloat, nil
	case "map":
		// 兼容 v1 写法：v2 不细分 map，按 any 处理。
		return ConfigTypeAny, nil
	default:
		return "", fmt.Errorf("unknown config type %q (want %s)", typ,
			strings.Join([]string{ConfigTypeString, ConfigTypeInt, ConfigTypeFloat, ConfigTypeBool, ConfigTypeDuration, ConfigTypeStringList, ConfigTypeSecret, ConfigTypeFilePath, ConfigTypeAny}, "|"))
	}
}

func coerceConfigValueTyped(key string, field ConfigField, value any) (any, error) {
	typ := field.typ
	if typ == "" {
		var err error
		typ, err = normalizeConfigType(field.Type)
		if err != nil {
			return nil, err
		}
	}
	secret := field.secret || field.Secret || typ == ConfigTypeSecret
	switch typ {
	case ConfigTypeAny:
		return value, nil
	case ConfigTypeString:
		s, ok := value.(string)
		if !ok {
			return nil, configTypeError(key, typ, value)
		}
		return s, nil
	case ConfigTypeSecret:
		s, ok := value.(string)
		if !ok {
			return nil, configTypeError(key, typ, value)
		}
		return s, nil
	case ConfigTypeFilePath:
		s, ok := value.(string)
		if !ok {
			return nil, configTypeError(key, typ, value)
		}
		if strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("config key %q: expected non-empty file path", key)
		}
		if !utf8.ValidString(s) || strings.ContainsRune(s, 0) || containsConfigControl(s) {
			return nil, fmt.Errorf("config key %q: file path contains invalid control characters", key)
		}
		if filepath.Clean(s) == "." {
			return nil, fmt.Errorf("config key %q: file path must name a file", key)
		}
		return s, nil
	case ConfigTypeInt:
		n, ok := toInt(value)
		if !ok {
			return nil, configTypeError(key, typ, value)
		}
		return n, nil
	case ConfigTypeFloat:
		f, ok := toFloat(value)
		if !ok {
			return nil, configTypeError(key, typ, value)
		}
		return f, nil
	case ConfigTypeBool:
		b, ok := value.(bool)
		if !ok {
			return nil, configTypeError(key, typ, value)
		}
		return b, nil
	case ConfigTypeDuration:
		switch v := value.(type) {
		case time.Duration:
			return v, nil
		case string:
			trimmed := strings.TrimSpace(v)
			if _, err := time.ParseDuration(trimmed); err != nil {
				if secret {
					return nil, fmt.Errorf("config key %q: invalid duration [REDACTED]", key)
				}
				return nil, fmt.Errorf("config key %q: invalid duration %q: %w", key, v, err)
			}
			return trimmed, nil
		default:
			return nil, configTypeError(key, typ, value)
		}
	case ConfigTypeStringList:
		switch v := value.(type) {
		case []string:
			return append([]string(nil), v...), nil
		case []any:
			out := make([]string, 0, len(v))
			for i, item := range v {
				s, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("config key %q: element %d: expected string, got %T", key, i, item)
				}
				out = append(out, s)
			}
			return out, nil
		default:
			return nil, configTypeError(key, typ, value)
		}
	default:
		return nil, fmt.Errorf("config key %q: unsupported type %q", key, typ)
	}
}

func containsConfigControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func configTypeError(key, typ string, value any) error {
	return fmt.Errorf("config key %q: expected %s, got %T", key, typ, value)
}

// toInt 接受 Go 的整数族与取值为整数的浮点数。
func toInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int8:
		return int(v), true
	case int16:
		return int(v), true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case uint:
		return int(v), true
	case uint8:
		return int(v), true
	case uint16:
		return int(v), true
	case uint32:
		return int(v), true
	case uint64:
		if v > math.MaxInt {
			return 0, false
		}
		return int(v), true
	case float32:
		return floatToInt(float64(v))
	case float64:
		return floatToInt(v)
	default:
		return 0, false
	}
}

func floatToInt(f float64) (int, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, false
	}
	// float64(math.MaxInt) 会舍入为 2^(bits-1)，因此上界必须按
	// [MinInt, -MinInt) 半开判断，避免 int(f) 溢出回绕（#539）。
	minInt := float64(math.MinInt)
	if f < minInt || f >= -minInt {
		return 0, false
	}
	return int(f), true
}

// toFloat 接受有限浮点族与整数族；NaN/±Inf 无法满足 Min/Max 比较，必须拒绝（#574）。
func toFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		n, ok := toInt(value)
		if !ok {
			return 0, false
		}
		return float64(n), true
	}
}

// cloneConfigValue 避免多个插件实例共享可变默认值。
func cloneConfigValue(value any) any {
	switch v := value.(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		return append([]any(nil), v...)
	case map[string]any:
		out := make(map[string]any, len(v))
		maps.Copy(out, v)
		return out
	default:
		return value
	}
}

func quoteConfigKeys(keys []string) string {
	quoted := make([]string, len(keys))
	for i, key := range keys {
		quoted[i] = fmt.Sprintf("%q", key)
	}
	return strings.Join(quoted, ", ")
}
