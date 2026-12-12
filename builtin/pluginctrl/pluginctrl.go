// Package pluginctrl 提供按会话启停插件的管理命令。
package pluginctrl

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "pluginctrl"

// Plugin 保存会话级插件开关。
type Plugin struct {
	mu     sync.RWMutex
	store  state.Store
	off    map[string]map[string]bool
	engine *engine.Engine
	names  func() []string
	reload func(string) error
	audit  func(plugin.AuditRecord)
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "pluginctrl",
			Version:     "2.0.0",
			Description: "按会话启停插件（/plugin）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("pluginctrl: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{
		store: st, engine: pctx.Engine, off: make(map[string]map[string]bool),
		names: pctx.PluginNames, reload: pctx.ReloadPlugin, audit: pctx.Audit,
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	// #281：具名注册。reload 时同名中间件原位替换，不会叠加读取旧 off 表的
	// 闭包，也不会泄漏中间件实例。
	pctx.Engine.UseNamed("pluginctrl", p.middleware)
	p.register()
	return p, nil
}

func (p *Plugin) middleware(next engine.Handler) engine.Handler {
	return func(c *engine.Context) error {
		group := c.MatcherGroup()
		if group == "" || group == "pluginctrl" || group == "admin" || group == "permission" {
			return next(c)
		}
		if p.disabled(group, c.Event().Chat.ID) {
			return nil
		}
		return next(c)
	}
}

func (p *Plugin) disabled(pluginName, chatID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.off[pluginName][chatID]
}

func (p *Plugin) register() {
	def := command.Definition{
		Name:        "plugin",
		Aliases:     []string{"pluginctrl", "service"},
		Usage:       "/plugin <list|off|on|reload> [name]",
		Summary:     "按会话启停插件",
		Category:    "管理",
		Permissions: []string{"admin"},
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 || args[0] == "list" {
			if p.names == nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "插件列表不可用。"})
			}
			names := p.names()
			sort.Strings(names)
			lines := make([]string, 0, len(names))
			for _, name := range names {
				status := "on"
				if p.disabled(name, c.Event().Chat.ID) {
					status = "off"
				}
				lines = append(lines, name+"="+status)
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "插件：" + strings.Join(lines, ", ")})
		}
		if len(args) < 2 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		name := args[1]
		if name == "pluginctrl" || name == "admin" || name == "permission" {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "不能操作核心插件 " + name + "。"})
		}
		switch args[0] {
		case "off", "on":
			disabled := args[0] == "off"
			if err := p.set(c.Context(), name, c.Event().Chat.ID, disabled); err != nil {
				return err
			}
			p.auditChange(c, "plugin."+args[0], map[string]any{
				"plugin": name,
				"chat":   c.Event().Chat.ID,
				"state":  args[0],
			})
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已" + map[bool]string{true: "停用", false: "启用"}[disabled] + " " + name + "。"})
		case "reload":
			if p.reload == nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "插件重载不可用。"})
			}
			if err := p.reload(name); err != nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "重载失败：" + err.Error()})
			}
			p.auditChange(c, "plugin.reload", map[string]any{"plugin": name})
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已重载 " + name + "。"})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("pluginctrl/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
}

// auditChange 记录一次成功的插件控制操作（#168）；未启用 auditlog 时是空操作。
func (p *Plugin) auditChange(c *engine.Context, action string, meta map[string]any) {
	if p.audit == nil {
		return
	}
	ev := c.Event()
	p.audit(plugin.AuditRecord{
		Time:    time.Now().UTC(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  action,
		Content: strings.TrimSpace(event.Content(ev)),
		Account: ev.AccountRef().Key(),
		Meta:    meta,
	})
}

func (p *Plugin) set(ctx context.Context, name, chatID string, disabled bool) error {
	key := "off:" + name + ":" + chatID
	if disabled {
		if err := p.store.Put(ctx, namespace, key, []byte("1")); err != nil {
			return err
		}
	} else {
		if err := p.store.Delete(ctx, namespace, key); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if disabled {
		if p.off[name] == nil {
			p.off[name] = make(map[string]bool)
		}
		p.off[name][chatID] = true
		return nil
	}
	delete(p.off[name], chatID)
	if len(p.off[name]) == 0 {
		delete(p.off, name)
	}
	return nil
}

func (p *Plugin) load(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "off:", 0)
	if err != nil {
		return err
	}
	for _, item := range items {
		trimmed := strings.TrimPrefix(item.Key, "off:")
		idx := strings.LastIndex(trimmed, ":")
		if idx <= 0 {
			continue
		}
		name, chat := trimmed[:idx], trimmed[idx+1:]
		if p.off[name] == nil {
			p.off[name] = make(map[string]bool)
		}
		p.off[name][chat] = true
	}
	return nil
}
