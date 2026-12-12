// Package permission 是 v2 的账号级权限服务与权限执行器。
//
// 权限来源：
//   - plugins.permission.owners/admins/trusted 配置（账号级）；
//   - 群/频道角色（owner/admin）→ 当前会话的 chat-admin（#217）；
//   - 运行时 /perm grant 的持久化授权。
//
// 授权在命令分发前由 engine.Authorizer 统一执行，插件不再各自调用 Has。
package permission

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
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const namespace = "permission"

// Plugin 保存账号内 user -> permission 集合。
type Plugin struct {
	mu sync.RWMutex
	// persistMu 串行化 Grant/Revoke 的“改内存 + 快照 + 持久化”（#265）。
	// 没有它时并发管理员操作可能把较旧的快照后写，撤销的授权会复活。
	persistMu sync.Mutex
	store     state.Store
	owners    map[string]bool
	admins    map[string]bool
	trusted   map[string]bool
	grants    map[string]map[string]bool
}

// New 返回 permission 插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "permission",
			Version:     "2.0.0",
			Description: "账号级权限、角色与 /perm 管理命令",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	p := &Plugin{
		store:   st,
		owners:  stringSet(pctx.Config["owners"]),
		admins:  stringSet(pctx.Config["admins"]),
		trusted: stringSet(pctx.Config["trusted"]),
		grants:  make(map[string]map[string]bool),
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	if pctx.Engine != nil {
		pctx.Engine.SetAuthorizer(p)
		registerCommands(pctx.Engine, p)
	}
	return p, nil
}

func registerCommands(eng *engine.Engine, p *Plugin) {
	def := command.Definition{
		Name:        "perm",
		Aliases:     []string{"permission"},
		Usage:       "/perm <grant|revoke|list|whoami> [user] [permission]",
		Summary:     "查看或管理权限",
		Category:    "管理",
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "grant", Usage: "/perm grant <user> <permission>", Summary: "授予权限"},
			{Name: "revoke", Usage: "/perm revoke <user> <permission>", Summary: "撤销权限"},
			{Name: "list", Usage: "/perm list [user]", Summary: "列出授权"},
			{Name: "whoami", Usage: "/perm whoami", Summary: "查看自己的权限"},
		},
	}
	eng.OnDefinition(event.KindGroupMessage, def).
		ID("permission/group/manage").
		Block().
		OnDenied(p.manageDenied).
		Handle(func(c *engine.Context) error {
			// #206：授权的 whoami 由管理分支直接处理，不再返回 nil 被 Block 吞掉。
			return p.handleManage(c)
		})
	eng.OnDefinition(event.KindPrivateMessage, def).
		ID("permission/private/manage").
		Block().
		OnDenied(p.manageDenied).
		Handle(func(c *engine.Context) error {
			return p.handleManage(c)
		})
	// #206：不再注册开放的 whoami matcher；whoami 在管理 matcher 的
	// 授权/拒绝两条路径上分别处理，避免 Block 造成行为倒置。
}

// manageDenied 处理 /perm 的未授权分支。
//
// #206：whoami 对所有用户开放，必须在这里直接回复。被拒绝的 matcher
// 会 continue 而不是执行 Block，若留到后续开放 matcher 会形成
// “管理员无回复、普通用户有回复”的倒置行为。
func (p *Plugin) manageDenied(c *engine.Context) error {
	switch sub := subcommand(c); sub {
	case "":
		return nil
	case "whoami":
		return p.handleWhoami(c)
	default:
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
	}
}

func subcommand(c *engine.Context) string {
	inv, ok := c.Invocation()
	if !ok || len(inv.Args) == 0 {
		return ""
	}
	return inv.Args[0]
}

func (p *Plugin) handleManage(c *engine.Context) error {
	args := c.Args()
	if len(args) == 0 {
		def, _ := c.Definition()
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
	}
	sub := args[0]
	user := ""
	if len(args) >= 2 {
		user = args[1]
	}
	switch sub {
	case "grant", "revoke":
		if len(args) < 3 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/perm " + sub + " <user> <permission>"})
		}
		perm := args[2]
		if !p.canManagePermission(c.Event().Sender.ID, perm) {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "不能授予或撤销高于自身的权限。"})
		}
		var err error
		if sub == "grant" {
			err = p.Grant(c.Context(), user, perm)
		} else {
			err = p.Revoke(c.Context(), user, perm)
		}
		if err != nil {
			return err
		}
		return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("已%s %s 的 %s 权限。", map[string]string{"grant": "授予", "revoke": "撤销"}[sub], user, perm)})
	case "list":
		// #225：list 的 user 可选；缺省时 describe("") 列出全部授权。
		return c.Reply(event.Segment{Type: event.SegmentText, Text: p.describe(user)})
	case "whoami":
		return p.handleWhoami(c)
	default:
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + sub})
	}
}

func (p *Plugin) handleWhoami(c *engine.Context) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: "你的权限：" + strings.Join(p.effective(c.Event()), ", ")})
}

// Authorize 实现 engine.Authorizer。
//
// 热路径直接按角色等级与授权表判定，不构造 effective 集合：
// 每条权限命令都会经过这里，排序/分配会放大到整个命令吞吐上。
//
// 权限分为两层（#217）：
//   - 账号级 owner/admin/trusted：只来自配置、显式授权或 /perm grant，
//     可执行跨会话命令（messagelog、acl、broadcast 等）；
//   - 会话级 chat-admin：群主/群管理员自动获得，只用于禁言、欢迎、
//     关键词过滤等当前会话内的管理命令。
//
// 群角色绝不能提升账号级 rank，否则任意群的 admin 都能执行账号级命令。
func (p *Plugin) Authorize(_ context.Context, ev event.Event, permissions ...string) bool {
	if len(permissions) == 0 {
		return true
	}
	if ev.Sender.IsSelf {
		return false
	}
	user := ev.Sender.ID
	p.mu.RLock()
	defer p.mu.RUnlock()

	rank := 0
	switch {
	case p.owners[user]:
		rank = rankOwner
	case p.admins[user]:
		rank = rankAdmin
	case p.trusted[user]:
		rank = rankTrusted
	}
	// #217：群角色只授予当前会话的 chat-admin，不再改写账号级 rank。
	chatAdmin := ev.Sender.GroupRole == event.GroupRoleOwner || ev.Sender.GroupRole == event.GroupRoleAdmin
	grants := p.grants[user]
	for _, required := range permissions {
		if required == "user" {
			return true
		}
		if required == permChatAdmin && (chatAdmin || rank >= rankAdmin) {
			return true
		}
		requiredRank := permissionRank(required)
		if requiredRank > 0 && rank >= requiredRank {
			return true
		}
		if len(grants) == 0 {
			continue
		}
		if grants[required] || grants["*"] {
			return true
		}
		for have := range grants {
			// 显式 admin/owner 授权覆盖 chat-admin；chat-admin 不能反向覆盖 admin。
			if required == permChatAdmin && permissionRank(have) >= rankAdmin {
				return true
			}
			if requiredRank > 0 && permissionRank(have) >= requiredRank {
				return true
			}
			if grantMatches(have, required) {
				return true
			}
		}
	}
	return false
}

const (
	// permChatAdmin 是群主/群管理员在当前会话内的管理权限（#217）。
	// 它没有账号级 rank，不能通过 permissionRank 提升为 admin/owner。
	permChatAdmin = "chat-admin"

	rankTrusted = 1
	rankAdmin   = 2
	rankOwner   = 3
)

// canManagePermission 限制 /perm 只能授予/撤销不高于操作者“显式配置角色”的权限。
//
// 群角色不参与这里的 rank（#217），因此群主/群管理员不能通过 /perm
// 把自己提升为账号级 owner/admin。
//
// #265：owner:* 与 * / *:* 一样是 owner 等价授权（grantMatches 会把它
// 匹配到 owner），必须按 owner 等级校验，不能让 admin 通过 owner:* 自授
// 最高角色。
func (p *Plugin) canManagePermission(actor, permission string) bool {
	p.mu.RLock()
	rank := 0
	switch {
	case p.owners[actor]:
		rank = rankOwner
	case p.admins[actor]:
		rank = rankAdmin
	case p.trusted[actor]:
		rank = rankTrusted
	}
	p.mu.RUnlock()
	required := manageRank(permission)
	if required == 0 {
		// 普通权限串（如 command:weather）由 admin 管理。
		return rank >= rankAdmin
	}
	return rank >= required
}

// manageRank 返回授予该权限所需的账号级等级。
//
// 精确角色与等价通配（owner:*）按角色等级计算；* / *:* 是跨资源通配，
// 只能由 owner 授予。普通权限串返回 0，由 admin 管理。
func manageRank(permission string) int {
	switch permission {
	case "*", "*:*":
		return rankOwner
	}
	if rank := permissionRank(permission); rank > 0 {
		return rank
	}
	if strings.HasSuffix(permission, ":*") {
		// owner:* 在 grantMatches 中覆盖 owner；admin:* 覆盖 admin。
		return permissionRank(strings.TrimSuffix(permission, ":*"))
	}
	return 0
}

func permissionRank(name string) int {
	switch name {
	case "trusted":
		return rankTrusted
	case "admin":
		return rankAdmin
	case "owner":
		return rankOwner
	default:
		// 包含 chat-admin：会话级权限没有账号级 rank（#217）。
		return 0
	}
}

func (p *Plugin) effective(ev event.Event) []string {
	user := ev.Sender.ID
	p.mu.RLock()
	defer p.mu.RUnlock()
	set := make(map[string]bool)
	add := func(perm string) { set[perm] = true }
	switch {
	case p.owners[user]:
		add("owner")
	case p.admins[user]:
		add("admin")
	case p.trusted[user]:
		add("trusted")
	}
	// #217：群角色只展示当前会话的 chat-admin，不再伪装成账号级 admin/owner。
	switch ev.Sender.GroupRole {
	case event.GroupRoleOwner, event.GroupRoleAdmin:
		add(permChatAdmin)
	}
	for perm := range p.grants[user] {
		add(perm)
	}
	out := make([]string, 0, len(set))
	for perm := range set {
		out = append(out, perm)
	}
	sort.Strings(out)
	return out
}

// grantMatches 判断一条直接授权是否覆盖 required。
//
// 同时接受 v2 的 "prefix.*" 与旧 importer 曾写入的 "resource:*"：
// #263 之后 importer 不再合成 resource:*，但已导入的 state 仍需按 v1
// “该 resource 下任意 action”的语义解释；"*:*" 也按跨资源通配处理。
func grantMatches(have, required string) bool {
	if have == "*" || have == "*:*" || have == required {
		return true
	}
	if strings.HasSuffix(have, ".*") && strings.HasPrefix(required, strings.TrimSuffix(have, "*")) {
		return true
	}
	if strings.HasSuffix(have, ":*") {
		base := strings.TrimSuffix(have, ":*")
		return required == base || strings.HasPrefix(required, base+":")
	}
	return false
}

// Grant 给用户授予权限并持久化。
//
// #265：persistMu 覆盖“改内存 + 快照 + Put”，保证并发 Grant/Revoke 以同一
// 顺序应用；持久化失败时回滚内存，调用方能得到明确错误而不是内存/磁盘分叉。
func (p *Plugin) Grant(ctx context.Context, userID, permission string) error {
	permission = strings.TrimSpace(permission)
	if permission == "" {
		return fmt.Errorf("permission: empty permission")
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()

	p.mu.Lock()
	if p.grants == nil {
		p.grants = make(map[string]map[string]bool)
	}
	if p.grants[userID] == nil {
		p.grants[userID] = make(map[string]bool)
	}
	_, existed := p.grants[userID][permission]
	p.grants[userID][permission] = true
	raw, err := marshalGrantsLocked(p.grants[userID])
	p.mu.Unlock()
	if err != nil {
		p.restoreGrant(userID, permission, existed)
		return err
	}
	if err := p.store.Put(ctx, namespace, "user:"+userID, raw); err != nil {
		p.restoreGrant(userID, permission, existed)
		return fmt.Errorf("permission: persist grant %q for %q: %w", permission, userID, err)
	}
	return nil
}

// Revoke 撤销权限并持久化（#265：与 Grant 共用 persistMu，撤销结果不会被
// 并发写入的旧快照覆盖）。
func (p *Plugin) Revoke(ctx context.Context, userID, permission string) error {
	permission = strings.TrimSpace(permission)
	if permission == "" {
		return fmt.Errorf("permission: empty permission")
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()

	p.mu.Lock()
	_, existed := p.grants[userID][permission]
	if p.grants[userID] != nil {
		delete(p.grants[userID], permission)
	}
	empty := len(p.grants[userID]) == 0
	var raw []byte
	var err error
	if !empty {
		raw, err = marshalGrantsLocked(p.grants[userID])
	}
	p.mu.Unlock()
	if err != nil {
		p.restoreGrant(userID, permission, existed)
		return err
	}
	var persistErr error
	if empty {
		persistErr = p.store.Delete(ctx, namespace, "user:"+userID)
		if errors.Is(persistErr, state.ErrNotFound) {
			persistErr = nil
		}
	} else {
		persistErr = p.store.Put(ctx, namespace, "user:"+userID, raw)
	}
	if persistErr != nil {
		p.restoreGrant(userID, permission, existed)
		return fmt.Errorf("permission: persist revoke %q for %q: %w", permission, userID, persistErr)
	}
	return nil
}

// restoreGrant 回滚一次失败的 Grant/Revoke 对内存的修改。
func (p *Plugin) restoreGrant(userID, permission string, existed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !existed {
		if set := p.grants[userID]; set != nil {
			delete(set, permission)
			if len(set) == 0 {
				delete(p.grants, userID)
			}
		}
		return
	}
	if p.grants == nil {
		p.grants = make(map[string]map[string]bool)
	}
	if p.grants[userID] == nil {
		p.grants[userID] = make(map[string]bool)
	}
	p.grants[userID][permission] = true
}

// Has 判断用户是否被显式授权。
func (p *Plugin) Has(userID, permission string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.grants[userID][permission]
}

// marshalGrantsLocked 序列化一个用户的授权集合；调用方必须持有 p.mu。
func marshalGrantsLocked(grants map[string]bool) ([]byte, error) {
	set := make([]string, 0, len(grants))
	for perm := range grants {
		set = append(set, perm)
	}
	sort.Strings(set)
	return jsonx.Marshal(set)
}

func (p *Plugin) load(ctx context.Context) error {
	if p.store == nil {
		return nil
	}
	items, err := p.store.List(ctx, namespace, "user:", 0)
	if err != nil {
		return fmt.Errorf("permission: load: %w", err)
	}
	if p.grants == nil {
		p.grants = make(map[string]map[string]bool)
	}
	for _, item := range items {
		var perms []string
		if err := jsonx.Unmarshal(item.Value, &perms); err != nil {
			continue
		}
		user := strings.TrimPrefix(item.Key, "user:")
		if user == "" {
			continue
		}
		set := make(map[string]bool, len(perms))
		for _, perm := range perms {
			set[perm] = true
		}
		p.grants[user] = set
	}
	return nil
}

func (p *Plugin) describe(user string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if user != "" {
		perms := make([]string, 0, len(p.grants[user]))
		for perm := range p.grants[user] {
			perms = append(perms, perm)
		}
		sort.Strings(perms)
		return fmt.Sprintf("%s: %s", user, strings.Join(perms, ", "))
	}
	users := make([]string, 0, len(p.grants))
	for id := range p.grants {
		users = append(users, id)
	}
	sort.Strings(users)
	var b strings.Builder
	for _, id := range users {
		perms := make([]string, 0, len(p.grants[id]))
		for perm := range p.grants[id] {
			perms = append(perms, perm)
		}
		sort.Strings(perms)
		fmt.Fprintf(&b, "%s: %s\n", id, strings.Join(perms, ", "))
	}
	if b.Len() == 0 {
		return "暂无授权。"
	}
	return strings.TrimSpace(b.String())
}

func stringSet(raw any) map[string]bool {
	out := make(map[string]bool)
	switch v := raw.(type) {
	case []string:
		for _, s := range v {
			if s != "" {
				out[s] = true
			}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out[s] = true
			}
		}
	case string:
		if v != "" {
			out[v] = true
		}
	}
	return out
}
