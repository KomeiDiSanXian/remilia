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
// 兑换角色；create/list/revoke 需要 admin，普通角色 redeem 对所有用户开放
// （仍走正常事件与 ACL 管道），但 owner 级/全局通配角色只有 owner 可兑换（#372）。
// list 只展示操作者有权管理的角色邀请码；完整邀请码只在私聊回复中展示，
// 群聊回复与审计 Meta 只记录掩码/前缀。邀请码大小写不敏感，固定 10 位大写
// 字母数字，持久化在权限状态的 code:<CODE> 键。无效、过期、已使用、格式错误
// 的错误文本完全一致（“验证码无效或已过期”），避免被用来探测有效码。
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
	"github.com/KomeiDiSanXian/remilia/v2/identity"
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
	// persistGate 是包内测试注入的通道信号量（#402）；nil 时使用 persistMu。
	persistGate chan struct{}
	store       state.Store
	// subjectStore 是租户级共享存储（#234）：usr_ 主体的授权/角色写入这里，
	// 使同一租户的多个账号实例看到同一份数据。identity 未启用时为 nil。
	subjectStore state.Store
	// resolver 是跨平台身份解析器（#234）；nil 表示 identity 未启用。
	resolver identity.Resolver
	owners   map[string]bool
	admins   map[string]bool
	trusted  map[string]bool
	grants   map[string]map[string]bool
	// roles 是自定义角色定义；内置 owner/admin/trusted 不在此表。
	roles map[string]Role
	// roleOrigins 记录每个自定义角色定义的来源与优先级（#687）：
	// config（plugins.permission.roles，始终优先）/ local（账号本地持久化）/
	// shared（租户共享存储管理，可刷新/覆盖/删除）。共享刷新不得覆盖或删除
	// config 角色，也不得用共享删除语义误删仅配置/本地定义的角色。
	roleOrigins map[string]roleOrigin
	// userRoles 是 user -> 角色名集合，持久化到 roles:<user>。
	userRoles map[string]map[string]bool
	// builtinRanks 是 owners/admins/trusted 的合并等级索引（setup 构建；
	// 直接构造的测试 Plugin 为 nil 时回退到三个原始 map）。
	builtinRanks map[string]int
	// authIndex 按用户缓存热路径所需的内置等级与直接授权快照（setup/写操作维护）；
	// 为 nil 时回退到原始 grants/userRoles map，保证直接构造的测试 Plugin 仍正确。
	authIndex map[string]*authEntry
	// audit 写入结构化审计记录；未启用 auditlog 时为 nil（空操作）。
	audit func(plugin.AuditRecord)
}

// authEntry 是 Authorize 热路径的只读快照；写操作在 p.mu 下整体替换。
type authEntry struct {
	rank      int
	exact     []string
	wildcards []string
}

// Config 是 plugins.permission 的类型化配置，同时作为 ConfigSchema 的唯一来源。
// 字段保留 any 以兼容既有配置形态（列表/映射/单个字符串及嵌套角色定义）。
type Config struct {
	Roles   any `yaml:"roles" plugin:"description=自定义角色定义（列表或 name->role 映射）"`
	Owners  any `yaml:"owners" plugin:"description=owner 用户 ID 列表或单个字符串"`
	Admins  any `yaml:"admins" plugin:"description=admin 用户 ID 列表或单个字符串"`
	Trusted any `yaml:"trusted" plugin:"description=trusted 用户 ID 列表或单个字符串"`
}

// New 返回 permission 插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "permission",
			Version:         "2.2.0",
			Description:     "账号级权限、角色、角色邀请码与 /perm 管理命令",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"permission"},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	cfg, err := pctx.DecodeConfig[Config]()
	if err != nil {
		return nil, fmt.Errorf("permission: %w", err)
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	roles, err := parseRolesConfig(cfg.Roles)
	if err != nil {
		return nil, fmt.Errorf("permission: roles: %w", err)
	}
	if roles == nil {
		roles = make(map[string]Role)
	}
	p := &Plugin{
		store:        st,
		subjectStore: identitySubjectStore(pctx),
		resolver:     identityResolver(pctx),
		owners:       stringSet(cfg.Owners),
		admins:       stringSet(cfg.Admins),
		trusted:      stringSet(cfg.Trusted),
		grants:       make(map[string]map[string]bool),
		roles:        roles,
		roleOrigins:  make(map[string]roleOrigin, len(roles)),
		userRoles:    make(map[string]map[string]bool),
		audit:        pctx.Audit,
	}
	for name := range roles {
		p.roleOrigins[name] = roleOriginConfig
	}
	if err := p.load(pctx.Ctx); err != nil {
		return nil, err
	}
	if p.resolver != nil && pctx.Account != nil {
		p.applyIdentityAliases(pctx.Ctx, *pctx.Account)
	}
	p.rebuildAuthIndexes()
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
	actor := p.actor(c.Event(), p.subject(c.Context(), c.Event().AccountRef(), c.Event().Sender.ID))
	switch sub {
	case "grant", "revoke":
		if len(args) < 3 {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/perm " + sub + " <user> <permission>"})
		}
		perm := args[2]
		if !p.canManagePermission(actor, perm) {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "不能授予或撤销高于自身的权限。"})
		}
		target := p.targetSubject(c, user)
		var err error
		if sub == "grant" {
			err = p.Grant(c.Context(), target, perm)
		} else {
			err = p.Revoke(c.Context(), target, perm)
		}
		if err != nil {
			return err
		}
		meta := map[string]any{
			"permission": perm,
			"target":     target,
		}
		if target != user {
			meta["uid"] = user
		}
		p.auditChange(c, "permission."+sub, meta)
		return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("已%s %s 的 %s 权限。", map[string]string{"grant": "授予", "revoke": "撤销"}[sub], user, perm)})
	case "list":
		// #225：list 的 user 可选；缺省时 describe("") 列出全部授权。
		return c.Reply(event.Segment{Type: event.SegmentText, Text: p.describe(p.targetSubject(c, user))})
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
	actor := p.actor(c.Event(), p.subject(c.Context(), c.Event().AccountRef(), c.Event().Sender.ID))
	if action != "redeem" && p.rank(actor) < rankAdmin {
		return reply("权限不足：需要 admin 权限。")
	}
	private := isPrivateEvent(c.Event())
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
			"code_prefix": codePrefix(record.Code),
			"role":        record.Role,
			"ttl":         ttl.String(),
		})
		if private {
			return reply(fmt.Sprintf("已创建角色邀请码 %s（角色 %s，有效期 %s）。", record.Code, record.Role, ttl))
		}
		return reply(fmt.Sprintf("已创建角色邀请码 %s（角色 %s，有效期 %s；完整邀请码仅私聊可见）。",
			displayCode(record.Code, false), record.Role, ttl))
	case "list":
		codes, err := p.listCodes(c.Context(), actor)
		if err != nil {
			return reply("列取邀请码失败：" + err.Error())
		}
		return reply(describeCodes(codes, private))
	case "revoke":
		if len(args) < 2 {
			return reply("用法：/perm code revoke <code>")
		}
		record, err := p.revokeCode(c.Context(), actor, args[1])
		if err != nil {
			return reply("撤销邀请码失败：" + err.Error())
		}
		p.auditChange(c, "permission.code.revoke", map[string]any{
			"code_prefix": codePrefix(record.Code),
			"role":        record.Role,
		})
		return reply("已撤销角色邀请码 " + displayCode(record.Code, private) + "。")
	case "redeem":
		if len(args) < 2 {
			return reply("用法：/perm code redeem <code>")
		}
		// #598：兑换目标是跨平台主体（identity 启用时），角色分配写入共享
		// subjectStore，所有关联账号都能看到；actor 仍按原始 UID/主体最高等级
		// 判定兑换资格，避免关联后配置管理员失效。
		target := p.targetSubject(c, c.Event().Sender.ID)
		role, err := p.redeemCodeFor(c.Context(), actor, target, args[1])
		if err != nil {
			if errors.Is(err, errCodeDenied) {
				return reply(errCodeDenied.Error())
			}
			if !errors.Is(err, errCodeInvalid) {
				return reply("兑换失败，请稍后重试。")
			}
			return reply(errCodeInvalid.Error())
		}
		p.auditChange(c, "permission.code.redeem", map[string]any{
			"code_prefix": codePrefix(normalizeCode(args[1])),
			"role":        role.Name,
			"target":      target,
		})
		return reply("已兑换角色 " + role.Name + "。")
	default:
		return reply("未知 code 子命令：" + action)
	}
}

// isPrivateEvent 报告事件是否来自私聊；完整邀请码只允许在私聊回复中出现（#372）。
func isPrivateEvent(ev event.Event) bool {
	return ev.Kind == event.KindPrivateMessage || ev.Chat.IsDM
}

// handleRole 处理 /perm role 子命令。
func (p *Plugin) handleRole(c *engine.Context, args []string) error {
	if len(args) == 0 {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/perm role <list|define|delete|assign|revoke> ..."})
	}
	action := args[0]
	rest := args[1:]
	actor := p.actor(c.Event(), p.subject(c.Context(), c.Event().AccountRef(), c.Event().Sender.ID))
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
		rawTarget, roleName := rest[0], rest[1]
		target := p.targetSubject(c, rawTarget)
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
		if target != rawTarget {
			meta["uid"] = rawTarget
		}
		if role, ok := p.lookupRole(roleName); ok {
			meta["level"] = role.Level
			meta["permissions"] = role.Permissions
		}
		p.auditChange(c, "permission.role."+action, meta)
		done := map[string]string{"assign": "已授予", "revoke": "已撤销"}[action]
		return reply(fmt.Sprintf("%s %s 的角色 %s。", done, rawTarget, roleName))
	default:
		return reply("未知 role 子命令：" + action)
	}
}

func (p *Plugin) handleWhoami(c *engine.Context) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: "你的权限：" + strings.Join(p.effectiveCtx(c.Context(), c.Event()), ", ")})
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

func identityResolver(pctx *plugin.Context) identity.Resolver {
	resolver, _ := pctx.OptionalService[identity.Resolver]("identity")
	return resolver
}

// identitySubjectStore 返回租户级共享存储；identity 未启用时为 nil。
func identitySubjectStore(pctx *plugin.Context) state.Store {
	if pctx == nil || pctx.Account == nil {
		return nil
	}
	manager, ok := pctx.OptionalService[identity.Manager]("identity")
	if !ok || !manager.Enabled() {
		return nil
	}
	store, _ := manager.SharedStore(pctx.Account.Tenant)
	return store
}

// storeFor 返回用户数据应写入的存储：usr_ 主体写共享存储，平台 UID 写账号本地。
func (p *Plugin) storeFor(userID string) state.Store {
	if p.subjectStore != nil && identity.IsUserID(userID) {
		return p.subjectStore
	}
	return p.store
}

// subject 把账号内的平台 UID 解析成跨平台主体 ID（#234）。
//
// identity 未启用或该 UID 尚未关联时返回原始 UID，保持旧行为。目标解析必须
// 使用事件所属账号：同一个 UID 字符串在不同账号里是不同的人。
func (p *Plugin) subject(ctx context.Context, account identity.AccountRef, uid string) string {
	if p.resolver == nil || uid == "" {
		return uid
	}
	if id, ok := p.resolver.ResolveUser(ctx, account, uid); ok && id != "" {
		return id
	}
	return uid
}

// Subject 返回事件发送者解析后的主体 ID（identity 未启用时是原始 UID）。
func (p *Plugin) Subject(ev event.Event) string {
	return p.subject(context.Background(), ev.AccountRef(), ev.Sender.ID)
}

func (p *Plugin) targetSubject(c *engine.Context, uid string) string {
	if uid == "" {
		return ""
	}
	return p.subject(c.Context(), c.Event().AccountRef(), uid)
}

// actor 选择权限判定使用的主体：原始 UID 与解析后的主体中等级更高者。
//
// 配置里的 owners/admins/trusted 是账号级平台 UID；已关联用户可能通过主体
// 角色获得更高等级。两套键都保留，避免启用 identity 后既有管理员失效。
func (p *Plugin) actor(ev event.Event, subject string) string {
	raw := ev.Sender.ID
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.rankLocked(subject) > p.rankLocked(raw) {
		return subject
	}
	return raw
}

// applyIdentityAliases 把配置中的平台 UID 解析成主体并加入对应内置等级集合。
//
// 这样管理员在任一已关联账号发言时，配置等级仍然生效；关联关系在启动后
// 新建时，Authorize 仍会同时检查原始 UID 与主体，命令处理器拿到的 actor
// 会按实际等级选择。
func (p *Plugin) applyIdentityAliases(ctx context.Context, account identity.AccountRef) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, set := range []map[string]bool{p.owners, p.admins, p.trusted} {
		for id := range set {
			if subject, ok := p.resolver.ResolveUser(ctx, account, id); ok && subject != "" {
				set[subject] = true
			}
		}
	}
	p.rebuildBuiltinRanksLocked()
	if p.authIndex != nil {
		p.rebuildAuthIndexEntriesLocked()
	}
}

// rebuildAuthIndexes 在 setup/load 与 identity alias 合并完成后构建热路径索引。
func (p *Plugin) rebuildAuthIndexes() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rebuildBuiltinRanksLocked()
	p.authIndex = make(map[string]*authEntry)
	p.rebuildAuthIndexEntriesLocked()
}

// rebuildBuiltinRanksLocked 把三个内置身份集合合并为一次 map 查询；调用方持有 p.mu。
func (p *Plugin) rebuildBuiltinRanksLocked() {
	ranks := make(map[string]int, len(p.owners)+len(p.admins)+len(p.trusted))
	for id := range p.trusted {
		ranks[id] = rankTrusted
	}
	for id := range p.admins {
		ranks[id] = rankAdmin
	}
	for id := range p.owners {
		ranks[id] = rankOwner
	}
	p.builtinRanks = ranks
}

func (p *Plugin) rebuildAuthIndexEntriesLocked() {
	if p.authIndex == nil {
		return
	}
	p.authIndex = make(map[string]*authEntry, len(p.grants)+len(p.builtinRanks))
	for id := range p.grants {
		p.refreshAuthEntryLocked(id)
	}
	for id := range p.builtinRanks {
		p.refreshAuthEntryLocked(id)
	}
}

func isWildcardGrant(permission string) bool {
	return len(permission) > 0 && permission[len(permission)-1] == '*'
}

// refreshAuthEntryLocked 重新生成某用户的热路径快照；调用方持有 p.mu。
func (p *Plugin) refreshAuthEntryLocked(userID string) {
	if p.authIndex == nil {
		return
	}
	grants := p.grants[userID]
	rank := 0
	if len(p.builtinRanks) > 0 {
		rank = p.builtinRanks[userID]
	}
	if rank == 0 && len(grants) == 0 {
		delete(p.authIndex, userID)
		return
	}
	entry := &authEntry{rank: rank}
	for perm := range grants {
		if isWildcardGrant(perm) {
			entry.wildcards = append(entry.wildcards, perm)
		} else {
			entry.exact = append(entry.exact, perm)
		}
	}
	sort.Strings(entry.exact)
	sort.Strings(entry.wildcards)
	p.authIndex[userID] = entry
}

// visibleIDs 返回权限查询需要检查的键：原始 UID 与解析后的主体。
func (p *Plugin) visibleIDs(raw, subject string) []string {
	if subject == "" || subject == raw {
		return []string{raw}
	}
	return []string{raw, subject}
}

func (p *Plugin) rankLockedIDs(ids []string) int {
	rank := 0
	for _, id := range ids {
		if r := p.rankLocked(id); r > rank {
			rank = r
		}
	}
	return rank
}

// syncSubject 从租户共享存储刷新主体的授权与角色分配（#234、#598）。
//
// 同一租户的多个账号实例各有内存缓存；共享存储是主体数据的权威副本。
// 授权/角色写操作（Grant/Revoke/AssignRole/RevokeRole 及删除角色清理）使用
// 共享权威读改写 + CAS 冲突重试，并在持久化成功后才更新本地缓存（#686）；
// 同步/写操作共用 persistMu，避免本实例并发操作以旧快照覆盖新写入。
// 共享存储读失败时 fail closed：清掉本账号共享缓存，避免继续授予可能已撤销
// 的权限；角色定义本身在 refreshRolesForIDs/loadSharedRole 中按需刷新。
func (p *Plugin) syncSubject(ctx context.Context, subject string) {
	if p.subjectStore == nil || !identity.IsUserID(subject) {
		return
	}
	defer p.lockPersist()()

	raw, err := p.subjectStore.Get(ctx, namespace, "user:"+subject)
	switch {
	case err == nil:
		var perms []string
		if jsonx.Unmarshal(raw, &perms) == nil {
			set := make(map[string]bool, len(perms))
			for _, perm := range perms {
				if perm != "" {
					set[perm] = true
				}
			}
			p.mu.Lock()
			if p.grants == nil {
				p.grants = make(map[string]map[string]bool)
			}
			p.grants[subject] = set
			p.refreshAuthEntryLocked(subject)
			p.mu.Unlock()
		} else {
			p.mu.Lock()
			delete(p.grants, subject)
			p.refreshAuthEntryLocked(subject)
			p.mu.Unlock()
		}
	case errors.Is(err, state.ErrNotFound):
		p.mu.Lock()
		delete(p.grants, subject)
		p.refreshAuthEntryLocked(subject)
		p.mu.Unlock()
	default:
		// 共享存储错误 fail closed，不保留旧授权缓存。
		p.mu.Lock()
		delete(p.grants, subject)
		p.refreshAuthEntryLocked(subject)
		p.mu.Unlock()
	}

	raw, err = p.subjectStore.Get(ctx, namespace, rolesKeyPrefix+subject)
	switch {
	case err == nil:
		var names []string
		if jsonx.Unmarshal(raw, &names) == nil {
			set := make(map[string]bool, len(names))
			for _, name := range names {
				if name != "" {
					set[name] = true
				}
			}
			p.mu.Lock()
			if p.userRoles == nil {
				p.userRoles = make(map[string]map[string]bool)
			}
			if len(set) == 0 {
				delete(p.userRoles, subject)
			} else {
				p.userRoles[subject] = set
			}
			p.mu.Unlock()
		} else {
			p.mu.Lock()
			delete(p.userRoles, subject)
			p.mu.Unlock()
		}
	case errors.Is(err, state.ErrNotFound):
		p.mu.Lock()
		delete(p.userRoles, subject)
		p.mu.Unlock()
	default:
		// 共享存储错误 fail closed，不保留旧的角色分配缓存。
		p.mu.Lock()
		delete(p.userRoles, subject)
		p.mu.Unlock()
	}
}

// refreshRolesForIDs 从租户共享存储刷新这些用户/主体当前已分配角色的定义（#598）。
//
// 每次授权都读取已分配自定义角色的租户定义（“always reading tenant definition”
// 方案）：角色定义数量有界，换取关联账号间降级/删除立即生效、不会因旧缓存继续
// 授予已撤销权限。仅刷新非 config 角色（#687）：config 角色始终优先，共享记录
// 不会覆盖或删除它；共享-only 角色按来源覆盖/移除。
func (p *Plugin) refreshRolesForIDs(ctx context.Context, ids []string) {
	if p.subjectStore == nil {
		return
	}
	defer p.lockPersist()()
	names := make(map[string]bool)
	p.mu.RLock()
	for _, id := range ids {
		for name := range p.userRoles[id] {
			if name != "" && !isBuiltinRole(name) {
				names[name] = true
			}
		}
	}
	p.mu.RUnlock()
	for name := range names {
		p.loadSharedRole(ctx, name)
	}
}

// refreshRole 刷新单个角色定义（共享存储启用时）；供非热路径角色查询/管理使用。
func (p *Plugin) refreshRole(ctx context.Context, name string) {
	if p.subjectStore == nil || name == "" || isBuiltinRole(name) {
		return
	}
	defer p.lockPersist()()
	p.loadSharedRole(ctx, name)
}

// refreshAllKnownRoles 刷新当前已知自定义角色的共享定义（ListRoles 使用）。
func (p *Plugin) refreshAllKnownRoles(ctx context.Context) {
	if p.subjectStore == nil {
		return
	}
	defer p.lockPersist()()
	names := make(map[string]bool)
	p.mu.RLock()
	for name := range p.roles {
		if !isBuiltinRole(name) {
			names[name] = true
		}
	}
	for name := range p.roleOrigins {
		if !isBuiltinRole(name) {
			names[name] = true
		}
	}
	p.mu.RUnlock()
	for name := range names {
		p.loadSharedRole(ctx, name)
	}
}

// loadSharedRole 读取并应用共享角色定义；调用方必须持有 persistMu。
//
// 角色来源优先级（#687）：config > shared > local（仅当共享记录缺失时保留）。
// config 角色在共享读取前直接跳过，任何共享记录（陈旧、缺失、损坏或读取失败）
// 都不能覆盖或删除它。共享记录存在且有效时覆盖非 config 缓存并标记为 shared；
// 被删除或读取失败时只移除 shared 来源缓存；记录损坏时对非 config 缓存 fail
// closed。仅配置/本地定义的角色的缺失保护见 invalidateSharedRole。
func (p *Plugin) loadSharedRole(ctx context.Context, name string) {
	if p.subjectStore == nil || name == "" || isBuiltinRole(name) {
		return
	}
	p.mu.RLock()
	origin := p.roleOriginLocked(name)
	p.mu.RUnlock()
	if origin == roleOriginConfig {
		return
	}
	raw, err := p.subjectStore.Get(ctx, namespace, roleKeyPrefix+name)
	switch {
	case err == nil:
		var role Role
		if jsonx.Unmarshal(raw, &role) != nil {
			p.invalidateSharedRole(name, true)
			return
		}
		role.Name = name
		role = normalizeRole(role)
		if validateRole(role) != nil {
			p.invalidateSharedRole(name, true)
			return
		}
		p.mu.Lock()
		if p.roleOriginLocked(name) == roleOriginConfig {
			p.mu.Unlock()
			return
		}
		if p.roles == nil {
			p.roles = make(map[string]Role)
		}
		if p.roleOrigins == nil {
			p.roleOrigins = make(map[string]roleOrigin)
		}
		p.roles[name] = role
		p.roleOrigins[name] = roleOriginShared
		p.mu.Unlock()
	case errors.Is(err, state.ErrNotFound):
		p.invalidateSharedRole(name, false)
	default:
		// 共享存储错误：不继续使用可能已被降级/删除的共享定义缓存。
		p.invalidateSharedRole(name, false)
	}
}

// invalidateSharedRole 移除共享定义缓存；force=true 用于损坏共享记录 fail closed。
//
// config 来源角色永远不受影响（#687）；非 force 时只删除 shared 来源角色，
// 保留仅本地/配置定义；force 时删除非 config 缓存以避免继续使用陈旧权限。
func (p *Plugin) invalidateSharedRole(name string, force bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	origin := p.roleOriginLocked(name)
	if origin == 0 || origin == roleOriginConfig {
		return
	}
	if !force && origin != roleOriginShared {
		return
	}
	delete(p.roles, name)
	delete(p.roleOrigins, name)
}

func (p *Plugin) allowsRolesLocked(id, required string) bool {
	if len(p.userRoles) == 0 {
		return false
	}
	for roleName := range p.userRoles[id] {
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
	return false
}

// allowsOneLocked 判断单个用户/主体键的直接授权或角色权限是否覆盖 required；
// 调用方持有 p.mu。用于直接构造 Plugin（authIndex 未构建）的兼容路径。
func (p *Plugin) allowsOneLocked(id, required string) bool {
	grants := p.grants[id]
	if len(grants) > 0 {
		if grants[required] || grants["*"] {
			return true
		}
		for have := range grants {
			if isWildcardGrant(have) && permissionAllows(have, required) {
				return true
			}
		}
	}
	return p.allowsRolesLocked(id, required)
}

func (p *Plugin) allowsOneResolvedLocked(id string, entry *authEntry, required string) bool {
	if p.authIndex == nil {
		return p.allowsOneLocked(id, required)
	}
	if entry != nil {
		for _, have := range entry.exact {
			if have == required {
				return true
			}
		}
		for _, have := range entry.wildcards {
			if permissionAllows(have, required) {
				return true
			}
		}
	}
	return p.allowsRolesLocked(id, required)
}

func (p *Plugin) rankWithEntryLocked(id string, entry *authEntry) int {
	if p.authIndex == nil {
		return p.rankLocked(id)
	}
	rank := 0
	if entry != nil {
		rank = entry.rank
	}
	if len(p.userRoles) > 0 {
		for name := range p.userRoles[id] {
			if role, ok := p.roleLocked(name); ok && role.Level > rank {
				rank = role.Level
			}
		}
	}
	return rank
}

// authorizeLocked 在已持有 p.mu 读锁时执行等级/权限判定。
func (p *Plugin) authorizeLocked(primaryID, secondaryID string, groupRole event.GroupRole, permissions []string) bool {
	var primaryEntry, secondaryEntry *authEntry
	rank := 0
	if p.authIndex != nil {
		primaryEntry = p.authIndex[primaryID]
		rank = p.rankWithEntryLocked(primaryID, primaryEntry)
		if secondaryID != "" && secondaryID != primaryID {
			secondaryEntry = p.authIndex[secondaryID]
			if r := p.rankWithEntryLocked(secondaryID, secondaryEntry); r > rank {
				rank = r
			}
		}
	} else {
		rank = p.rankLocked(primaryID)
		if secondaryID != "" && secondaryID != primaryID {
			if r := p.rankLocked(secondaryID); r > rank {
				rank = r
			}
		}
	}
	// #217：群角色只授予当前会话的 chat-admin，不再改写账号级 rank。
	chatAdmin := groupRole == event.GroupRoleOwner || groupRole == event.GroupRoleAdmin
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
		if p.allowsOneResolvedLocked(primaryID, primaryEntry, required) {
			return true
		}
		if secondaryID != "" && secondaryID != primaryID &&
			p.allowsOneResolvedLocked(secondaryID, secondaryEntry, required) {
			return true
		}
	}
	return false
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
//
// #234：identity 启用时同时检查原始 UID 与解析后的主体；未关联或未启用
// 时两者相同，行为与旧版本一致。
func (p *Plugin) Authorize(ctx context.Context, ev event.Event, permissions ...string) bool {
	if len(permissions) == 0 {
		return true
	}
	if ev.Sender.IsSelf {
		return false
	}
	user := ev.Sender.ID
	secondary := ""
	// 未启用 identity/shared-subject 时跳过 subject 解析与共享刷新钩子，
	// 避免默认部署在每次鉴权时支付无操作调用开销。
	if p.resolver != nil || p.subjectStore != nil {
		subject := p.subject(ctx, ev.AccountRef(), user)
		p.syncSubject(ctx, subject)
		ids := p.visibleIDs(user, subject)
		p.refreshRolesForIDs(ctx, ids)
		if subject != "" && subject != user {
			secondary = subject
		}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	// rank 由配置的内置身份与已分配角色的最高等级共同决定；
	// 角色权限在下面按角色索引直接匹配，不在热路径重建 effective 集合。
	return p.authorizeLocked(user, secondary, ev.Sender.GroupRole, permissions)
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
	return p.effectiveCtx(context.Background(), ev)
}

func (p *Plugin) effectiveCtx(ctx context.Context, ev event.Event) []string {
	user := ev.Sender.ID
	subject := p.subject(ctx, ev.AccountRef(), user)
	p.syncSubject(ctx, subject)
	ids := p.visibleIDs(user, subject)
	p.refreshRolesForIDs(ctx, ids)
	p.mu.RLock()
	defer p.mu.RUnlock()
	set := make(map[string]bool)
	add := func(perm string) { set[perm] = true }
	switch rank := p.rankLockedIDs(ids); {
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
	for _, id := range ids {
		for perm := range p.grants[id] {
			add(perm)
		}
		for roleName := range p.userRoles[id] {
			role, ok := p.roleLocked(roleName)
			if !ok {
				continue
			}
			for _, perm := range role.Permissions {
				add(perm)
			}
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
	if before, ok := strings.CutSuffix(have, ":*"); ok {
		base := before
		return required == base || strings.HasPrefix(required, base+":")
	}
	return false
}

// lockPersist 获取持久化串行化锁；默认使用 persistMu，测试可注入 persistGate。
func (p *Plugin) lockPersist() func() {
	if p.persistGate != nil {
		p.persistGate <- struct{}{}
		return func() { <-p.persistGate }
	}
	p.persistMu.Lock()
	return p.persistMu.Unlock
}

// Grant 给用户授予权限并持久化。
//
// #265：persistMu 覆盖“改内存 + 快照 + Put”，保证并发 Grant/Revoke 以同一
// 顺序应用；持久化失败时回滚内存，调用方能得到明确错误而不是内存/磁盘分叉。
// #686：usr_ 主体先读取租户共享权威集合，合并目标权限后 CAS 写回（冲突重试），
// 成功后才更新本地缓存；不能用本账号可能陈旧的快照覆盖其他账号的授权。
func (p *Plugin) Grant(ctx context.Context, userID, permission string) error {
	permission = strings.TrimSpace(permission)
	if permission == "" {
		return fmt.Errorf("permission: empty permission")
	}
	defer p.lockPersist()()

	if p.isSharedSubject(userID) {
		err := p.mutateSharedSet(ctx, "user:"+userID, func(set map[string]bool) bool {
			if set[permission] {
				return false
			}
			set[permission] = true
			return true
		}, func(set map[string]bool) { p.applySharedGrants(userID, set) })
		if err != nil {
			return fmt.Errorf("permission: persist grant %q for %q: %w", permission, userID, err)
		}
		return nil
	}

	p.mu.Lock()
	if p.grants == nil {
		p.grants = make(map[string]map[string]bool)
	}
	if p.grants[userID] == nil {
		p.grants[userID] = make(map[string]bool)
	}
	_, existed := p.grants[userID][permission]
	p.grants[userID][permission] = true
	p.refreshAuthEntryLocked(userID)
	raw, err := marshalGrantsLocked(p.grants[userID])
	p.mu.Unlock()
	if err != nil {
		p.restoreGrant(userID, permission, existed)
		return err
	}
	persist := p.storeFor(userID)
	if err := persist.Put(ctx, namespace, "user:"+userID, raw); err != nil {
		p.restoreGrant(userID, permission, existed)
		return fmt.Errorf("permission: persist grant %q for %q: %w", permission, userID, err)
	}
	return nil
}

// Revoke 撤销权限并持久化（#265：与 Grant 共用 persistMu，撤销结果不会被
// 并发写入的旧快照覆盖）。
//
// #686：usr_ 主体在共享权威集合上移除目标权限并 CAS 写回；只有权威集合确实
// 为空时才条件删除 key，不会因本账号陈旧缓存为空而删除其他账号的授权。
func (p *Plugin) Revoke(ctx context.Context, userID, permission string) error {
	permission = strings.TrimSpace(permission)
	if permission == "" {
		return fmt.Errorf("permission: empty permission")
	}
	defer p.lockPersist()()

	if p.isSharedSubject(userID) {
		err := p.mutateSharedSet(ctx, "user:"+userID, func(set map[string]bool) bool {
			if !set[permission] {
				return false
			}
			delete(set, permission)
			return true
		}, func(set map[string]bool) { p.applySharedGrants(userID, set) })
		if err != nil {
			return fmt.Errorf("permission: persist revoke %q for %q: %w", permission, userID, err)
		}
		return nil
	}

	p.mu.Lock()
	_, existed := p.grants[userID][permission]
	if p.grants[userID] != nil {
		delete(p.grants[userID], permission)
	}
	p.refreshAuthEntryLocked(userID)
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
	persist := p.storeFor(userID)
	if empty {
		persistErr = persist.Delete(ctx, namespace, "user:"+userID)
		if errors.Is(persistErr, state.ErrNotFound) {
			persistErr = nil
		}
	} else {
		persistErr = persist.Put(ctx, namespace, "user:"+userID, raw)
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
			p.refreshAuthEntryLocked(userID)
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
	p.refreshAuthEntryLocked(userID)
}

// Has 判断用户是否被显式授权。
func (p *Plugin) Has(userID, permission string) bool {
	if identity.IsUserID(userID) {
		p.syncSubject(context.Background(), userID)
	}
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
		p.refreshAuthEntryLocked(user)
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
	if p.roleOrigins == nil {
		p.roleOrigins = make(map[string]roleOrigin)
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
			// 配置角色优先（#687），持久化副本不覆盖。
			continue
		}
		p.roles[name] = role
		p.roleOrigins[name] = roleOriginLocal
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
	if p.subjectStore != nil {
		return p.loadShared(ctx)
	}
	return nil
}

// loadShared 把租户级共享存储中的主体授权/角色分配并入内存（#234）。
func (p *Plugin) loadShared(ctx context.Context) error {
	items, err := p.subjectStore.List(ctx, namespace, "user:", 0)
	if err != nil {
		return fmt.Errorf("permission: load shared grants: %w", err)
	}
	if p.grants == nil {
		p.grants = make(map[string]map[string]bool)
	}
	for _, item := range items {
		user := strings.TrimPrefix(item.Key, "user:")
		if !identity.IsUserID(user) {
			continue
		}
		var perms []string
		if jsonx.Unmarshal(item.Value, &perms) != nil {
			continue
		}
		set := make(map[string]bool, len(perms))
		for _, perm := range perms {
			if perm != "" {
				set[perm] = true
			}
		}
		p.grants[user] = set
		p.refreshAuthEntryLocked(user)
	}
	roleItems, err := p.subjectStore.List(ctx, namespace, roleKeyPrefix, 0)
	if err != nil {
		return fmt.Errorf("permission: load shared roles: %w", err)
	}
	if p.roleOrigins == nil {
		p.roleOrigins = make(map[string]roleOrigin)
	}
	for _, item := range roleItems {
		name := strings.TrimPrefix(item.Key, roleKeyPrefix)
		if name == "" {
			continue
		}
		if p.roleOriginLocked(name) == roleOriginConfig {
			// 配置角色优先于共享定义（#687）：冲突共享记录被忽略，保持 config 来源。
			continue
		}
		var role Role
		rawValid := true
		if jsonx.Unmarshal(item.Value, &role) != nil {
			rawValid = false
		} else {
			role.Name = name
			role = normalizeRole(role)
			if validateRole(role) != nil {
				rawValid = false
			}
		}
		if !rawValid {
			// 损坏共享记录 fail closed，但不删除配置角色。
			p.invalidateSharedRole(name, true)
			continue
		}
		if p.roles == nil {
			p.roles = make(map[string]Role)
		}
		p.roles[name] = role
		p.roleOrigins[name] = roleOriginShared
	}
	assignmentItems, err := p.subjectStore.List(ctx, namespace, rolesKeyPrefix, 0)
	if err != nil {
		return fmt.Errorf("permission: load shared role assignments: %w", err)
	}
	if p.userRoles == nil {
		p.userRoles = make(map[string]map[string]bool)
	}
	for _, item := range assignmentItems {
		user := strings.TrimPrefix(item.Key, rolesKeyPrefix)
		if !identity.IsUserID(user) {
			continue
		}
		var names []string
		if jsonx.Unmarshal(item.Value, &names) != nil {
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
