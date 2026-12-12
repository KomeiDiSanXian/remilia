// Package acl 提供账号级用户/会话黑名单与白名单。
package acl

import (
	"context"
	"errors"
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

const (
	namespace = "acl"
	// cmdName 是 ACL 管理命令名；该命令在拦截会话中仍会放行到权限校验（#223）。
	cmdName = "acl"
	// cmdPrefix 与命令定义的默认前缀保持一致，用于识别 /acl 调用。
	cmdPrefix = "/"
)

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
	ev := c.Event()
	if ev.Sender.IsSelf {
		return false
	}
	// #223：/acl 管理命令始终放行到权限校验（命令 matcher 仍要求 admin 权限），
	// 否则启用 allowlist 后管理员无法在被拦截的会话里自救。
	if isACLCommand(ev) {
		return false
	}
	return p.blocked(ev)
}

// isACLCommand 判断事件是否为 /acl 管理命令调用。
// 只豁免命令本身；真正的权限判断仍由命令 matcher 的 admin 权限完成。
func isACLCommand(ev event.Event) bool {
	inv, ok := command.Parse(event.Content(ev), cmdPrefix)
	if !ok {
		return false
	}
	return inv.Name == cmdName
}

// blocked 报告事件是否被用户/会话黑名单或 allowlist 拦截（不含 /acl 豁免）。
func (p *Plugin) blocked(ev event.Event) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.denyUsers[ev.Sender.ID] {
		return true
	}
	if p.denyChats[ev.Chat.ID] {
		return true
	}
	return len(p.allowChats) > 0 && !p.allowChats[ev.Chat.ID]
}

func (p *Plugin) registerCommand() {
	def := command.Definition{
		Name:    cmdName,
		Prefix:  cmdPrefix,
		Usage:   "/acl <deny-user|allow-user|remove-user|deny-chat|allow-chat|remove-chat|clear-allow|list> [id]",
		Summary: "管理用户/会话黑白名单",
		Description: "注意：添加第一个 allow-chat 后进入白名单模式，未列出的会话全部被拦截；" +
			"用 remove-chat 移除条目、clear-allow 关闭白名单模式（config 中的 allow_chats 会在重启后重新生效）。" +
			"/acl 命令本身始终放行到 admin 权限校验，仍可在被拦截的会话中执行。",
		Category:    "管理",
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "deny-user", Usage: "/acl deny-user <id>", Summary: "拒绝用户"},
			{Name: "allow-user", Usage: "/acl allow-user <id>", Summary: "取消拒绝用户"},
			{Name: "remove-user", Usage: "/acl remove-user <id>", Summary: "移除用户名单条目"},
			{Name: "deny-chat", Usage: "/acl deny-chat <id>", Summary: "拒绝会话"},
			{Name: "allow-chat", Usage: "/acl allow-chat <id>", Summary: "加入白名单（首个条目会启用白名单模式）"},
			{Name: "remove-chat", Usage: "/acl remove-chat <id>", Summary: "移除会话的白名单/黑名单条目"},
			{Name: "clear-allow", Usage: "/acl clear-allow", Summary: "清空白名单并关闭白名单模式"},
			{Name: "list", Usage: "/acl list", Summary: "查看名单"},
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
		case "clear-allow":
			// #223：清空白名单并关闭 allowlist 模式，恢复"只按黑白名单拦截"。
			if err := p.clearAllow(c.Context()); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已清空白名单，白名单模式已关闭。"})
		case "deny-user", "allow-user", "remove-user", "deny-chat", "allow-chat", "remove-chat":
			if len(args) < 2 {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/acl " + args[0] + " <id>"})
			}
			id := strings.TrimSpace(args[1])
			if err := p.apply(c.Context(), args[0], id); err != nil {
				return err
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已更新 ACL。"})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0] + "；用法：" + def.Usage})
		}
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, def).
			ID("acl/manage/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				// #223：被拦截的用户/会话里对非管理员保持静默，避免放行 /acl 后产生噪音回复。
				if p.blocked(c.Event()) {
					return nil
				}
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
}

func (p *Plugin) apply(ctx context.Context, op, id string) error {
	if id == "" {
		return fmt.Errorf("acl: id is required")
	}
	switch op {
	case "deny-user":
		p.mu.Lock()
		p.denyUsers[id] = true
		p.mu.Unlock()
		return p.store.Put(ctx, namespace, "user:"+id, []byte("1"))
	case "allow-user", "remove-user":
		// #223：remove-user 提供显式撤销；allow-user 保留为等价别名。
		p.mu.Lock()
		delete(p.denyUsers, id)
		p.mu.Unlock()
		return p.store.Delete(ctx, namespace, "user:"+id)
	case "deny-chat":
		p.mu.Lock()
		p.denyChats[id] = true
		delete(p.allowChats, id)
		p.mu.Unlock()
		if err := p.store.Put(ctx, namespace, "chat:"+id, []byte("1")); err != nil {
			return err
		}
		return p.store.Delete(ctx, namespace, "allow:"+id)
	case "allow-chat":
		p.mu.Lock()
		delete(p.denyChats, id)
		p.allowChats[id] = true
		p.mu.Unlock()
		if err := p.store.Put(ctx, namespace, "allow:"+id, []byte("1")); err != nil {
			return err
		}
		return p.store.Delete(ctx, namespace, "chat:"+id)
	case "remove-chat":
		// #223：同时撤销会话的白名单与黑名单，避免"想解禁却只能继续加白名单"。
		p.mu.Lock()
		delete(p.denyChats, id)
		delete(p.allowChats, id)
		p.mu.Unlock()
		return errors.Join(
			p.store.Delete(ctx, namespace, "chat:"+id),
			p.store.Delete(ctx, namespace, "allow:"+id),
		)
	default:
		return fmt.Errorf("acl: unknown op %q", op)
	}
}

// clearAllow 清空 allowChats 并关闭白名单模式（#223）。
// 先删除持久化条目，全部成功后再清内存，避免持久化失败时重启后白名单"复活"。
func (p *Plugin) clearAllow(ctx context.Context) error {
	p.mu.RLock()
	ids := make([]string, 0, len(p.allowChats))
	for id := range p.allowChats {
		ids = append(ids, id)
	}
	p.mu.RUnlock()

	var errs []error
	for _, id := range ids {
		if err := p.store.Delete(ctx, namespace, "allow:"+id); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	p.mu.Lock()
	p.allowChats = make(map[string]bool)
	p.mu.Unlock()
	return nil
}

func (p *Plugin) describe() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var b strings.Builder
	b.WriteString("拒绝用户：" + joinKeys(p.denyUsers) + "\n")
	b.WriteString("拒绝会话：" + joinKeys(p.denyChats) + "\n")
	mode := "关闭（未设置白名单）"
	if len(p.allowChats) > 0 {
		mode = "开启（仅下列会话可用）"
	}
	b.WriteString("白名单模式：" + mode + "\n")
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
