package command

import (
	"bytes"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// MaxCommandToolTimeout 是命令工具可声明的最大单次执行超时（#435）。
const MaxCommandToolTimeout = 5 * time.Minute

// ToolSpec 是命令显式 opt-in 为 AI 工具的声明（#435）。
//
// Definition.Tool 为 nil 时命令绝不会出现在 AI 工具目录中（包括管理命令、
// 破坏性命令与带权限命令）；启用时仍需同时满足命令自身 Permissions 与
// ToolPermission 派生的工具权限。
type ToolSpec struct {
	// Name 是暴露给模型的工具名；空值默认 cmd_<sanitized-command-name>。
	Name string `json:"name,omitempty"`
	// Description 覆盖工具描述；空值回退 Definition.Description/Summary。
	Description string `json:"description,omitempty"`
	// Permission 是工具权限串；空值默认 ai.tool.command.<command>。
	Permission string `json:"permission,omitempty"`
	// RequireApproval 表示调用前需要当前用户通过交互 token 批准。
	RequireApproval bool `json:"require_approval,omitempty"`
	// Timeout 是单次执行超时；0 使用 AI 插件默认工具超时，最大 5 分钟。
	Timeout time.Duration `json:"timeout,omitempty"`
}

func (d Definition) validateToolSpec() error {
	if d.Tool == nil {
		return nil
	}
	name := strings.TrimSpace(d.Tool.Name)
	if name != "" && !validCommandToolName(name) {
		return fmt.Errorf("command %q: invalid tool name %q", d.Name, d.Tool.Name)
	}
	if d.Tool.Timeout < 0 || d.Tool.Timeout > MaxCommandToolTimeout {
		return fmt.Errorf("command %q: tool.timeout must be in [0, %s]", d.Name, MaxCommandToolTimeout)
	}
	return nil
}

func (d Definition) validateFlags() error {
	if len(d.Flags) == 0 {
		return nil
	}
	argNames := make(map[string]struct{}, len(d.Arguments))
	for _, arg := range d.Arguments {
		argNames[strings.TrimSpace(arg.Name)] = struct{}{}
	}
	seen := make(map[string]struct{}, len(d.Flags))
	for i, flag := range d.Flags {
		if err := flag.validate(d.Name, i, seen); err != nil {
			return err
		}
		name := strings.TrimSpace(flag.Name)
		if _, conflict := argNames[name]; conflict {
			return fmt.Errorf("command %q: flag %q conflicts with positional argument", d.Name, name)
		}
	}
	return nil
}

func validCommandToolName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' || r == ':' {
			continue
		}
		return false
	}
	return true
}

// ToolName 返回命令作为 AI 工具的暴露名；未 opt-in 时返回空串。
func (d Definition) ToolName() string {
	if d.Tool == nil {
		return ""
	}
	if name := strings.TrimSpace(d.Tool.Name); name != "" {
		return name
	}
	name := "cmd_" + sanitizeCommandToolSegment(d.Name)
	if len(name) > 128 {
		name = name[:128]
	}
	return name
}

func sanitizeCommandToolSegment(value string) string {
	value = strings.TrimSpace(value)
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "command"
	}
	return out
}

// ToolPermission 返回命令工具默认权限串（可被 ToolSpec.Permission 覆盖）。
func (d Definition) ToolPermission() string {
	if d.Tool != nil {
		if permission := strings.TrimSpace(d.Tool.Permission); permission != "" {
			return permission
		}
	}
	return "ai.tool.command." + strings.TrimSpace(d.Name)
}

// ToolDescription 返回命令工具描述。
func (d Definition) ToolDescription() string {
	if d.Tool != nil {
		if desc := strings.TrimSpace(d.Tool.Description); desc != "" {
			return desc
		}
	}
	if desc := strings.TrimSpace(d.Description); desc != "" {
		return desc
	}
	if summary := strings.TrimSpace(d.Summary); summary != "" {
		return summary
	}
	if usage := strings.TrimSpace(d.Usage); usage != "" {
		return usage
	}
	return "命令 /" + strings.TrimSpace(d.Name)
}

// ToolRequiresApproval 报告命令工具是否需要交互审批。
func (d Definition) ToolRequiresApproval() bool {
	return d.Tool != nil && d.Tool.RequireApproval
}

// ToolTimeout 返回命令工具声明的单次执行超时；0 表示使用默认值。
func (d Definition) ToolTimeout() time.Duration {
	if d.Tool == nil {
		return 0
	}
	return d.Tool.Timeout
}

// ToolSchema 把已声明的类型化位置参数与 flags 映射为 JSON Schema（#435）。
//
// 输出确定性：properties 键按 jsonx 确定性排序；required 保持参数声明顺序；
// 拒绝未知字段（additionalProperties=false）。类型映射：text/user→string、
// int→integer、float→number、bool→boolean、duration→string(format=duration)。
// Choices→enum、Default→default、Min/Max→minimum/maximum（duration 为
// x-min-seconds/x-max-seconds，text/user 为 minLength/maxLength）、Pattern→pattern。
func (d Definition) ToolSchema() (jsonx.RawMessage, error) {
	if err := d.validateArguments(); err != nil {
		return nil, err
	}
	if err := d.validateFlags(); err != nil {
		return nil, err
	}
	properties := make(map[string]any, len(d.Arguments)+len(d.Flags))
	required := make([]string, 0, len(d.Arguments)+len(d.Flags))
	add := func(arg Argument, isFlag bool) error {
		typ := arg.effectiveType()
		prop := map[string]any{}
		switch typ {
		case ArgText, ArgUser:
			prop["type"] = "string"
		case ArgInt:
			prop["type"] = "integer"
		case ArgFloat:
			prop["type"] = "number"
		case ArgBool:
			prop["type"] = "boolean"
		case ArgDuration:
			prop["type"] = "string"
			prop["format"] = "duration"
		default:
			return fmt.Errorf("command %q: argument %q has unsupported type %q", d.Name, arg.Name, typ)
		}
		description := strings.TrimSpace(arg.Usage)
		if isFlag {
			if description == "" {
				description = "flag --" + arg.Name
			} else {
				description = "flag --" + arg.Name + "：" + description
			}
		}
		if description != "" {
			prop["description"] = description
		}
		if arg.Pattern != "" {
			prop["pattern"] = arg.Pattern
		}
		if len(arg.Choices) > 0 {
			enum := make([]any, 0, len(arg.Choices))
			for _, choice := range arg.Choices {
				value, err := schemaEnumValue(typ, choice)
				if err != nil {
					return fmt.Errorf("command %q: argument %q invalid choice %q: %w", d.Name, arg.Name, choice, err)
				}
				enum = append(enum, value)
			}
			prop["enum"] = enum
		}
		if arg.Min != nil || arg.Max != nil {
			switch typ {
			case ArgInt, ArgFloat:
				if arg.Min != nil {
					prop["minimum"] = *arg.Min
				}
				if arg.Max != nil {
					prop["maximum"] = *arg.Max
				}
			case ArgDuration:
				if arg.Min != nil {
					prop["x-min-seconds"] = *arg.Min
				}
				if arg.Max != nil {
					prop["x-max-seconds"] = *arg.Max
				}
			case ArgText, ArgUser:
				if arg.Min != nil {
					prop["minLength"] = int64(math.Ceil(*arg.Min))
				}
				if arg.Max != nil {
					prop["maxLength"] = int64(math.Floor(*arg.Max))
				}
			}
		}
		if arg.Default != "" {
			value, err := schemaDefaultValue(typ, strings.TrimSpace(arg.Default))
			if err != nil {
				return fmt.Errorf("command %q: argument %q invalid default %q: %w", d.Name, arg.Name, arg.Default, err)
			}
			prop["default"] = value
		}
		if arg.Required {
			required = append(required, arg.Name)
		}
		properties[arg.Name] = prop
		return nil
	}
	for _, arg := range d.Arguments {
		if err := add(arg, false); err != nil {
			return nil, err
		}
	}
	for _, flag := range d.Flags {
		if err := add(flag, true); err != nil {
			return nil, err
		}
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	raw, err := jsonx.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("command %q: encode tool schema: %w", d.Name, err)
	}
	return jsonx.RawMessage(raw), nil
}

func schemaEnumValue(typ ArgType, choice string) (any, error) {
	value, err := coerceValue(typ, choice)
	if err != nil {
		return nil, err
	}
	switch typ {
	case ArgText, ArgUser, ArgDuration:
		return choice, nil
	default:
		return value, nil
	}
}

func schemaDefaultValue(typ ArgType, raw string) (any, error) {
	value, err := coerceValue(typ, raw)
	if err != nil {
		return nil, err
	}
	switch typ {
	case ArgText, ArgUser, ArgDuration:
		return raw, nil
	default:
		return value, nil
	}
}

// BindFlags 校验并转换 Definition.Flags 声明的命名 flag（#435）。
//
// 未声明的 flag（Invocation.Flags 中的未知键）会被拒绝，避免绕过类型/权限
// 约束；缺少必填 flag、类型不符或 Choices/Pattern/Min/Max 校验失败返回错误。
func (d Definition) BindFlags(inv Invocation) (map[string]Value, error) {
	if err := d.validateFlags(); err != nil {
		return nil, err
	}
	declared := make(map[string]Argument, len(d.Flags))
	for _, flag := range d.Flags {
		declared[flag.Name] = flag
	}
	unknown := make([]string, 0)
	for name := range inv.Flags {
		if _, ok := declared[name]; !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("命令 %s 含未声明 flag：--%s", d.Name, strings.Join(unknown, ", --"))
	}
	out := make(map[string]Value, len(d.Flags))
	for _, flag := range d.Flags {
		raw, present := inv.Flags[flag.Name]
		if !present {
			if flag.Required {
				return nil, fmt.Errorf("命令 %s 缺少必填 flag --%s", d.Name, flag.Name)
			}
			if flag.Default != "" {
				raw = strings.TrimSpace(flag.Default)
				present = true
			}
		}
		if !present {
			continue
		}
		value, err := flag.bindValue(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("flag --%s: %w", flag.Name, err)
		}
		out[flag.Name] = value
	}
	return out, nil
}

// BuildToolInvocation 把 AI 工具 JSON 参数严格映射为命令 Invocation（#435）。
//
// 只接受 Definition.Tool 非 nil 的命令；未知字段、错误 JSON 类型、缺失必填
// 参数/flag、超出 Choices/Pattern/Min/Max 或 Bind 校验失败都返回错误；缺省
// 可选位置参数按 Default（无默认值时按类型零值）补齐，flags 使用 Default。
// 解码/校验错误不包含原始参数值，便于安全回传模型与审计。
func (d Definition) BuildToolInvocation(raw jsonx.RawMessage) (Invocation, error) {
	if d.Tool == nil {
		return Invocation{}, fmt.Errorf("command %q is not exposed as an AI tool", d.Name)
	}
	if err := d.Validate(); err != nil {
		return Invocation{}, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte(`{}`)
	}
	if trimmed[0] != '{' {
		return Invocation{}, fmt.Errorf("command tool %s: arguments must be a JSON object", d.Name)
	}
	var values map[string]jsonx.RawMessage
	if err := jsonx.Unmarshal(trimmed, &values); err != nil {
		return Invocation{}, fmt.Errorf("command tool %s: invalid arguments JSON", d.Name)
	}
	if values == nil {
		values = map[string]jsonx.RawMessage{}
	}
	known := make(map[string]struct{}, len(d.Arguments)+len(d.Flags))
	for _, arg := range d.Arguments {
		known[arg.Name] = struct{}{}
	}
	for _, flag := range d.Flags {
		known[flag.Name] = struct{}{}
	}
	var unknown []string
	for name := range values {
		if _, ok := known[name]; !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return Invocation{}, fmt.Errorf("command tool %s: unknown argument %q", d.Name, strings.Join(unknown, ", "))
	}

	lastProvided := -1
	for i, arg := range d.Arguments {
		if _, ok := values[arg.Name]; ok {
			lastProvided = i
		}
	}
	rawArgs := make([]string, 0, len(d.Arguments))
	for i, arg := range d.Arguments {
		if valueRaw, ok := values[arg.Name]; ok {
			rawText, err := decodeToolArgument(arg, valueRaw)
			if err != nil {
				return Invocation{}, fmt.Errorf("command tool %s: %w", d.Name, err)
			}
			rawArgs = append(rawArgs, rawText)
			continue
		}
		if arg.Required {
			return Invocation{}, fmt.Errorf("command tool %s: missing required argument %q", d.Name, arg.Name)
		}
		if i < lastProvided {
			if arg.Default != "" {
				rawArgs = append(rawArgs, strings.TrimSpace(arg.Default))
			} else {
				rawArgs = append(rawArgs, zeroToolRaw(arg.effectiveType()))
			}
		}
	}
	inv := Invocation{Name: d.Name, Args: rawArgs}
	if len(rawArgs) > 0 {
		inv.Sub = rawArgs[0]
	}
	for _, flag := range d.Flags {
		valueRaw, ok := values[flag.Name]
		if ok {
			rawText, err := decodeToolArgument(flag, valueRaw)
			if err != nil {
				return Invocation{}, fmt.Errorf("command tool %s: %w", d.Name, err)
			}
			if inv.Flags == nil {
				inv.Flags = make(map[string]string, len(d.Flags))
			}
			inv.Flags[flag.Name] = rawText
			if flag.effectiveType() == ArgBool && rawText == "true" {
				if inv.BoolFlags == nil {
					inv.BoolFlags = make(map[string]bool)
				}
				inv.BoolFlags[flag.Name] = true
			}
			continue
		}
		if flag.Required {
			return Invocation{}, fmt.Errorf("command tool %s: missing required flag %q", d.Name, flag.Name)
		}
		if flag.Default != "" {
			rawText := strings.TrimSpace(flag.Default)
			if inv.Flags == nil {
				inv.Flags = make(map[string]string, len(d.Flags))
			}
			inv.Flags[flag.Name] = rawText
			if flag.effectiveType() == ArgBool && rawText == "true" {
				if inv.BoolFlags == nil {
					inv.BoolFlags = make(map[string]bool)
				}
				inv.BoolFlags[flag.Name] = true
			}
		}
	}
	if _, err := d.Bind(inv); err != nil {
		return Invocation{}, fmt.Errorf("command tool %s: %w", d.Name, err)
	}
	if _, err := d.BindFlags(inv); err != nil {
		return Invocation{}, fmt.Errorf("command tool %s: %w", d.Name, err)
	}
	return inv, nil
}

func decodeToolArgument(arg Argument, raw jsonx.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "", fmt.Errorf("argument %q must be a JSON %s", arg.Name, schemaTypeName(arg.effectiveType()))
	}
	typ := arg.effectiveType()
	switch typ {
	case ArgText, ArgUser:
		var value string
		if err := jsonx.Unmarshal(trimmed, &value); err != nil {
			return "", fmt.Errorf("argument %q must be a string", arg.Name)
		}
		return value, nil
	case ArgInt:
		var value int64
		if err := jsonx.Unmarshal(trimmed, &value); err != nil {
			return "", fmt.Errorf("argument %q must be an integer", arg.Name)
		}
		return strconv.FormatInt(value, 10), nil
	case ArgFloat:
		var value float64
		if err := jsonx.Unmarshal(trimmed, &value); err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return "", fmt.Errorf("argument %q must be a finite number", arg.Name)
		}
		return strconv.FormatFloat(value, 'g', -1, 64), nil
	case ArgBool:
		var value bool
		if err := jsonx.Unmarshal(trimmed, &value); err != nil {
			return "", fmt.Errorf("argument %q must be a boolean", arg.Name)
		}
		return strconv.FormatBool(value), nil
	case ArgDuration:
		var value string
		if err := jsonx.Unmarshal(trimmed, &value); err != nil {
			return "", fmt.Errorf("argument %q must be a duration string", arg.Name)
		}
		return value, nil
	default:
		return "", fmt.Errorf("argument %q has unsupported type", arg.Name)
	}
}

func schemaTypeName(typ ArgType) string {
	switch typ {
	case ArgInt:
		return "integer"
	case ArgFloat:
		return "number"
	case ArgBool:
		return "boolean"
	case ArgDuration:
		return "duration string"
	default:
		return "string"
	}
}

func zeroToolRaw(typ ArgType) string {
	switch typ {
	case ArgInt, ArgFloat:
		return "0"
	case ArgBool:
		return "false"
	case ArgDuration:
		return "0s"
	default:
		return ""
	}
}
