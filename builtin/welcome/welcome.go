// Package welcome 在成员加入时发送欢迎消息。
package welcome

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace   = "welcome"
	defaultText = "欢迎 {user} 加入 {chat}！"
	enabledKey  = "enabled"
)

// Plugin 保存欢迎配置。
type Plugin struct {
	mu       sync.RWMutex
	store    state.Store
	engine   *engine.Engine
	template string
	enabled  bool
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "welcome",
			Version:     "2.0.0",
			Description: "成员加入欢迎消息（{user}/{chat} 占位符）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("welcome: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{store: st, engine: pctx.Engine, template: defaultText, enabled: true}
	if raw, ok := pctx.Config["message"].(string); ok && strings.TrimSpace(raw) != "" {
		p.template = raw
	}
	if raw, ok := pctx.Config["enabled"].(bool); ok {
		p.enabled = raw
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	pctx.Engine.On(event.KindMemberJoin).
		ID("welcome/join").
		Handle(func(c *engine.Context) error {
			p.mu.RLock()
			enabled, template := p.enabled, p.template
			p.mu.RUnlock()
			if !enabled {
				return nil
			}
			return c.Reply(render(template, c.Event())...)
		})
	p.registerCommand()
	return p, nil
}

func (p *Plugin) registerCommand() {
	def := command.Definition{
		Name:     "welcome",
		Usage:    "/welcome <on|off|status|set> [text]",
		Summary:  "管理欢迎消息",
		Category: "管理",
		// #259：欢迎开关与模板仍是账号级 state（enabled/template 不含 chatID），
		// chat-admin 写入会影响所有会话；在 #172/#174 提供 per-chat state 之前
		// 必须保持账号级 admin，群角色只能走 chat-admin 的会话内命令。
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "on", Summary: "开启欢迎"},
			{Name: "off", Summary: "关闭欢迎"},
			{Name: "status", Summary: "查看状态"},
			{Name: "set", Usage: "/welcome set <text>", Summary: "设置模板"},
		},
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		switch args[0] {
		case "on":
			if err := p.SetEnabled(c.Context(), true); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已开启欢迎消息。"})
		case "off":
			if err := p.SetEnabled(c.Context(), false); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已关闭欢迎消息。"})
		case "set":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/welcome set <text>"})
			}
			text := strings.Join(args[1:], " ")
			if err := p.SetTemplate(c.Context(), text); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已更新欢迎模板。"})
		case "status":
			p.mu.RLock()
			enabled, template := p.enabled, p.template
			p.mu.RUnlock()
			return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("欢迎消息：%v\n模板：%s", enabled, template)})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("welcome/manage/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
}

// SetEnabled 持久化开关。
func (p *Plugin) SetEnabled(ctx context.Context, enabled bool) error {
	if err := p.store.Put(ctx, namespace, enabledKey, []byte(strconv.FormatBool(enabled))); err != nil {
		return err
	}
	p.mu.Lock()
	p.enabled = enabled
	p.mu.Unlock()
	return nil
}

// SetTemplate 持久化欢迎模板。
func (p *Plugin) SetTemplate(ctx context.Context, template string) error {
	if strings.TrimSpace(template) == "" {
		return fmt.Errorf("welcome: template is empty")
	}
	if err := p.store.Put(ctx, namespace, "template", []byte(template)); err != nil {
		return err
	}
	p.mu.Lock()
	p.template = template
	p.mu.Unlock()
	return nil
}

func (p *Plugin) load(ctx context.Context) error {
	if raw, err := p.store.Get(ctx, namespace, enabledKey); err == nil {
		if enabled, err := strconv.ParseBool(string(raw)); err == nil {
			p.enabled = enabled
		}
	}
	if raw, err := p.store.Get(ctx, namespace, "template"); err == nil && strings.TrimSpace(string(raw)) != "" {
		p.template = string(raw)
	}
	return nil
}

func render(template string, ev event.Event) []event.Segment {
	user := ev.Sender.ID
	if user == "" {
		user = "新成员"
	}
	chat := ev.Chat.Name
	if chat == "" {
		chat = ev.Chat.ID
	}
	var out []event.Segment
	for {
		idx := strings.Index(template, "{user}")
		if idx < 0 {
			if template != "" {
				out = append(out, event.Segment{Type: event.SegmentText, Text: replaceChat(template, chat)})
			}
			break
		}
		if idx > 0 {
			out = append(out, event.Segment{Type: event.SegmentText, Text: replaceChat(template[:idx], chat)})
		}
		out = append(out, event.Segment{Type: event.SegmentMention, UserID: user})
		template = template[idx+len("{user}"):]
	}
	if len(out) == 0 {
		out = append(out, event.Segment{Type: event.SegmentText, Text: replaceChat(defaultText, chat)})
	}
	return out
}

func replaceChat(text, chat string) string {
	return strings.ReplaceAll(text, "{chat}", chat)
}
