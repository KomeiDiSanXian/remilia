// Package lang 提供 /lang 查看与设置用户语言，以及管理员的热重载命令。
//
// /lang list|set|reset 对所有用户开放；/lang reload 需要 admin 权限，
// 它调用 i18n.Bundle.Reload 重新读取 Bundle.Dir 下的 locale 文件，
// 失败时保留旧文案并向调用者返回错误文本。
package lang

import (
	"fmt"
	"slices"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Plugin 管理用户 locale 与运行期 locale 热重载。
type Plugin struct {
	bundle *i18n.Bundle
	store  state.Store
	engine *engine.Engine
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "i18n",
			Version:         "2.1.0",
			Description:     "用户语言偏好与 locale 热重载（/lang）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"i18n"},
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("i18n: engine is required")
	}
	if pctx.I18n == nil {
		return nil, fmt.Errorf("i18n: bundle is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{bundle: pctx.I18n, store: st, engine: pctx.Engine}
	def := command.Definition{
		Name:     "lang",
		Aliases:  []string{"language"},
		Usage:    "/lang [list|set <locale>|reset|reload]",
		Summary:  "查看或设置语言（reload 需要 admin）",
		Category: "通用",
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 || args[0] == "list" {
			current := i18n.UserLocale(c.Context(), p.store, c.Event().Sender.ID, p.bundle.Fallback())
			locales := p.bundle.Locales()
			return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("当前语言：%s\n可用语言：%s", current, strings.Join(locales, ", "))})
		}
		switch args[0] {
		case "set":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/lang set <locale>"})
			}
			locale := args[1]
			if !p.hasLocale(locale) {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知语言：" + locale})
			}
			if err := i18n.SetUserLocale(c.Context(), p.store, c.Event().Sender.ID, locale); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "语言已设置为 " + locale})
		case "reset":
			if err := i18n.SetUserLocale(c.Context(), p.store, c.Event().Sender.ID, p.bundle.Fallback()); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "语言已恢复为 " + p.bundle.Fallback()})
		case "reload":
			// 已授权的 reload 由下面的隐藏 matcher 处理并 Block；
			// 走到这里说明权限不足，OnDenied 已经回复过，避免重复提示。
			return nil
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	reloadDef := def
	reloadDef.Usage = "/lang reload"
	reloadDef.Hidden = true
	reloadRule := func(c *engine.Context) bool {
		args := c.Args()
		return len(args) > 0 && args[0] == "reload"
	}
	reloadHandler := func(c *engine.Context) error {
		dir := p.bundle.Dir()
		if dir == "" {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未配置 i18n 目录，无法热重载。"})
		}
		if err := p.bundle.Reload(dir); err != nil {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "语言包重载失败：" + err.Error()})
		}
		return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("语言包已重载：%s\n可用语言：%s", dir, strings.Join(p.bundle.Locales(), ", "))})
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).ID("i18n/" + string(kind)).Handle(handler)
		// 同一个命令的隐藏定义只用于复用命令解析并附加 admin 权限；
		// 优先级 -1 保证它在公开的 /lang matcher 之前执行。
		p.engine.OnDefinition(kind, reloadDef, reloadRule).
			ID("i18n/reload/" + string(kind)).
			Priority(-1).
			Permissions("admin").
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Block().
			Handle(reloadHandler)
	}
	return p, nil
}

func (p *Plugin) hasLocale(locale string) bool {
	return slices.Contains(p.bundle.Locales(), locale)
}
