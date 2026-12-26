package command

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ArgType 是命令参数的类型标识。
//
// 空值按 ArgText 处理，便于只关心参数名的简单定义。
type ArgType string

const (
	// ArgText 是原样字符串。
	ArgText ArgType = "text"
	// ArgInt 是十进制整数（int64）。
	ArgInt ArgType = "int"
	// ArgFloat 是浮点数（float64）。
	ArgFloat ArgType = "float"
	// ArgBool 是布尔值；接受 true/false、yes/no、on/off、1/0。
	ArgBool ArgType = "bool"
	// ArgDuration 是时长（time.Duration）；支持 5m、10s 等写法，
	// 纯数字按秒解释。
	ArgDuration ArgType = "duration"
	// ArgUser 是平台用户标识（@提及或用户 ID），按文本保存。
	ArgUser ArgType = "user"
)

// Argument 描述一个位置参数。
//
// 参数按声明顺序与 Invocation.Args 一一对应；Required 参数必须排在可选
// 参数之前（否则绑定存在歧义，Validate 会拒绝）。
type Argument struct {
	// Name 是参数名，同时也是 Bound 命名查找的键。
	Name string `json:"name"`
	// Type 是参数类型；空值表示 text。
	Type ArgType `json:"type,omitempty"`
	// Required 表示必须提供。
	Required bool `json:"required,omitempty"`
	// Default 是缺省值；与 Required 互斥。文本按 Type 解析后再使用。
	Default string `json:"default,omitempty"`
	// Choices 是允许的原始文本值；与 Pattern 互斥。
	Choices []string `json:"choices,omitempty"`
	// Pattern 是原始文本必须匹配的正则；与 Choices 互斥。
	Pattern string `json:"pattern,omitempty"`
	// Min/Max 约束数值范围（int/float/duration）或文本长度（text/user）。
	// bool 参数不允许设置范围。
	Min *float64 `json:"min,omitempty"`
	Max *float64 `json:"max,omitempty"`
	// Usage 是一句话说明，用于帮助信息。
	Usage string `json:"usage,omitempty"`
	// Example 是一个示例值，用于帮助信息。
	Example string `json:"example,omitempty"`
}

// Value 是一个已完成类型转换的参数值。
type Value struct {
	// Name 是参数名。
	Name string `json:"name"`
	// Type 是生效后的参数类型。
	Type ArgType `json:"type"`
	// Raw 是去除首尾空白后的原始文本；缺省值为空串。
	Raw string `json:"raw"`
	// Value 是转换后的值：text/user -> string、int -> int64、
	// float -> float64、bool -> bool、duration -> time.Duration。
	Value any `json:"value"`
}

// Bound 是一次成功绑定的结果。
//
// 零值 Bound 的 Validated 为 false；只有 Definition.Bind 成功返回的
// Bound 才会通过 Validated 检查。
type Bound struct {
	def     Definition
	values  []Value
	byName  map[string]int
	checked bool
}

// Validated 报告绑定是否已通过全部校验。
func (b Bound) Validated() bool { return b.checked }

// Definition 返回绑定所用的命令定义。
func (b Bound) Definition() Definition { return b.def }

// Len 返回已声明参数的数量。
func (b Bound) Len() int { return len(b.values) }

// Positional 返回按声明顺序排列的参数值副本。
func (b Bound) Positional() []Value {
	return append([]Value(nil), b.values...)
}

// At 返回第 i 个位置参数。
func (b Bound) At(i int) (Value, bool) {
	if i < 0 || i >= len(b.values) {
		return Value{}, false
	}
	return b.values[i], true
}

// Lookup 按参数名查找。
func (b Bound) Lookup(name string) (Value, bool) {
	idx, ok := b.byName[name]
	if !ok {
		return Value{}, false
	}
	return b.values[idx], true
}

// String 按参数名取字符串值。
func (b Bound) String(name string) (string, bool) {
	v, ok := b.Lookup(name)
	if !ok {
		return "", false
	}
	s, ok := v.Value.(string)
	return s, ok
}

// Int 按参数名取整数。
func (b Bound) Int(name string) (int64, bool) {
	v, ok := b.Lookup(name)
	if !ok {
		return 0, false
	}
	n, ok := v.Value.(int64)
	return n, ok
}

// Float 按参数名取浮点数。
func (b Bound) Float(name string) (float64, bool) {
	v, ok := b.Lookup(name)
	if !ok {
		return 0, false
	}
	f, ok := v.Value.(float64)
	return f, ok
}

// Bool 按参数名取布尔值。
func (b Bound) Bool(name string) (bool, bool) {
	v, ok := b.Lookup(name)
	if !ok {
		return false, false
	}
	bv, ok := v.Value.(bool)
	return bv, ok
}

// Duration 按参数名取时长。
func (b Bound) Duration(name string) (time.Duration, bool) {
	v, ok := b.Lookup(name)
	if !ok {
		return 0, false
	}
	d, ok := v.Value.(time.Duration)
	return d, ok
}

// Bind 按命令定义绑定并校验一次命令调用。
//
// 绑定顺序：先按位置消费 Invocation.Args，缺失的可选参数使用 Default，
// 再执行类型转换、Choices/Pattern/Min/Max 校验。未声明的多余位置参数
// 会被拒绝；需要原始参数的场景继续使用 Invocation.Args。
func (d Definition) Bind(inv Invocation) (Bound, error) {
	if err := d.Validate(); err != nil {
		return Bound{}, err
	}
	if len(inv.Args) > len(d.Arguments) {
		return Bound{}, fmt.Errorf("命令 %s 参数过多：最多 %d 个，实际 %d 个", d.Name, len(d.Arguments), len(inv.Args))
	}
	b := Bound{
		def:    d,
		values: make([]Value, 0, len(d.Arguments)),
		byName: make(map[string]int, len(d.Arguments)),
	}
	for i, arg := range d.Arguments {
		var display = "<" + arg.Name + ">"
		if i < len(inv.Args) {
			raw := strings.TrimSpace(inv.Args[i])
			if raw == "" && arg.Required {
				return Bound{}, fmt.Errorf("参数 %s 不能为空", display)
			}
			v, err := arg.bindValue(raw)
			if err != nil {
				return Bound{}, err
			}
			b.values = append(b.values, v)
			b.byName[arg.Name] = i
			continue
		}
		switch {
		case arg.Required:
			return Bound{}, fmt.Errorf("缺少必填参数 %s", display)
		case arg.Default != "":
			v, err := arg.bindValue(strings.TrimSpace(arg.Default))
			if err != nil {
				return Bound{}, fmt.Errorf("参数 %s 的默认值无效：%w", display, err)
			}
			b.values = append(b.values, v)
		default:
			zero := zeroValue(arg.effectiveType())
			// 回归 #722：缺省可选参数同样必须满足数值上下界，否则 Bound 会携带越界零值。
			if err := arg.checkNumericBounds(zero); err != nil {
				return Bound{}, err
			}
			b.values = append(b.values, Value{
				Name:  arg.Name,
				Type:  arg.effectiveType(),
				Raw:   "",
				Value: zero,
			})
		}
		b.byName[arg.Name] = i
	}
	b.checked = true
	return b, nil
}

// bindValue 转换并校验单个原始值，错误信息直接面向用户。
func (a Argument) bindValue(raw string) (Value, error) {
	value, err := coerceValue(a.effectiveType(), raw)
	if err != nil {
		return Value{}, fmt.Errorf("参数 <%s> %w", a.Name, err)
	}
	if err := a.checkValue(raw, value); err != nil {
		return Value{}, err
	}
	return Value{Name: a.Name, Type: a.effectiveType(), Raw: raw, Value: value}, nil
}

// checkValue 执行 Choices/Pattern/Min/Max 约束。
func (a Argument) checkValue(raw string, value any) error {
	if len(a.Choices) > 0 {
		matched := slices.Contains(a.Choices, raw)
		if !matched {
			return fmt.Errorf("参数 <%s> 的值 %q 不在可选范围（%s）内",
				a.Name, raw, strings.Join(a.Choices, "、"))
		}
	}
	if a.Pattern != "" {
		ok, err := regexp.MatchString(a.Pattern, raw)
		if err != nil {
			return fmt.Errorf("参数 <%s> 的格式规则无效：%w", a.Name, err)
		}
		if !ok {
			return fmt.Errorf("参数 <%s> 的值 %q 不符合格式 %s", a.Name, raw, a.Pattern)
		}
	}
	return a.checkNumericBounds(value)
}

// checkNumericBounds 校验数值/长度边界；非数值类型直接通过。
func (a Argument) checkNumericBounds(value any) error {
	num, ok := a.numericValue(value)
	if !ok {
		return nil
	}
	if a.Min != nil && num < *a.Min {
		return fmt.Errorf("参数 <%s> 不能小于 %s", a.Name, formatLimit(*a.Min))
	}
	if a.Max != nil && num > *a.Max {
		return fmt.Errorf("参数 <%s> 不能大于 %s", a.Name, formatLimit(*a.Max))
	}
	return nil
}

// numericValue 把可比较的量转换为 float64：数值直接转换，文本取字符数。
func (a Argument) numericValue(value any) (float64, bool) {
	switch a.effectiveType() {
	case ArgInt:
		v, ok := value.(int64)
		return float64(v), ok
	case ArgFloat:
		v, ok := value.(float64)
		return v, ok
	case ArgDuration:
		v, ok := value.(time.Duration)
		return v.Seconds(), ok
	case ArgText, ArgUser:
		v, ok := value.(string)
		return float64(utf8.RuneCountInString(v)), ok
	default:
		return 0, false
	}
}

// effectiveType 返回补齐默认值后的参数类型；空值视为 text。
func (a Argument) effectiveType() ArgType {
	if a.Type == "" {
		return ArgText
	}
	return a.Type
}

// validate 校验单个参数定义。
func (a Argument) validate(command string, index int, seen map[string]struct{}) error {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return fmt.Errorf("command %q: argument %d: name is required", command, index+1)
	}
	if strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("command %q: argument %q: name must not contain whitespace", command, name)
	}
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("command %q: argument %q: name must not start with '-'", command, name)
	}
	if _, dup := seen[name]; dup {
		return fmt.Errorf("command %q: duplicate argument %q", command, name)
	}
	seen[name] = struct{}{}
	typ := a.effectiveType()
	switch typ {
	case ArgText, ArgInt, ArgFloat, ArgBool, ArgDuration, ArgUser:
	default:
		return fmt.Errorf("command %q: argument %q: unknown type %q", command, name, a.Type)
	}
	if a.Required && a.Default != "" {
		return fmt.Errorf("command %q: argument %q: required argument must not declare a default", command, name)
	}
	if len(a.Choices) > 0 {
		if a.Pattern != "" {
			return fmt.Errorf("command %q: argument %q: choices and pattern are mutually exclusive", command, name)
		}
		for _, choice := range a.Choices {
			if strings.TrimSpace(choice) == "" {
				return fmt.Errorf("command %q: argument %q: choice must not be empty", command, name)
			}
		}
	}
	if a.Pattern != "" {
		if _, err := regexp.Compile(a.Pattern); err != nil {
			return fmt.Errorf("command %q: argument %q: invalid pattern %q: %w", command, name, a.Pattern, err)
		}
	}
	if (a.Min != nil || a.Max != nil) && typ == ArgBool {
		return fmt.Errorf("command %q: argument %q: bool argument must not declare min/max", command, name)
	}
	// 非有限边界会让所有数值比较恒为 false，必须拒绝（#539）。
	if (a.Min != nil && (math.IsNaN(*a.Min) || math.IsInf(*a.Min, 0))) ||
		(a.Max != nil && (math.IsNaN(*a.Max) || math.IsInf(*a.Max, 0))) {
		return fmt.Errorf("command %q: argument %q: min/max must be finite", command, name)
	}
	if a.Min != nil && a.Max != nil && *a.Min > *a.Max {
		return fmt.Errorf("command %q: argument %q: min %s is greater than max %s",
			command, name, formatLimit(*a.Min), formatLimit(*a.Max))
	}
	if a.Default != "" {
		value, err := coerceValue(typ, strings.TrimSpace(a.Default))
		if err != nil {
			return fmt.Errorf("command %q: argument %q: invalid default %q: %w", command, name, a.Default, err)
		}
		if err := a.checkValue(strings.TrimSpace(a.Default), value); err != nil {
			return fmt.Errorf("command %q: argument %q: invalid default: %w", command, name, err)
		}
	}
	return nil
}

// coerceValue 把原始文本转换为目标类型。
func coerceValue(typ ArgType, raw string) (any, error) {
	switch typ {
	case ArgText, ArgUser:
		return raw, nil
	case ArgInt:
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("需要整数，实际为 %q", raw)
		}
		return v, nil
	case ArgFloat:
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("需要数字，实际为 %q", raw)
		}
		// NaN/Inf 与 Min/Max 比较恒为 false，会绕过边界校验（#539）。
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("需要有限数字（不能为 NaN 或 Inf），实际为 %q", raw)
		}
		return v, nil
	case ArgBool:
		v, ok := parseBoolValue(raw)
		if !ok {
			return nil, fmt.Errorf("需要布尔值（true/false），实际为 %q", raw)
		}
		return v, nil
	case ArgDuration:
		v, err := parseDurationValue(raw)
		if err != nil {
			return nil, fmt.Errorf("需要时长（如 5m、10s），实际为 %q：%w", raw, err)
		}
		return v, nil
	default:
		return nil, fmt.Errorf("未知参数类型 %q", typ)
	}
}

func parseBoolValue(raw string) (bool, bool) {
	switch strings.ToLower(raw) {
	case "true", "1", "yes", "y", "on":
		return true, true
	case "false", "0", "no", "n", "off":
		return false, true
	default:
		return false, false
	}
}

func parseDurationValue(raw string) (time.Duration, error) {
	if d, err := time.ParseDuration(raw); err == nil {
		return d, nil
	}
	// 纯数字按秒解释，与常见管理命令一致。
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return 0, errors.New("时长超出可表示范围")
		}
		return 0, errors.New("格式无效")
	}
	// NaN/Inf 以及乘法溢出转 time.Duration 会得到饱和/回绕的错误值（#539）。
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, errors.New("时长必须是有限数值")
	}
	ns := f * float64(time.Second)
	// float64(MaxInt64) 会舍入为 2^63，因此上界必须按 [MinInt64, 2^63) 半开判断。
	if math.IsNaN(ns) || math.IsInf(ns, 0) || ns < float64(math.MinInt64) || ns >= -float64(math.MinInt64) {
		return 0, errors.New("时长超出可表示范围")
	}
	return time.Duration(ns), nil
}

func zeroValue(typ ArgType) any {
	switch typ {
	case ArgInt:
		return int64(0)
	case ArgFloat:
		return float64(0)
	case ArgBool:
		return false
	case ArgDuration:
		return time.Duration(0)
	default:
		return ""
	}
}

func formatLimit(v float64) string {
	// 仅在 int64 可精确表示范围内转换，避免极大/极小有限边界溢出。
	if v >= float64(math.MinInt64) && v < -float64(math.MinInt64) && v == math.Trunc(v) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}
