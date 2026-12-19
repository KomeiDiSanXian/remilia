// Package help 提供 /help 命令，列出已注册命令与用法。
package help

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const maxReplyBytes = 3000

// New 返回 help 插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "help",
			Version:     "2.0.0",
			Description: "命令列表与用法",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			if pctx.Engine == nil {
				return nil, errors.New("help: engine is required")
			}
			def := command.Definition{
				Name:     "help",
				Aliases:  []string{"h"},
				Usage:    "/help [command]",
				Summary:  "查看命令列表或某个命令的用法",
				Category: "通用",
				Arguments: []command.Argument{
					{Name: "command", Type: command.ArgText, Usage: "要查看的命令名或别名"},
				},
				Examples: []string{"/help", "/help ban"},
			}
			handler := func(c *engine.Context) error {
				return reply(c, render(pctx.Engine, c.Args()))
			}
			for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
				pctx.Engine.OnDefinition(kind, def).
					ID("help/" + string(kind)).
					Handle(handler)
			}
			return &Plugin{}, nil
		},
	}
}

// Plugin 是无状态插件实例。
type Plugin struct{}

func render(eng *engine.Engine, args []string) string {
	infos := dedupeCommands(eng.Commands())
	filtered := make([]engine.CommandInfo, 0, len(infos))
	for _, info := range infos {
		if info.Hidden {
			continue
		}
		filtered = append(filtered, info)
	}
	if len(args) > 0 {
		if info, ok := find(filtered, args[0]); ok {
			return describe(info)
		}
		return "未找到命令：" + args[0]
	}
	return list(filtered)
}

// dedupeCommands 按 prefix+name 合并同一命令在不同消息类型下的重复注册，
// 保留首次出现顺序并按 category/name/prefix 排序，保证 /help 输出稳定（#578）。
func dedupeCommands(infos []engine.CommandInfo) []engine.CommandInfo {
	out := make([]engine.CommandInfo, 0, len(infos))
	index := make(map[string]int, len(infos))
	for _, info := range infos {
		key := info.Prefix + "\x00" + info.Name
		if i, ok := index[key]; ok {
			out[i] = mergeCommandInfo(out[i], info)
			continue
		}
		index[key] = len(out)
		out = append(out, cloneCommandInfo(info))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Prefix < out[j].Prefix
	})
	return out
}

func cloneCommandInfo(in engine.CommandInfo) engine.CommandInfo {
	out := in
	out.Aliases = append([]string(nil), in.Aliases...)
	out.Permissions = append([]string(nil), in.Permissions...)
	out.Subcommands = append([]command.Subcommand(nil), in.Subcommands...)
	for i := range out.Subcommands {
		out.Subcommands[i].Permissions = append([]string(nil), in.Subcommands[i].Permissions...)
	}
	out.Arguments = cloneCommandArguments(in.Arguments)
	out.Examples = append([]string(nil), in.Examples...)
	return out
}

func cloneCommandArguments(in []command.Argument) []command.Argument {
	if len(in) == 0 {
		return nil
	}
	out := make([]command.Argument, len(in))
	copy(out, in)
	for i := range out {
		out[i].Choices = append([]string(nil), in[i].Choices...)
		if in[i].Min != nil {
			v := *in[i].Min
			out[i].Min = &v
		}
		if in[i].Max != nil {
			v := *in[i].Max
			out[i].Max = &v
		}
	}
	return out
}

// mergeCommandInfo 合并重复注册的命令元数据：空字段由后续定义补齐，
// 别名/权限/示例/子命令/参数按稳定顺序去重并集；仅当所有定义都隐藏时保持隐藏。
func mergeCommandInfo(base, next engine.CommandInfo) engine.CommandInfo {
	if base.Usage == "" {
		base.Usage = next.Usage
	}
	if base.Summary == "" {
		base.Summary = next.Summary
	}
	if base.Description == "" {
		base.Description = next.Description
	}
	if base.Category == "" {
		base.Category = next.Category
	}
	base.Aliases = unionStrings(base.Aliases, next.Aliases)
	base.Permissions = unionStrings(base.Permissions, next.Permissions)
	base.Examples = unionStrings(base.Examples, next.Examples)
	base.Hidden = base.Hidden && next.Hidden
	base.Subcommands = mergeSubcommands(base.Subcommands, next.Subcommands)
	base.Arguments = mergeArguments(base.Arguments, next.Arguments)
	return base
}

func unionStrings(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, list := range [][]string{base, extra} {
		for _, item := range list {
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			out = append(out, item)
		}
	}
	return out
}

func mergeSubcommands(base, extra []command.Subcommand) []command.Subcommand {
	if len(extra) == 0 {
		return base
	}
	index := make(map[string]int, len(base))
	for i, sub := range base {
		index[sub.Name] = i
	}
	for _, sub := range extra {
		if i, ok := index[sub.Name]; ok {
			if base[i].Usage == "" {
				base[i].Usage = sub.Usage
			}
			if base[i].Summary == "" {
				base[i].Summary = sub.Summary
			}
			base[i].Permissions = unionStrings(base[i].Permissions, sub.Permissions)
			continue
		}
		index[sub.Name] = len(base)
		sub.Permissions = append([]string(nil), sub.Permissions...)
		base = append(base, sub)
	}
	return base
}

func mergeArguments(base, extra []command.Argument) []command.Argument {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base))
	for _, arg := range base {
		seen[arg.Name] = struct{}{}
	}
	for _, arg := range extra {
		if _, ok := seen[arg.Name]; ok {
			continue
		}
		seen[arg.Name] = struct{}{}
		base = append(base, arg)
	}
	return base
}

func find(infos []engine.CommandInfo, name string) (engine.CommandInfo, bool) {
	name = strings.TrimPrefix(name, "/")
	for _, info := range infos {
		if info.Name == name {
			return info, true
		}
		if slices.Contains(info.Aliases, name) {
			return info, true
		}
	}
	return engine.CommandInfo{}, false
}

func list(infos []engine.CommandInfo) string {
	byCategory := make(map[string][]engine.CommandInfo)
	var categories []string
	for _, info := range infos {
		category := info.Category
		if category == "" {
			category = "其他"
		}
		if _, ok := byCategory[category]; !ok {
			categories = append(categories, category)
		}
		byCategory[category] = append(byCategory[category], info)
	}
	sort.Strings(categories)
	var b strings.Builder
	b.WriteString("可用命令：\n")
	for _, category := range categories {
		fmt.Fprintf(&b, "\n[%s]\n", category)
		for _, info := range byCategory[category] {
			name := info.Name
			if info.Prefix != "" {
				name = info.Prefix + name
			}
			fmt.Fprintf(&b, "  %s", name)
			if info.Summary != "" {
				fmt.Fprintf(&b, " - %s", info.Summary)
			}
			if len(info.Permissions) > 0 {
				fmt.Fprintf(&b, "（需要 %s）", strings.Join(info.Permissions, "/"))
			}
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}

func describe(info engine.CommandInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "用法：%s\n", usageOf(info))
	if info.Summary != "" {
		fmt.Fprintf(&b, "说明：%s\n", info.Summary)
	}
	if info.Description != "" {
		fmt.Fprintf(&b, "%s\n", info.Description)
	}
	if len(info.Aliases) > 0 {
		fmt.Fprintf(&b, "别名：%s\n", strings.Join(info.Aliases, ", "))
	}
	if len(info.Permissions) > 0 {
		fmt.Fprintf(&b, "权限：%s\n", strings.Join(info.Permissions, "/"))
	}
	if len(info.Arguments) > 0 {
		b.WriteString("参数：\n")
		for _, arg := range info.Arguments {
			b.WriteString("  ")
			if arg.Required {
				fmt.Fprintf(&b, "<%s>", arg.Name)
			} else {
				fmt.Fprintf(&b, "[%s]", arg.Name)
			}
			fmt.Fprintf(&b, " %s", argTypeLabel(arg.Type))
			if arg.Required {
				b.WriteString("，必填")
			} else {
				b.WriteString("，可选")
			}
			if arg.Default != "" {
				fmt.Fprintf(&b, "，默认 %q", arg.Default)
			}
			if len(arg.Choices) > 0 {
				fmt.Fprintf(&b, "，可选值：%s", strings.Join(arg.Choices, "/"))
			}
			if arg.Usage != "" {
				fmt.Fprintf(&b, " - %s", arg.Usage)
			}
			if arg.Example != "" {
				fmt.Fprintf(&b, "（示例：%s）", arg.Example)
			}
			b.WriteByte('\n')
		}
	}
	if len(info.Examples) > 0 {
		b.WriteString("示例：\n")
		for _, example := range info.Examples {
			fmt.Fprintf(&b, "  %s\n", example)
		}
	}
	if len(info.Subcommands) > 0 {
		b.WriteString("子命令：\n")
		for _, sub := range info.Subcommands {
			fmt.Fprintf(&b, "  %s", sub.Name)
			if sub.Usage != "" {
				fmt.Fprintf(&b, " (%s)", sub.Usage)
			}
			if sub.Summary != "" {
				fmt.Fprintf(&b, " - %s", sub.Summary)
			}
			if len(sub.Permissions) > 0 {
				fmt.Fprintf(&b, "（需要 %s）", strings.Join(sub.Permissions, "/"))
			}
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}

// usageOf 返回命令用法；未显式声明时按参数定义拼出 <必填> / [可选] 形式。
func usageOf(info engine.CommandInfo) string {
	if info.Usage != "" {
		return info.Usage
	}
	var usage strings.Builder
	usage.WriteString(info.Prefix + info.Name)
	for _, arg := range info.Arguments {
		if arg.Required {
			usage.WriteString(" <" + arg.Name + ">")
		} else {
			usage.WriteString(" [" + arg.Name + "]")
		}
	}
	return usage.String()
}

func argTypeLabel(t command.ArgType) string {
	switch t {
	case command.ArgInt:
		return "整数"
	case command.ArgFloat:
		return "数字"
	case command.ArgBool:
		return "布尔"
	case command.ArgDuration:
		return "时长"
	case command.ArgUser:
		return "用户"
	default:
		return "文本"
	}
}

func reply(c *engine.Context, text string) error {
	for len(text) > 0 {
		chunk := text
		if len(chunk) > maxReplyBytes {
			cut := strings.LastIndexByte(text[:maxReplyBytes], '\n')
			if cut <= 0 {
				cut = maxReplyBytes
			}
			chunk = text[:cut]
			text = strings.TrimLeft(text[cut:], "\n")
		} else {
			text = ""
		}
		if err := c.Reply(event.Segment{Type: event.SegmentText, Text: chunk}); err != nil {
			return err
		}
	}
	return nil
}
