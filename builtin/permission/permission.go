// Package permission 是 v2 的账号级权限服务与权限执行器。
//
// 权限来源：
//   - plugins.permission.owners/admins/trusted 配置；
//   - 群/频道角色（owner/admin）；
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
	mu      sync.RWMutex
	store   state.Store
	owners  map[string]bool
	admins  map[string]bool
	trusted map[string]bool
	grants  map[string]map[string]bool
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
		OnDenied(func(c *engine.Context) error {
			if sub := subcommand(c); sub == "" || sub == "whoami" {
				return nil
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
		}).
		Handle(func(c *engine.Context) error {
			if subcommand(c) == "whoami" {
				return nil
			}
			return p.handleManage(c)
		})
	eng.OnDefinition(event.KindPrivateMessage, def).
		ID("permission/private/manage").
		Block().
		Handle(func(c *engine.Context) error {
			if subcommand(c) == "whoami" {
				return p.handleWhoami(c)
			}
			if !p.Authorize(c.Context(), c.Event(), "admin") {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}
			return p.handleManage(c)
		})
	// whoami 对所有人开放；放在管理 matcher 之后，Block 保证管理员命令不会重复执行。
	eng.OnDefinition(event.KindGroupMessage, command.Definition{
		Name:    "perm",
		Aliases: []string{"permission"},
		Usage:   "/perm whoami",
		Summary: "查看自己的权限",
		Hidden:  true,
	}).
		ID("permission/group/whoami").
		Block().
		Handle(func(c *engine.Context) error {
			if subcommand(c) != "whoami" {
				return nil
			}
			return p.handleWhoami(c)
		})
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
	if len(args) < 2 {
		def, _ := c.Definition()
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
	}
	sub, user := args[0], args[1]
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
	switch ev.Sender.GroupRole {
	case event.GroupRoleOwner:
		rank = rankOwner
	case event.GroupRoleAdmin:
		if rank < rankAdmin {
			rank = rankAdmin
		}
	}
	grants := p.grants[user]
	for _, required := range permissions {
		if required == "user" {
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
	rankTrusted = 1
	rankAdmin   = 2
	rankOwner   = 3
)

// canManagePermission 限制 /perm 只能授予/撤销不高于操作者“显式配置角色”的权限。
//
// 群管理员/群主可以执行日常管理命令，但不能借此把群角色提升为全局
// owner/admin，否则任意群主都能给自己发全局 owner。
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
	if permission == "*" || permission == "*:*" {
		return rank >= rankOwner
	}
	required := permissionRank(permission)
	if required == 0 {
		// 普通权限串（如 command:weather）由 admin 管理。
		return rank >= rankAdmin
	}
	return rank >= required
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
	switch ev.Sender.GroupRole {
	case event.GroupRoleOwner:
		add("owner")
	case event.GroupRoleAdmin:
		add("admin")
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
// 同时接受 v2 的 "prefix.*" 与 v1 importer 写入的 "resource:*"：
// 后者在 v1 中表示该 resource 下的任意 action，迁移后不应退化为精确匹配。
func grantMatches(have, required string) bool {
	if have == "*" || have == required {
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
func (p *Plugin) Grant(ctx context.Context, userID, permission string) error {
	p.mu.Lock()
	if p.grants[userID] == nil {
		p.grants[userID] = make(map[string]bool)
	}
	p.grants[userID][permission] = true
	p.mu.Unlock()
	return p.save(ctx, userID)
}

// Revoke 撤销权限并持久化。
func (p *Plugin) Revoke(ctx context.Context, userID, permission string) error {
	p.mu.Lock()
	if p.grants[userID] != nil {
		delete(p.grants[userID], permission)
	}
	empty := len(p.grants[userID]) == 0
	p.mu.Unlock()
	if empty {
		if err := p.store.Delete(ctx, namespace, "user:"+userID); err != nil && !errors.Is(err, state.ErrNotFound) {
			return err
		}
		return nil
	}
	return p.save(ctx, userID)
}

// Has 判断用户是否被显式授权。
func (p *Plugin) Has(userID, permission string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.grants[userID][permission]
}

func (p *Plugin) save(ctx context.Context, userID string) error {
	p.mu.RLock()
	set := make([]string, 0, len(p.grants[userID]))
	for perm := range p.grants[userID] {
		set = append(set, perm)
	}
	p.mu.RUnlock()
	sort.Strings(set)
	raw, err := jsonx.Marshal(set)
	if err != nil {
		return err
	}
	return p.store.Put(ctx, namespace, "user:"+userID, raw)
}

func (p *Plugin) load(ctx context.Context) error {
	if p.store == nil {
		return nil
	}
	items, err := p.store.List(ctx, namespace, "user:", 0)
	if err != nil {
		return fmt.Errorf("permission: load: %w", err)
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
