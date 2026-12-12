// Package i18n 提供 /lang 查看与设置用户语言。
package lang

import (
	"fmt"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Plugin 管理用户 locale。
type Plugin struct {
	bundle *i18n.Bundle
	store  state.Store
	engine *engine.Engine
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "i18n",
			Version:     "2.0.0",
			Description: "用户语言偏好（/lang）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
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
		Usage:    "/lang [list|set <locale>|reset]",
		Summary:  "查看或设置语言",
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
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).ID("i18n/" + string(kind)).Handle(handler)
	}
	return p, nil
}

func (p *Plugin) hasLocale(locale string) bool {
	for _, candidate := range p.bundle.Locales() {
		if candidate == locale {
			return true
		}
	}
	return false
}
