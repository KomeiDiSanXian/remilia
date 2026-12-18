// Package admin 提供只读运行状态命令。
package admin

import (
	"fmt"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "admin",
			Version:     "2.0.0",
			Description: "运行状态/插件列表（/admin status|plugins）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			if pctx.Engine == nil {
				return nil, fmt.Errorf("admin: engine is required")
			}
			names := pctx.PluginNames
			logs := pctx.Logs
			reloadFn := pctx.ReloadPlugin
			disableFn := pctx.DisablePlugin
			enableFn := pctx.EnablePlugin
			account := "unknown"
			if pctx.Account != nil {
				account = pctx.Account.Key()
			}
			def := command.Definition{
				Name:        "admin",
				Usage:       "/admin <status|plugins|reload|disable|enable> [plugin]",
				Summary:     "查看运行状态与插件管理",
				Category:    "管理",
				Permissions: []string{"admin"},
			}
			handler := func(c *engine.Context) error {
				args := c.Args()
				if len(args) == 0 {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
				}
				switch args[0] {
				case "status":
					plugins := 0
					if names != nil {
						plugins = len(names())
					}
					lines := 0
					if logs != nil {
						lines = logs.Len()
					}
					text := fmt.Sprintf("账号：%s\n插件：%d\n日志缓冲：%d 行", account, plugins, lines)
					return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
				case "plugins":
					if names == nil {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "插件列表不可用。"})
					}
					list := names()
					if len(list) == 0 {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "暂无插件。"})
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "插件：" + strings.Join(list, ", ")})
				case "reload", "disable", "enable":
					if len(args) < 2 {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/admin " + args[0] + " <plugin>"})
					}
					name := args[1]
					// 与 builtin/pluginctrl 的核心插件保护对齐（#359）：
					// admin 是恢复入口，permission 是 engine Authorizer 的所有者，
					// 停用后管理员可能失去恢复/授权能力。
					switch name {
					case "admin":
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "不能对 admin 插件执行该操作。"})
					case "permission":
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "不能对 permission 插件执行该操作。"})
					}
					var fn func(string) error
					switch args[0] {
					case "reload":
						fn = reloadFn
					case "disable":
						fn = disableFn
					default:
						fn = enableFn
					}
					if fn == nil {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "插件管理不可用。"})
					}
					if err := fn(name); err != nil {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "操作失败：" + err.Error()})
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "已" + map[string]string{"reload": "重载", "disable": "停用", "enable": "启用"}[args[0]] + " " + name + "。"})
				default:
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
				}
			}
			for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
				pctx.Engine.OnDefinition(kind, def).
					ID("admin/" + string(kind)).
					OnDenied(func(c *engine.Context) error {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
					}).
					Handle(handler)
			}
			return &Plugin{}, nil
		},
	}
}

// Plugin 是无状态实例。
type Plugin struct{}
