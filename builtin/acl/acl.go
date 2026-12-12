// Package acl 提供账号级用户/会话黑名单与白名单。
package acl

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "acl"

// Plugin 保存拒绝/允许集合。
type Plugin struct {
	mu         sync.RWMutex
	store      state.Store
	engine     *engine.Engine
	denyUsers  map[string]bool
	denyChats  map[string]bool
	allowChats map[string]bool
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "acl",
			Version:     "2.0.0",
			Description: "账号级黑白名单（用户/会话）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("acl: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{
		store: st, engine: pctx.Engine,
		denyUsers:  make(map[string]bool),
		denyChats:  make(map[string]bool),
		allowChats: make(map[string]bool),
	}
	for _, id := range stringList(pctx.Config["deny_users"]) {
		p.denyUsers[id] = true
	}
	for _, id := range stringList(pctx.Config["deny_chats"]) {
		p.denyChats[id] = true
	}
	for _, id := range stringList(pctx.Config["allow_chats"]) {
		p.allowChats[id] = true
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindGuildMessage, event.KindInteraction} {
		pctx.Engine.On(kind, p.denied).
			ID("acl/" + string(kind)).
			Priority(-2000).
			Block().
			Handle(func(*engine.Context) error { return nil })
	}
	p.registerCommand()
	return p, nil
}

func (p *Plugin) denied(c *engine.Context) bool {
	if c.Event().Sender.IsSelf {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.denyUsers[c.Event().Sender.ID] {
		return true
	}
	chatID := c.Event().Chat.ID
	if p.denyChats[chatID] {
		return true
	}
	if len(p.allowChats) > 0 && !p.allowChats[chatID] {
		return true
	}
	return false
}

func (p *Plugin) registerCommand() {
	def := command.Definition{
		Name:        "acl",
		Usage:       "/acl <deny-user|allow-user|deny-chat|allow-chat|list> [id]",
		Summary:     "管理用户/会话黑白名单",
		Category:    "管理",
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "deny-user", Usage: "/acl deny-user <id>"},
			{Name: "allow-user", Usage: "/acl allow-user <id>"},
			{Name: "deny-chat", Usage: "/acl deny-chat <id>"},
			{Name: "allow-chat", Usage: "/acl allow-chat <id>"},
			{Name: "list", Summary: "查看名单"},
		},
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		switch args[0] {
		case "list":
			return c.Reply(event.Segment{Type: event.SegmentText, Text: p.describe()})
		case "deny-user", "allow-user", "deny-chat", "allow-chat":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/acl " + args[0] + " <id>"})
			}
			id := strings.TrimSpace(args[1])
			if err := p.apply(c.Context(), args[0], id); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已更新 ACL。"})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("acl/manage/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
}

func (p *Plugin) apply(ctx context.Context, op, id string) error {
	if id == "" {
		return fmt.Errorf("acl: id is required")
	}
	var namespaceKey string
	switch op {
	case "deny-user", "allow-user":
		namespaceKey = "user:" + id
		p.mu.Lock()
		if op == "deny-user" {
			p.denyUsers[id] = true
		} else {
			delete(p.denyUsers, id)
		}
		p.mu.Unlock()
	case "deny-chat", "allow-chat":
		p.mu.Lock()
		if op == "deny-chat" {
			namespaceKey = "chat:" + id
			p.denyChats[id] = true
			delete(p.allowChats, id)
		} else {
			namespaceKey = "allow:" + id
			delete(p.denyChats, id)
			p.allowChats[id] = true
		}
		p.mu.Unlock()
	default:
		return fmt.Errorf("acl: unknown op %q", op)
	}
	if op == "deny-user" || op == "deny-chat" {
		if err := p.store.Put(ctx, namespace, namespaceKey, []byte("1")); err != nil {
			return err
		}
		if op == "deny-chat" {
			return p.store.Delete(ctx, namespace, "allow:"+id)
		}
		return nil
	}
	if op == "allow-chat" {
		if err := p.store.Put(ctx, namespace, namespaceKey, []byte("1")); err != nil {
			return err
		}
		return p.store.Delete(ctx, namespace, "chat:"+id)
	}
	return p.store.Delete(ctx, namespace, namespaceKey)
}

func (p *Plugin) describe() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var b strings.Builder
	b.WriteString("拒绝用户：" + joinKeys(p.denyUsers) + "\n")
	b.WriteString("拒绝会话：" + joinKeys(p.denyChats) + "\n")
	b.WriteString("仅允许会话：" + joinKeys(p.allowChats))
	return b.String()
}

func (p *Plugin) load(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "", 0)
	if err != nil {
		return err
	}
	for _, item := range items {
		switch {
		case strings.HasPrefix(item.Key, "user:"):
			p.denyUsers[strings.TrimPrefix(item.Key, "user:")] = true
		case strings.HasPrefix(item.Key, "chat:"):
			p.denyChats[strings.TrimPrefix(item.Key, "chat:")] = true
		case strings.HasPrefix(item.Key, "allow:"):
			p.allowChats[strings.TrimPrefix(item.Key, "allow:")] = true
		}
	}
	return nil
}

func joinKeys(set map[string]bool) string {
	if len(set) == 0 {
		return "-"
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

func stringList(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
