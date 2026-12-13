// Package permission 是 v2 的账号级权限服务与权限执行器。
//
// 权限来源：
//   - plugins.permission.owners/admins/trusted 配置（账号级）；
//   - 群/频道角色（owner/admin）→ 当前会话的 chat-admin（#217）；
//   - 运行时 /perm grant 的持久化授权。
//
// 授权在命令分发前由 engine.Authorizer 统一执行，插件不再各自调用 Has。
//
// # 角色与 /perm role
//
// 内置角色 owner/admin/trusted 固定为等级 3/2/1，不写入状态；自定义角色用
// /perm role define|delete 管理，用 /perm role assign|revoke 分配给用户。
// 这是 v1 `/perm role` 的显式替代：v1 的 role 子命令语义（定义、分配、撤销）
// 在这里一一对应，不再有隐式的角色映射表。
//
// # 角色邀请码（v1 /code 的对等实现）
//
// /perm code create <role> [ttl] 创建单次邀请码，/perm code redeem <code>
// 兑换角色；create/list/revoke 需要 admin，redeem 对所有用户开放（仍走正常
// 事件与 ACL 管道）。邀请码大小写不敏感，固定 10 位大写字母数字，持久化在
// 权限状态的 code:<CODE> 键。无效、过期、已使用、格式错误的错误文本完全
// 一致（“验证码无效或已过期”），避免被用来探测有效码。
//
// 注意与 builtin/verifycode 区分：本包发放的是“角色邀请码”，兑换后授予角色；
// builtin/verifycode 是入群验证码，只用于新成员准入，两者互不复用状态。
//
// # 首次启动与引导（first-run bootstrap）
//
// v2 没有隐式 owner，也不会在首次启动时自动把第一个发言者提升为管理员。
// 安全路径是：在首次启动前于配置中设置
//
//	plugins:
//	  permission:
//	    owners: ["<平台账号ID>"]
//
// 需要多人管理时再配置 admins/trusted，或用 owner 执行 /perm grant、
// /perm role assign。owners/admins/trusted 为空时，没有任何用户能通过
// /perm 授予权限、分配角色或创建角色邀请码（都需要 admin 级 rank），
// 因此不会出现“先到先得”的提权窗口；修改配置后重启（或重载插件）生效。
//
// 禁止把 `*`、群主/群管理员身份当作账号级 owner：群角色只授予当前会话的
// chat-admin（#217），不能改写账号级 rank。
package permission

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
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

const namespace = "permission"

// Plugin 保存账号内 user -> permission 集合与角色定义/分配。
type Plugin struct {
	mu      sync.RWMutex
	writeMu sync.Mutex // 串行化角色管理的“检查 + 写入”，防止 TOCTOU 提权
	// persistMu 串行化 Grant/Revoke 的“改内存 + 快照 + 持久化”（#265）。
	// 没有它时并发管理员操作可能把较旧的快照后写，撤销的授权会复活。
	persistMu sync.Mutex
	store     state.Store
	owners    map[string]bool
	admins    map[string]bool
	trusted   map[string]bool
	grants    map[string]map[string]bool
	// roles 是自定义角色定义；内置 owner/admin/trusted 不在此表。
	roles map[string]Role
	// userRoles 是 user -> 角色名集合，持久化到 roles:<user>。
	userRoles map[string]map[string]bool
	// audit 写入结构化审计记录；未启用 auditlog 时为 nil（空操作）。
	audit func(plugin.AuditRecord)
}

// New 返回 permission 插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "permission",
			Version:     "2.1.0",
			Description: "账号级权限、角色、角色邀请码与 /perm 管理命令",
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
	roles, err := parseRolesConfig(pctx.Config["roles"])
	if err != nil {
		return nil, fmt.Errorf("permission: roles: %w", err)
	}
	if roles == nil {
		roles = make(map[string]Role)
	}
	p := &Plugin{
		store:     st,
		owners:    stringSet(pctx.Config["owners"]),
		admins:    stringSet(pctx.Config["admins"]),
		trusted:   stringSet(pctx.Config["trusted"]),
		grants:    make(map[string]map[string]bool),
		roles:     roles,
		userRoles: make(map[string]map[string]bool),
		audit:     pctx.Audit,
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
		Usage:       "/perm <grant|revoke|list|whoami|role|code> [user] [permission]",
		Summary:     "查看或管理权限、角色与角色邀请码",
		Category:    "管理",
		Permissions: []string{"admin"},
		Subcommands: []command.Subcommand{
			{Name: "grant", Usage: "/perm grant <user> <permission>", Summary: "授予权限"},
			{Name: "revoke", Usage: "/perm revoke <user> <permission>", Summary: "撤销权限"},
			{Name: "list", Usage: "/perm list [user]", Summary: "列出授权"},
			{Name: "whoami", Usage: "/perm whoami", Summary: "查看自己的权限（所有人可用）"},
			{Name: "role", Usage: "/perm role <list|define|delete|assign|revoke> ...", Summary: "管理角色（v1 /perm role 的替代）"},
			{Name: "roles", Usage: "/perm roles", Summary: "列出角色（同 role list）"},
			{Name: "code", Usage: "/perm code <create|list|revoke|redeem> ...", Summary: "角色邀请码：create/list/revoke 需 admin，redeem 所有人可用"},
		},
		Examples: []string{
			"/perm role assign @user moderator",
			"/perm code create moderator 24h",
			"/perm code redeem ABCD234567",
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
// #206：whoami 对所有用户开放，必须在这里直接回复；管理 matcher 带 Block，
// 不能依靠后续开放 matcher 兜底。#307 起拒绝路径同样终止路由，这条约束
// 不再依赖“拒绝后继续尝试下一个 matcher”的旧行为。
func (p *Plugin) manageDenied(c *engine.Context) error {
	switch sub := subcommand(c); sub {
	case "":
		return nil
	case "whoami":
		return p.handleWhoami(c)
	case "code":
		// redeem 对所有用户开放；create/list/revoke 仍需要 admin。
		args := c.Args()
		if len(args) >= 2 && args[1] == "redeem" {
			return p.handleCode(c, args[1:])
		}
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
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
		p.auditChange(c, "permission."+sub, map[string]any{
			"permission": perm,
			"target":     user,
		})
		return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("已%s %s 的 %s 权限。", map[string]string{"grant": "授予", "revoke": "撤销"}[sub], user, perm)})
	case "list":
		// #225：list 的 user 可选；缺省时 describe("") 列出全部授权。
		return c.Reply(event.Segment{Type: event.SegmentText, Text: p.describe(user)})
	case "whoami":
		return p.handleWhoami(c)
	case "role":
		return p.handleRole(c, args[1:])
	case "roles":
		return p.handleRole(c, []string{"list"})
	case "code":
		return p.handleCode(c, args[1:])
	default:
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + sub})
	}
}

// handleCode 处理 /perm code 子命令。
//
// create/list/revoke 需要 admin：matcher 已做一次授权，这里再做显式检查，
// 保证从 manageDenied 或直接调用进入时也不会提权。redeem 对所有用户开放。
func (p *Plugin) handleCode(c *engine.Context, args []string) error {
	reply := func(text string) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
	}
	if len(args) == 0 {
		return reply("用法：/perm code <create|list|revoke|redeem> ...")
	}
	action := args[0]
	actor := c.Event().Sender.ID
	if action != "redeem" && p.rank(actor) < rankAdmin {
		return reply("权限不足：需要 admin 权限。")
	}
	switch action {
	case "create":
		if len(args) < 2 {
			return reply("用法：/perm code create <role> [ttl]")
		}
		ttl := defaultCodeTTL
		if len(args) >= 3 {
			parsed, err := time.ParseDuration(args[2])
			if err != nil || parsed <= 0 {
				return reply("有效期必须是正时长，例如 30m、24h。")
			}
			ttl = parsed
		}
		record, err := p.createCode(c.Context(), actor, args[1], ttl)
		if err != nil {
			return reply("创建邀请码失败：" + err.Error())
		}
		p.auditChange(c, "permission.code.create", map[string]any{
			"code": record.Code,
			"role": record.Role,
			"ttl":  ttl.String(),
		})
		return reply(fmt.Sprintf("已创建角色邀请码 %s（角色 %s，有效期 %s）。", record.Code, record.Role, ttl))
	case "list":
		codes, err := p.listCodes(c.Context())
		if err != nil {
			return reply("列取邀请码失败：" + err.Error())
		}
		return reply(describeCodes(codes))
	case "revoke":
		if len(args) < 2 {
			return reply("用法：/perm code revoke <code>")
		}
		record, err := p.revokeCode(c.Context(), actor, args[1])
		if err != nil {
			return reply("撤销邀请码失败：" + err.Error())
		}
		p.auditChange(c, "permission.code.revoke", map[string]any{
			"code": record.Code,
			"role": record.Role,
		})
		return reply("已撤销角色邀请码 " + record.Code + "。")
	case "redeem":
		if len(args) < 2 {
			return reply("用法：/perm code redeem <code>")
		}
		role, err := p.redeemCode(c.Context(), actor, args[1])
		if err != nil {
			if !errors.Is(err, errCodeInvalid) {
				return reply("兑换失败，请稍后重试。")
			}
			return reply(errCodeInvalid.Error())
		}
		p.auditChange(c, "permission.code.redeem", map[string]any{
			"code":   normalizeCode(args[1]),
			"role":   role.Name,
			"target": actor,
		})
		return reply("已兑换角色 " + role.Name + "。")
	default:
		return reply("未知 code 子命令：" + action)
	}
}

// handleRole 处理 /perm role 子命令。
func (p *Plugin) handleRole(c *engine.Context, args []string) error {
	if len(args) == 0 {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/perm role <list|define|delete|assign|revoke> ..."})
	}
	action := args[0]
	rest := args[1:]
	actor := c.Event().Sender.ID
	reply := func(text string) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
	}
	switch action {
	case "list":
		return reply(p.DescribeRoles())
	case "define":
		if len(rest) < 2 {
			return reply("用法：/perm role define <name> <level> <perm,perm,...>")
		}
		level, err := strconv.Atoi(rest[1])
		if err != nil || level < 0 {
			return reply("等级必须是非负整数。")
		}
		role := Role{
			Name:        rest[0],
			Level:       level,
			Permissions: splitPermissionList(strings.Join(rest[2:], ",")),
		}
		if err := p.DefineRoleChecked(c.Context(), actor, role); err != nil {
			return reply("定义角色失败：" + err.Error())
		}
		p.auditChange(c, "permission.role.define", map[string]any{
			"role":        role.Name,
			"level":       role.Level,
			"permissions": role.Permissions,
		})
		return reply(fmt.Sprintf("已定义角色 %s（等级 %d）。", role.Name, role.Level))
	case "delete":
		if len(rest) < 1 {
			return reply("用法：/perm role delete <name>")
		}
		name := rest[0]
		meta := map[string]any{"role": name}
		if role, ok := p.lookupRole(name); ok {
			meta["level"] = role.Level
			meta["permissions"] = role.Permissions
		}
		if err := p.DeleteRoleChecked(c.Context(), actor, name); err != nil {
			return reply("删除角色失败：" + err.Error())
		}
		p.auditChange(c, "permission.role.delete", meta)
		return reply("已删除角色 " + name + "。")
	case "assign", "revoke":
		if len(rest) < 2 {
			return reply("用法：/perm role " + action + " <user> <role>")
		}
		target, roleName := rest[0], rest[1]
		var err error
		if action == "assign" {
			err = p.AssignRoleChecked(c.Context(), actor, target, roleName)
		} else {
			err = p.RevokeRoleChecked(c.Context(), actor, target, roleName)
		}
		if err != nil {
			return reply("操作角色失败：" + err.Error())
		}
		meta := map[string]any{"role": roleName, "target": target}
		if role, ok := p.lookupRole(roleName); ok {
			meta["level"] = role.Level
			meta["permissions"] = role.Permissions
		}
		p.auditChange(c, "permission.role."+action, meta)
		done := map[string]string{"assign": "已授予", "revoke": "已撤销"}[action]
		return reply(fmt.Sprintf("%s %s 的角色 %s。", done, target, roleName))
	default:
		return reply("未知 role 子命令：" + action)
	}
}

func (p *Plugin) handleWhoami(c *engine.Context) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: "你的权限：" + strings.Join(p.effective(c.Event()), ", ")})
}

// auditChange 记录一次成功的权限/角色变更（#168）；未启用 auditlog 时是空操作。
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

	// rank 由配置的内置身份与已分配角色的最高等级共同决定；
	// 角色权限在下面按角色索引直接匹配，不在热路径重建 effective 集合。
	rank := p.rankLocked(user)
	// #217：群角色只授予当前会话的 chat-admin，不再改写账号级 rank。
	chatAdmin := ev.Sender.GroupRole == event.GroupRoleOwner || ev.Sender.GroupRole == event.GroupRoleAdmin
	grants := p.grants[user]
	userRoles := p.userRoles[user]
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
		if grants[required] || grants["*"] {
			return true
		}
		for have := range grants {
			if permissionAllows(have, required) {
				return true
			}
		}
		for roleName := range userRoles {
			role, ok := p.roleLocked(roleName)
			if !ok {
				continue
			}
			for _, have := range role.Permissions {
				if permissionAllows(have, required) {
					return true
				}
			}
		}
	}
	return false
}

// permissionAllows 判断一条已持有的权限串是否覆盖 required。
//
// 同时处理等级权限（admin 覆盖 trusted）、v1 的 chat-admin 提升规则，
// 以及 "resource:*"/"prefix.*" 通配。
func permissionAllows(have, required string) bool {
	if grantMatches(have, required) {
		return true
	}
	if required == permChatAdmin {
		return permissionRank(have) >= rankAdmin
	}
	if requiredRank := permissionRank(required); requiredRank > 0 {
		return permissionRank(have) >= requiredRank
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

// canManagePermission 限制 /perm 只能授予/撤销不高于操作者账号级等级的权限。
//
// 群角色不参与这里的 rank（#217），因此群主/群管理员不能通过 /perm
// 把自己提升为账号级 owner/admin。
func (p *Plugin) canManagePermission(actor, permission string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.canManagePermissionLocked(actor, permission)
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
	switch rank := p.rankLocked(user); {
	case rank >= rankOwner:
		add("owner")
	case rank >= rankAdmin:
		add("admin")
	case rank >= rankTrusted:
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
	for roleName := range p.userRoles[user] {
		role, ok := p.roleLocked(roleName)
		if !ok {
			continue
		}
		for _, perm := range role.Permissions {
			add(perm)
		}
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
	// 自定义角色定义。配置里的 roles 优先于持久化定义：配置是声明式的，
	// /perm role define 的运行时覆盖在重启后会被配置重新覆盖。
	roleItems, err := p.store.List(ctx, namespace, roleKeyPrefix, 0)
	if err != nil {
		return fmt.Errorf("permission: load roles: %w", err)
	}
	if p.roles == nil {
		p.roles = make(map[string]Role)
	}
	for _, item := range roleItems {
		name := strings.TrimPrefix(item.Key, roleKeyPrefix)
		if name == "" {
			continue
		}
		var role Role
		if err := jsonx.Unmarshal(item.Value, &role); err != nil {
			continue
		}
		role.Name = name
		role = normalizeRole(role)
		if err := validateRole(role); err != nil {
			continue
		}
		if _, exists := p.roles[name]; exists {
			continue
		}
		p.roles[name] = role
	}
	// 用户角色分配与直接授权分开持久化，避免角色名和权限串混淆。
	assignmentItems, err := p.store.List(ctx, namespace, rolesKeyPrefix, 0)
	if err != nil {
		return fmt.Errorf("permission: load role assignments: %w", err)
	}
	if p.userRoles == nil {
		p.userRoles = make(map[string]map[string]bool)
	}
	for _, item := range assignmentItems {
		user := strings.TrimPrefix(item.Key, rolesKeyPrefix)
		if user == "" {
			continue
		}
		var names []string
		if err := jsonx.Unmarshal(item.Value, &names); err != nil {
			continue
		}
		set := make(map[string]bool, len(names))
		for _, name := range names {
			if name != "" {
				set[name] = true
			}
		}
		if len(set) > 0 {
			p.userRoles[user] = set
		}
	}
	return nil
}

func (p *Plugin) describe(user string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if user != "" {
		return userSummary(user, p.grants[user], p.userRoles[user])
	}
	seen := make(map[string]bool, len(p.grants)+len(p.userRoles))
	for id := range p.grants {
		seen[id] = true
	}
	for id := range p.userRoles {
		seen[id] = true
	}
	users := make([]string, 0, len(seen))
	for id := range seen {
		users = append(users, id)
	}
	sort.Strings(users)
	var b strings.Builder
	for _, id := range users {
		fmt.Fprintln(&b, userSummary(id, p.grants[id], p.userRoles[id]))
	}
	if b.Len() == 0 {
		return "暂无授权。"
	}
	return strings.TrimSpace(b.String())
}

func userSummary(user string, grants, roles map[string]bool) string {
	perms := sortedKeys(grants)
	line := fmt.Sprintf("%s: %s", user, strings.Join(perms, ", "))
	if len(roles) > 0 {
		line += " (roles: " + strings.Join(sortedKeys(roles), ", ") + ")"
	}
	return line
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
