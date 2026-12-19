package plugin

import (
	"fmt"
	"maps"
	"math"
	"sort"
	"strings"
	"time"
)

// 配置字段的期望类型。ConfigField.Type 取这些值之一（空串等价于 "any"）。
const (
	// ConfigTypeString 表示字符串。
	ConfigTypeString = "string"
	// ConfigTypeInt 表示整数；接受 YAML 解析出的 int 以及取值为整数的 float。
	ConfigTypeInt = "int"
	// ConfigTypeFloat 表示浮点数；接受 float 以及整数（归一化为 float64）。
	ConfigTypeFloat = "float"
	// ConfigTypeBool 表示布尔值。
	ConfigTypeBool = "bool"
	// ConfigTypeDuration 表示时长；接受 time.Duration 或可被 time.ParseDuration 解析的字符串。
	ConfigTypeDuration = "duration"
	// ConfigTypeStringList 表示字符串列表；[]any 中元素必须都是字符串（归一化为 []string）。
	ConfigTypeStringList = "string_list"
	// ConfigTypeAny 表示不做类型检查。
	ConfigTypeAny = "any"
)

// ConfigField 声明 plugins.<name> 的一个配置字段。
//
// 示例：
//
//	ConfigSchema: []plugin.ConfigField{
//	    {Key: "mode", Type: plugin.ConfigTypeString, Required: true, Description: "运行模式"},
//	    {Key: "timeout", Type: plugin.ConfigTypeDuration, Default: "10s"},
//	    {Key: "limit", Type: plugin.ConfigTypeInt, Default: 100},
//	}
type ConfigField struct {
	// Key 是配置键名（必填）。
	Key string
	// Type 是期望类型，取值见 ConfigType* 常量；空串等价于 ConfigTypeAny。
	// 为便于从 v1 迁移，也接受 "[]string"、"float64"、"map" 写法。
	Type string
	// Required 表示该键必须由用户显式配置。
	Required bool
	// Default 是缺省值；仅在 Key 缺失（或为 null）时填入。Required 与 Default 互斥。
	Default any
	// Description 是面向用户的说明（不参与校验）。
	Description string
}

// ValidateConfig 按 schema 校验一份插件配置，返回填充默认值后的新 map。
//
// 语义：
//   - schema 为空时不做任何校验，返回 raw 的浅拷贝；
//   - schema 中未声明的键视为错误（未知键），便于在启动前发现拼写错误；
//   - 值为 null 等价于缺失：有 Default 填默认值，Required 则报错；
//   - 已知键按声明类型校验，并在必要时归一化（如 float64(3) -> int(3)、[]any -> []string）；
//   - 不会修改 raw；返回值是独立 map，可安全交给插件使用。
//
// schema 定义本身非法（重复键、未知类型、Required+Default、默认值类型不符）时也会
// 返回错误；这类错误通常在 Registry.Register 阶段就会被拒绝。
func ValidateConfig(schema []ConfigField, raw map[string]any) (map[string]any, error) {
	return validateConfig(schema, raw, nil)
}

// validateConfig 是 ValidateConfig 的内部实现；reserved 中的键即使未在 schema
// 中声明也允许出现（Host 用它放行配置层的保留键，如 "enabled"）。
func validateConfig(schema []ConfigField, raw map[string]any, reserved map[string]bool) (map[string]any, error) {
	fields, keys, err := compileConfigSchema(schema)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(raw)+len(fields))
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
	for _, key := range keys {
		field := fields[key]
		value, ok := raw[key]
		if !ok || value == nil {
			switch {
			case field.Required:
				return nil, fmt.Errorf("required config key %q is missing", key)
			case field.Default != nil:
				out[key] = cloneConfigValue(field.Default)
			default:
				delete(out, key)
			}
			continue
		}
		coerced, err := coerceConfigValue(key, field.Type, value)
		if err != nil {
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
		if field.Required && field.Default != nil {
			return nil, nil, fmt.Errorf("plugin: config schema %q: required field must not declare a default", key)
		}
		if field.Default != nil {
			defaultValue, err := coerceConfigValue(key, typ, field.Default)
			if err != nil {
				return nil, nil, fmt.Errorf("plugin: config schema %q: invalid default: %w", key, err)
			}
			// 默认值也按声明类型归一化，避免 Config 中出现 float64(3) 这类跨类型值。
			field.Default = defaultValue
		}
		field.Key = key
		field.Type = typ
		fields[key] = field
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return fields, keys, nil
}

// ValidateConfigSchema 只校验 ConfigField 列表定义本身是否合法（键非空/不重复、
// 类型受支持、Required 与 Default 不冲突、默认值类型正确）。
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
			strings.Join([]string{ConfigTypeString, ConfigTypeInt, ConfigTypeFloat, ConfigTypeBool, ConfigTypeDuration, ConfigTypeStringList, ConfigTypeAny}, "|"))
	}
}

func coerceConfigValue(key, typ string, value any) (any, error) {
	switch typ {
	case ConfigTypeAny:
		return value, nil
	case ConfigTypeString:
		s, ok := value.(string)
		if !ok {
			return nil, configTypeError(key, typ, value)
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
	if f < math.MinInt || f > math.MaxInt {
		return 0, false
	}
	return int(f), true
}

// toFloat 接受浮点族与整数族。
func toFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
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
