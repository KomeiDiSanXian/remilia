// Package acl 提供账号级访问控制：用户名单（关闭/黑名单/白名单）与会话黑白名单。
//
// 用户名单沿用 v1 ACL 的语义：同一份用户名单在不同模式下含义不同。
//   - disabled：用户名单不生效；
//   - blacklist：名单内用户被拒绝；
//   - whitelist：名单内用户被允许，未列出用户被拒绝。
//
// 会话黑名单与“仅允许会话”独立于用户模式，始终生效，以保持 v2 既有
// deny_chats/allow_chats 配置的行为。
package acl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	namespace = "acl"
	// modeKey 是用户名单模式的持久化 key。
	modeKey = "mode"
	// cmdName 是 ACL 管理命令名；该命令在拦截会话中仍会放行到权限校验（#223）。
	cmdName = "acl"
	// cmdPrefix 与命令定义的默认前缀保持一致，用于识别 /acl 调用。
	cmdPrefix = "/"
)

// Mode 是用户名单的匹配模式，取值与 v1 ACL 一致。
type Mode int

const (
	// ModeDisabled 关闭用户名单（会话名单仍然生效）。
	ModeDisabled Mode = iota
	// ModeBlacklist 黑名单：名单内用户被拒绝。
	ModeBlacklist
	// ModeWhitelist 白名单：名单内用户被允许，未列出用户被拒绝。
	ModeWhitelist
)

// String 返回模式名；该值同时是 acl/mode 的持久化内容。
func (m Mode) String() string {
	switch m {
	case ModeBlacklist:
		return "blacklist"
	case ModeWhitelist:
		return "whitelist"
	case ModeDisabled:
		return "disabled"
	default:
		return "unknown"
	}
}

// parseMode 解析模式名，兼容 v1 的别名与数值写法。
func parseMode(raw string) (Mode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "disabled", "disable", "off", "none", "0":
		return ModeDisabled, true
	case "blacklist", "black", "1":
		return ModeBlacklist, true
	case "whitelist", "white", "2":
		return ModeWhitelist, true
	default:
		return ModeDisabled, false
	}
}

// modeHint 返回模式的中文说明。
func modeHint(m Mode) string {
	switch m {
	case ModeBlacklist:
		return "名单内用户被拦截"
	case ModeWhitelist:
		return "仅名单内用户被放行，其他用户被拦截"
	default:
		return "用户名单不生效（会话名单仍然生效）"
	}
}

// userEntry 是用户名单条目；旧版本只写入 "1"，加载时按空条目处理。
type userEntry struct {
	Remark  string    `json:"remark,omitempty"`
	AddedAt time.Time `json:"added_at,omitzero"`
}

// Plugin 保存用户模式、用户名单与会话黑白名单。
type Plugin struct {
	mu         sync.RWMutex
	store      state.Store
	engine     *engine.Engine
	logger     *slog.Logger
	mode       Mode
	users      map[string]userEntry
	denyChats  map[string]bool
	allowChats map[string]bool
	// audit 写入结构化审计记录；未启用 auditlog 时为 nil（空操作）。
	audit func(plugin.AuditRecord)
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "acl",
			Version:         "2.1.0",
			Description:     "账号级黑白名单（用户模式/会话）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"acl"},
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
	logger := pctx.Logger
	if logger == nil {
		logger = slog.Default()
	}
	p := &Plugin{
		store: st, engine: pctx.Engine, logger: logger,
		// 默认黑名单：与 v2 既有语义一致，deny_users 与 /acl deny-user 立即生效。
		mode:       ModeBlacklist,
		users:      make(map[string]userEntry),
		denyChats:  make(map[string]bool),
		allowChats: make(map[string]bool),
		audit:      pctx.Audit,
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	p.seedConfig(pctx.Config)
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage, event.KindGuildMessage, event.KindInteraction} {
		pctx.Engine.On(kind, p.denied).
			ID("acl/" + string(kind)).
			Priority(-2000).
			Block().
			Handle(func(*engine.Context) error { return nil })
	}
	if err := p.registerCommand(pctx); err != nil {
		return nil, err
	}
	return p, nil
}

// seedConfig 把配置中的名单写入内存。
//
// deny_users 是“拒绝”语义；白名单模式下同一份名单表示“允许”，因此
// 不能把 deny_users 直接并入，否则被拒绝的用户会被反转成允许。配置
// 条目只在启动时加载，不写 state（与既有行为一致，重启后重新生效）。
func (p *Plugin) seedConfig(cfg map[string]any) {
	denyUsers := stringList(cfg["deny_users"])
	p.mu.Lock()
	for _, id := range stringList(cfg["deny_chats"]) {
		p.denyChats[id] = true
	}
	for _, id := range stringList(cfg["allow_chats"]) {
		p.allowChats[id] = true
	}
	if p.mode == ModeWhitelist {
		p.mu.Unlock()
		if len(denyUsers) > 0 {
			p.logger.Warn("acl: 白名单模式下忽略 deny_users，避免拒绝名单被反转成允许名单",
				"count", len(denyUsers))
		}
		return
	}
	for _, id := range denyUsers {
		p.users[id] = userEntry{}
	}
	p.mu.Unlock()
}

func (p *Plugin) denied(c *engine.Context) bool {
	ev := c.Event()
	if ev.Sender.IsSelf {
		return false
	}
	// #223：/acl 管理命令始终放行到权限校验（命令 matcher 仍要求 admin 权限），
	// 否则启用白名单后管理员无法在被拦截的会话里自救。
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

// blocked 报告事件是否被用户模式、会话黑名单或会话白名单拦截（不含 /acl 豁免）。
func (p *Plugin) blocked(ev event.Event) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	// 与 v1 Rule 一致：没有发送者 ID 的事件不参与用户模式判断。
	if ev.Sender.ID != "" {
		switch p.mode {
		case ModeWhitelist:
			if _, ok := p.users[ev.Sender.ID]; !ok {
				return true
			}
		case ModeBlacklist:
			if _, ok := p.users[ev.Sender.ID]; ok {
				return true
			}
		}
	}
	if p.denyChats[ev.Chat.ID] {
		return true
	}
	// 仅允许会话：非空时未列出的会话全部拦截（#223 的既有行为）。
	return len(p.allowChats) > 0 && !p.allowChats[ev.Chat.ID]
}

func (p *Plugin) registerCommand(pctx *plugin.Context) error {
	def := command.Definition{
		Name:    cmdName,
		Prefix:  cmdPrefix,
		Usage:   "/acl <deny-user|allow-user|remove-user|deny-chat|allow-chat|remove-chat|clear-allow|mode|clear|stats|remark|list> [args]",
		Summary: "管理用户模式与会话黑白名单",
		Description: "用户名单支持 disabled/blacklist/whitelist 三种模式：黑名单拦截名单内用户，" +
			"白名单只放行名单内用户；会话黑名单与仅允许会话始终生效。" +
			"/acl 命令本身始终放行到 admin 权限校验，仍可在被拦截的会话中执行。",
		Category:    "管理",
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "deny-user", Usage: "/acl deny-user <id>", Summary: "拒绝用户（白名单模式下为移出名单）"},
			{Name: "allow-user", Usage: "/acl allow-user <id>", Summary: "允许用户（白名单模式下为加入名单）"},
			{Name: "remove-user", Usage: "/acl remove-user <id>", Summary: "移除用户名单条目"},
			{Name: "deny-chat", Usage: "/acl deny-chat <id>", Summary: "拒绝会话"},
			{Name: "allow-chat", Usage: "/acl allow-chat <id>", Summary: "加入仅允许会话（首个条目启用会话白名单）"},
			{Name: "remove-chat", Usage: "/acl remove-chat <id>", Summary: "移除会话的黑白名单条目"},
			{Name: "clear-allow", Usage: "/acl clear-allow", Summary: "清空仅允许会话并关闭会话白名单"},
			{Name: "mode", Usage: "/acl mode [disabled|blacklist|whitelist]", Summary: "查看或切换用户名单模式"},
			{Name: "clear", Usage: "/acl clear [users|chats|all]", Summary: "清空用户名单或会话名单（默认 users）"},
			{Name: "stats", Usage: "/acl stats", Summary: "查看 ACL 统计"},
			{Name: "remark", Usage: "/acl remark <user> <text>", Summary: "设置用户备注"},
			{Name: "list", Usage: "/acl list", Summary: "查看名单"},
		},
	}
	handler := func(c *engine.Context) error {
		args := c.Args()
		if len(args) == 0 {
			return c.Reply(textSegment("用法：" + def.Usage))
		}
		switch args[0] {
		case "list":
			return c.Reply(textSegment(p.describe()))
		case "stats":
			return c.Reply(textSegment(p.stats()))
		case "mode":
			return p.handleMode(c, args[1:])
		case "clear":
			return p.handleClear(c, args[1:])
		case "remark":
			if len(args) < 3 {
				return c.Reply(textSegment("用法：/acl remark <user> <text>"))
			}
			id := strings.TrimSpace(args[1])
			remark := strings.Join(args[2:], " ")
			ok, err := p.setRemark(c.Context(), id, remark)
			if err != nil {
				return err
			}
			if !ok {
				return c.Reply(textSegment("用户 " + id + " 不在名单中；请先用 deny-user 或 allow-user 添加。"))
			}
			p.auditChange(c, "acl.remark", map[string]any{"id": id, "remark": remark})
			return c.Reply(textSegment("已更新用户 " + id + " 的备注。"))
		case "clear-allow":
			// #223：清空仅允许会话并关闭会话白名单，恢复“只按名单拦截”。
			if err := p.clearAllow(c.Context()); err != nil {
				return err
			}
			p.auditChange(c, "acl.clear-allow", map[string]any{"op": "clear-allow"})
			return c.Reply(textSegment("已清空仅允许会话，会话白名单已关闭。"))
		case "deny-user", "allow-user", "remove-user", "deny-chat", "allow-chat", "remove-chat":
			if len(args) < 2 {
				return c.Reply(textSegment("用法：/acl " + args[0] + " <id>"))
			}
			id := strings.TrimSpace(args[1])
			msg, err := p.apply(c.Context(), args[0], id)
			if err != nil {
				return err
			}
			p.auditChange(c, "acl."+args[0], map[string]any{"op": args[0], "id": id})
			return c.Reply(textSegment(msg))
		default:
			return c.Reply(textSegment("未知子命令：" + args[0] + "；用法：" + def.Usage))
		}
	}
	return plugin.RegisterCommandWith(pctx, def, handler, plugin.CommandOptions{
		OnDenied: func(c *engine.Context) error {
			// #223：被拦截的用户/会话里对非管理员保持静默，避免放行 /acl 后产生噪音回复。
			if p.blocked(c.Event()) {
				return nil
			}
			return c.Reply(textSegment("权限不足：需要 admin 权限。"))
		},
	}, event.KindGroupMessage, event.KindPrivateMessage)
}

// handleMode 处理 /acl mode：无参数查看当前模式，有参数则切换并持久化。
func (p *Plugin) handleMode(c *engine.Context, args []string) error {
	if len(args) == 0 {
		p.mu.RLock()
		mode := p.mode
		p.mu.RUnlock()
		return c.Reply(textSegment("当前模式：" + mode.String() + "（" + modeHint(mode) + "）\n可用：disabled, blacklist, whitelist"))
	}
	mode, ok := parseMode(args[0])
	if !ok {
		return c.Reply(textSegment("无效模式：" + args[0] + "；可用：disabled, blacklist, whitelist"))
	}
	p.mu.RLock()
	previous := p.mode
	p.mu.RUnlock()
	if err := p.setMode(c.Context(), mode); err != nil {
		return err
	}
	p.auditChange(c, "acl.mode", map[string]any{"mode": mode.String(), "previous": previous.String()})
	return c.Reply(textSegment(p.modeReply(mode)))
}

// modeReply 构造模式切换后的提示，白名单切换会明确说明名单含义反转的风险。
func (p *Plugin) modeReply(mode Mode) string {
	p.mu.RLock()
	users := len(p.users)
	p.mu.RUnlock()
	msg := "ACL 模式已设置为：" + mode.String() + "（" + modeHint(mode) + "）"
	switch mode {
	case ModeWhitelist:
		if users == 0 {
			msg += "\n警告：用户名单为空，所有用户都会被拦截；请用 /acl allow-user <id> 添加允许用户（/acl 对 admin 仍可用）。"
		} else {
			msg += "\n注意：用户名单未改变，名单内用户将被允许、未列出用户将被拦截。"
		}
	case ModeDisabled:
		msg += "\n用户名单已保留但不生效；会话黑名单与仅允许会话仍然生效。"
	}
	return msg
}

// handleClear 处理 /acl clear [users|chats|all]，默认清空用户名单（v1 语义）。
func (p *Plugin) handleClear(c *engine.Context, args []string) error {
	target := "users"
	if len(args) > 0 {
		target = strings.ToLower(strings.TrimSpace(args[0]))
	}
	switch target {
	case "users", "user", "chats", "chat", "all":
	default:
		return c.Reply(textSegment("用法：/acl clear [users|chats|all]"))
	}
	users, chats, allows, err := p.clear(c.Context(), target)
	if err != nil {
		return err
	}
	p.auditChange(c, "acl.clear", map[string]any{
		"target": target,
		"users":  users,
		"chats":  chats,
		"allows": allows,
	})
	var msg string
	switch target {
	case "chats", "chat":
		msg = fmt.Sprintf("已清空会话名单（拒绝 %d 条，仅允许 %d 条）。", chats, allows)
	default:
		msg = fmt.Sprintf("已清空用户名单（移除 %d 条）；模式保持不变。", users)
		if target == "all" {
			msg = fmt.Sprintf("已清空用户名单（移除 %d 条）与会话名单（拒绝 %d 条，仅允许 %d 条）；模式保持不变。", users, chats, allows)
		}
		p.mu.RLock()
		mode := p.mode
		p.mu.RUnlock()
		if mode == ModeWhitelist {
			msg += "\n注意：当前为白名单模式，未列出用户都会被拦截；请用 /acl allow-user <id> 添加允许用户。"
		}
	}
	return c.Reply(textSegment(msg))
}

func (p *Plugin) apply(ctx context.Context, op, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("acl: id is required")
	}
	p.mu.RLock()
	mode := p.mode
	p.mu.RUnlock()
	switch op {
	case "deny-user":
		// 同一份名单在不同模式下含义相反：白名单模式下“拒绝”= 移出允许名单。
		if mode == ModeWhitelist {
			if err := p.deleteUser(ctx, id); err != nil {
				return "", err
			}
			return "已将用户 " + id + " 移出白名单（该用户将被拒绝）。", nil
		}
		if err := p.putUser(ctx, id, userEntry{}); err != nil {
			return "", err
		}
		if mode == ModeDisabled {
			return "已记录用户 " + id + "；ACL 处于 disabled 模式，用户名单当前不生效。", nil
		}
		return "已拒绝用户 " + id + "。", nil
	case "allow-user":
		if mode == ModeWhitelist {
			if err := p.putUser(ctx, id, userEntry{}); err != nil {
				return "", err
			}
			return "已允许用户 " + id + "（加入白名单）。", nil
		}
		if err := p.deleteUser(ctx, id); err != nil {
			return "", err
		}
		if mode == ModeDisabled {
			return "已移除用户 " + id + " 的名单条目。", nil
		}
		return "已取消拒绝用户 " + id + "。", nil
	case "remove-user":
		if err := p.deleteUser(ctx, id); err != nil {
			return "", err
		}
		return "已移除用户 " + id + " 的名单条目。", nil
	case "deny-chat":
		if err := p.store.Put(ctx, namespace, "chat:"+id, []byte("1")); err != nil {
			return "", err
		}
		if err := p.store.Delete(ctx, namespace, "allow:"+id); err != nil {
			return "", err
		}
		p.mu.Lock()
		p.denyChats[id] = true
		delete(p.allowChats, id)
		p.mu.Unlock()
		return "已拒绝会话 " + id + "。", nil
	case "allow-chat":
		if err := p.store.Put(ctx, namespace, "allow:"+id, []byte("1")); err != nil {
			return "", err
		}
		if err := p.store.Delete(ctx, namespace, "chat:"+id); err != nil {
			return "", err
		}
		p.mu.Lock()
		delete(p.denyChats, id)
		p.allowChats[id] = true
		p.mu.Unlock()
		return "已将会话 " + id + " 加入仅允许列表。", nil
	case "remove-chat":
		// #223：同时撤销会话的白名单与黑名单，避免“想解禁却只能继续加白名单”。
		if err := errors.Join(
			p.store.Delete(ctx, namespace, "chat:"+id),
			p.store.Delete(ctx, namespace, "allow:"+id),
		); err != nil {
			return "", err
		}
		p.mu.Lock()
		delete(p.denyChats, id)
		delete(p.allowChats, id)
		p.mu.Unlock()
		return "已移除会话 " + id + " 的黑白名单条目。", nil
	default:
		return "", fmt.Errorf("acl: unknown op %q", op)
	}
}

// putUser 持久化用户条目后再更新内存；已有条目会保留备注与添加时间。
func (p *Plugin) putUser(ctx context.Context, id string, e userEntry) error {
	p.mu.RLock()
	if old, ok := p.users[id]; ok {
		if e.Remark == "" {
			e.Remark = old.Remark
		}
		if e.AddedAt.IsZero() {
			e.AddedAt = old.AddedAt
		}
	}
	p.mu.RUnlock()
	if e.AddedAt.IsZero() {
		e.AddedAt = time.Now().UTC()
	}
	raw, err := jsonx.Marshal(e)
	if err != nil {
		return fmt.Errorf("acl: marshal user entry: %w", err)
	}
	if err := p.store.Put(ctx, namespace, "user:"+id, raw); err != nil {
		return err
	}
	p.mu.Lock()
	p.users[id] = e
	p.mu.Unlock()
	return nil
}

// deleteUser 先删除持久化条目，再更新内存，避免持久化失败后重启“复活”名单。
func (p *Plugin) deleteUser(ctx context.Context, id string) error {
	if err := p.store.Delete(ctx, namespace, "user:"+id); err != nil {
		return err
	}
	p.mu.Lock()
	delete(p.users, id)
	p.mu.Unlock()
	return nil
}

// setRemark 更新已有用户条目的备注；用户不在名单中时返回 false。
func (p *Plugin) setRemark(ctx context.Context, id, remark string) (bool, error) {
	p.mu.RLock()
	_, ok := p.users[id]
	p.mu.RUnlock()
	if !ok {
		return false, nil
	}
	if err := p.putUser(ctx, id, userEntry{Remark: remark}); err != nil {
		return true, err
	}
	return true, nil
}

// setMode 持久化模式后再更新内存；白名单切换不需要改写名单内容。
func (p *Plugin) setMode(ctx context.Context, mode Mode) error {
	if err := p.store.Put(ctx, namespace, modeKey, []byte(mode.String())); err != nil {
		return err
	}
	p.mu.Lock()
	p.mode = mode
	p.mu.Unlock()
	return nil
}

// clearAllow 清空 allowChats 并关闭会话白名单模式（#223）。
// 先删除持久化条目，全部成功后再清内存，避免持久化失败时重启后白名单“复活”。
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

// clear 清空指定名单并返回各类条目数量；mode 本身不会改变。
func (p *Plugin) clear(ctx context.Context, target string) (users, chats, allows int, err error) {
	var keys []string
	p.mu.RLock()
	if target == "users" || target == "user" || target == "all" {
		users = len(p.users)
		for id := range p.users {
			keys = append(keys, "user:"+id)
		}
	}
	if target == "chats" || target == "chat" || target == "all" {
		chats = len(p.denyChats)
		allows = len(p.allowChats)
		for id := range p.denyChats {
			keys = append(keys, "chat:"+id)
		}
		for id := range p.allowChats {
			keys = append(keys, "allow:"+id)
		}
	}
	p.mu.RUnlock()

	var errs []error
	for _, key := range keys {
		if err := p.store.Delete(ctx, namespace, key); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return 0, 0, 0, errors.Join(errs...)
	}
	p.mu.Lock()
	if target == "users" || target == "user" || target == "all" {
		p.users = make(map[string]userEntry)
	}
	if target == "chats" || target == "chat" || target == "all" {
		p.denyChats = make(map[string]bool)
		p.allowChats = make(map[string]bool)
	}
	p.mu.Unlock()
	return users, chats, allows, nil
}

func (p *Plugin) describe() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var b strings.Builder
	b.WriteString("ACL 模式：" + p.mode.String() + "（" + modeHint(p.mode) + "）\n")
	b.WriteString("用户名单：" + joinUsers(p.users) + "\n")
	b.WriteString("拒绝会话：" + joinKeys(p.denyChats) + "\n")
	allowHint := "未启用"
	if len(p.allowChats) > 0 {
		allowHint = "非空时仅这些会话可用"
	}
	b.WriteString("仅允许会话：" + joinKeys(p.allowChats) + "（" + allowHint + "）")
	return b.String()
}

func (p *Plugin) stats() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	notes := 0
	for _, e := range p.users {
		if e.Remark != "" {
			notes++
		}
	}
	allowHint := "未启用"
	if len(p.allowChats) > 0 {
		allowHint = "已启用，仅列出会话可用"
	}
	var b strings.Builder
	b.WriteString("ACL 模式：" + p.mode.String() + "（" + modeHint(p.mode) + "）\n")
	fmt.Fprintf(&b, "用户条目：%d（含备注 %d 条）\n", len(p.users), notes)
	fmt.Fprintf(&b, "拒绝会话：%d\n", len(p.denyChats))
	fmt.Fprintf(&b, "仅允许会话：%d（%s）", len(p.allowChats), allowHint)
	return b.String()
}

// auditChange 记录一次成功的 ACL 变更（#168）；未启用 auditlog 时是空操作。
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

// load 读取 state；旧版本没有 acl/mode key，此时沿用默认黑名单模式。
func (p *Plugin) load(ctx context.Context) error {
	items, err := p.store.List(ctx, namespace, "", 0)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, item := range items {
		switch {
		case item.Key == modeKey:
			mode, ok := parseMode(string(item.Value))
			if !ok {
				return fmt.Errorf("acl: invalid persisted mode %q", strings.TrimSpace(string(item.Value)))
			}
			p.mode = mode
		case strings.HasPrefix(item.Key, "user:"):
			p.users[strings.TrimPrefix(item.Key, "user:")] = decodeUserEntry(item.Value)
		case strings.HasPrefix(item.Key, "chat:"):
			p.denyChats[strings.TrimPrefix(item.Key, "chat:")] = true
		case strings.HasPrefix(item.Key, "allow:"):
			p.allowChats[strings.TrimPrefix(item.Key, "allow:")] = true
		}
	}
	return nil
}

// decodeUserEntry 解析用户条目；兼容 v2 早期的存在性值 "1"。
func decodeUserEntry(raw []byte) userEntry {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return userEntry{}
	}
	var e userEntry
	if err := jsonx.Unmarshal(raw, &e); err != nil {
		return userEntry{}
	}
	return e
}

func joinUsers(set map[string]userEntry) string {
	if len(set) == 0 {
		return "-"
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		if remark := set[id].Remark; remark != "" {
			parts = append(parts, id+"（备注："+remark+"）")
			continue
		}
		parts = append(parts, id)
	}
	return strings.Join(parts, ", ")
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

// textSegment 构造文本回复。
func textSegment(s string) event.Segment {
	return event.Segment{Type: event.SegmentText, Text: s}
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
