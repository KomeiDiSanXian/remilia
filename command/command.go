// Package command 定义 v2 的命令元数据与参数解析。
//
// 命令匹配由 engine.Matcher 完成；本包只负责解析文本、描述命令和帮助信息。
package command

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// Definition 是一个命令的静态定义。
type Definition struct {
	// Name 是主命令名（不含前缀）。
	Name string `json:"name"`
	// Aliases 是可选别名（不含前缀）。
	Aliases []string `json:"aliases,omitempty"`
	// Prefix 是命令前缀；空值表示使用引擎默认 "/"。显式设置为 "-" 时表示无前缀。
	Prefix string `json:"prefix,omitempty"`
	// Usage 是用法示例，如 "/ban <user> [reason]".
	Usage string `json:"usage,omitempty"`
	// Summary 是一句话说明，用于 /help 列表。
	Summary string `json:"summary,omitempty"`
	// Description 是详细说明。
	Description string `json:"description,omitempty"`
	// Category 是帮助分组。
	Category string `json:"category,omitempty"`
	// Permissions 是执行所需权限（满足任一即可）。
	Permissions []string `json:"permissions,omitempty"`
	// Hidden 为 true 时不出现在 /help 列表。
	Hidden bool `json:"hidden,omitempty"`
	// Subcommands 是子命令说明，仅用于帮助展示与校验。
	Subcommands []Subcommand `json:"subcommands,omitempty"`
	// Arguments 是位置参数定义，供 Bind 做类型转换与校验，也用于帮助展示。
	Arguments []Argument `json:"arguments,omitempty"`
	// Flags 是命名 flag（--name）的类型/校验元数据（#435）；可选，仅用于校验与
	// 命令作为 AI 工具时的 JSON Schema 映射，不影响既有命令解析。
	Flags []Argument `json:"flags,omitempty"`
	// Tool 非 nil 时显式选择将该命令暴露为 AI 工具（#435）；默认 nil 不暴露。
	Tool *ToolSpec `json:"tool,omitempty"`
	// Examples 是使用示例，仅用于帮助展示。
	Examples []string `json:"examples,omitempty"`
}

// Subcommand 描述一个子命令。
type Subcommand struct {
	Name        string   `json:"name"`
	Usage       string   `json:"usage,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Permissions []string `json:"permissions,omitempty"`
}

// Validate 校验命令定义。
func (d Definition) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return errors.New("command: name is required")
	}
	if strings.ContainsAny(d.Name, " \t\r\n") {
		return fmt.Errorf("command %q: name must not contain whitespace", d.Name)
	}
	for _, alias := range d.Aliases {
		if alias == "" {
			continue
		}
		if strings.ContainsAny(alias, " \t\r\n") {
			return fmt.Errorf("command %q: invalid alias %q", d.Name, alias)
		}
	}
	if err := d.validateArguments(); err != nil {
		return err
	}
	if err := d.validateFlags(); err != nil {
		return err
	}
	if err := d.validateToolSpec(); err != nil {
		return err
	}
	if d.Tool != nil {
		if _, err := d.ToolSchema(); err != nil {
			return err
		}
	}
	return nil
}

// validateArguments 校验位置参数定义及其顺序。
func (d Definition) validateArguments() error {
	seen := make(map[string]struct{}, len(d.Arguments))
	optionalSeen := false
	for i, arg := range d.Arguments {
		if err := arg.validate(d.Name, i, seen); err != nil {
			return err
		}
		if arg.Required {
			if optionalSeen {
				return fmt.Errorf("command %q: required argument %q must precede optional arguments", d.Name, arg.Name)
			}
			continue
		}
		optionalSeen = true
	}
	return nil
}

// Names 返回主命令与别名（去重，保持顺序）。
func (d Definition) Names() []string {
	out := make([]string, 0, 1+len(d.Aliases))
	seen := make(map[string]struct{}, 1+len(d.Aliases))
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	add(d.Name)
	for _, alias := range d.Aliases {
		add(alias)
	}
	return out
}

// Invocation 是一次命令解析结果。
type Invocation struct {
	// Content 是去掉前缀后的原始文本。
	Content string `json:"content"`
	// Name 是首个 token（命令名）。
	Name string `json:"name"`
	// Args 是去除 flags 后的位置参数。
	Args []string `json:"args,omitempty"`
	// Flags 是 --key=value / --key 解析结果；--key 的值为 "true"。
	// 同名 flag 重复出现时最后一个生效。
	Flags map[string]string `json:"flags,omitempty"`
	// BoolFlags 记录最终一次出现为不带显式取值的 flag（如 --silent）；
	// 后续 --flag=false 等显式取值会清除该标记，重复出现时以最后一次为准。
	BoolFlags map[string]bool `json:"bool_flags,omitempty"`
	// Sub 是首个位置参数（用于子命令分发）。
	Sub string `json:"sub,omitempty"`
}

// Flag 返回 flag 值。
func (i Invocation) Flag(name string) (string, bool) {
	v, ok := i.Flags[name]
	return v, ok
}

// BoolFlag 返回 flag 最终是否以无显式取值的形式出现；后续显式覆盖为 false。
func (i Invocation) BoolFlag(name string) bool {
	return i.BoolFlags[name]
}

// Parse 解析命令文本。prefix 为空时按无前缀命令处理；否则必须以前缀开头。
func Parse(content, prefix string) (Invocation, bool) {
	content = strings.TrimSpace(content)
	if prefix != "" {
		if !strings.HasPrefix(content, prefix) {
			return Invocation{}, false
		}
		content = content[len(prefix):]
	}
	if content == "" {
		return Invocation{}, false
	}
	// 无空白的命令（绝大多数 /ping 类命令）不需要切词，直接零分配返回。
	if strings.IndexFunc(content, unicode.IsSpace) < 0 {
		return Invocation{Content: content, Name: content}, true
	}
	tokens, err := split(content)
	if err != nil || len(tokens) == 0 || tokens[0] == "" {
		return Invocation{}, false
	}
	inv := Invocation{Content: content, Name: tokens[0], Args: make([]string, 0, len(tokens)-1)}
	endFlags := false
	for _, token := range tokens[1:] {
		if endFlags {
			inv.Args = append(inv.Args, token)
			continue
		}
		if token == "--" {
			endFlags = true
			continue
		}
		if !looksLikeFlag(token) {
			inv.Args = append(inv.Args, token)
			continue
		}
		name, value, hasValue := parseFlag(token)
		if name == "" {
			inv.Args = append(inv.Args, token)
			continue
		}
		if inv.Flags == nil {
			inv.Flags = make(map[string]string, 2)
		}
		inv.Flags[name] = value
		if hasValue {
			// 显式取值覆盖先前的裸 flag，必须同步清除旧 BoolFlags 标记（#539）。
			delete(inv.BoolFlags, name)
			continue
		}
		inv.Flags[name] = "true"
		if inv.BoolFlags == nil {
			inv.BoolFlags = make(map[string]bool, 2)
		}
		inv.BoolFlags[name] = true
	}
	if len(inv.Args) > 0 {
		inv.Sub = inv.Args[0]
	}
	return inv, true
}

func looksLikeFlag(token string) bool {
	if len(token) < 2 || token[0] != '-' {
		return false
	}
	// 负数不是 flag。
	if c := token[1]; c >= '0' && c <= '9' {
		return false
	}
	return true
}

func parseFlag(token string) (name, value string, hasValue bool) {
	name = strings.TrimLeft(token, "-")
	if name == "" {
		return "", "", false
	}
	if idx := strings.IndexByte(name, '='); idx >= 0 {
		return name[:idx], name[idx+1:], true
	}
	return name, "true", false
}

// split 按空白切分，支持单/双引号与反斜杠转义。
func split(input string) ([]string, error) {
	// 绝大多数命令不含引号/转义：strings.Fields 直接返回原串切片，
	// 不为每个 token 复制字符串。
	if !strings.ContainsAny(input, "\"'\\") {
		return strings.Fields(input), nil
	}
	var (
		out     []string
		b       strings.Builder
		quote   rune
		escaped bool
		inToken bool
	)
	flush := func() {
		if inToken {
			out = append(out, b.String())
			b.Reset()
			inToken = false
		}
	}
	for _, r := range input {
		if escaped {
			b.WriteRune(r)
			inToken = true
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
				continue
			}
			b.WriteRune(r)
			inToken = true
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			inToken = true
		case ' ', '\t', '\r', '\n':
			flush()
		default:
			b.WriteRune(r)
			inToken = true
		}
	}
	if escaped {
		b.WriteRune('\\')
	}
	if quote != 0 {
		return nil, fmt.Errorf("command: unterminated quote %q", string(quote))
	}
	flush()
	return out, nil
}
