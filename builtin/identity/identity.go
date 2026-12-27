// Package identity 实现 /link 跨平台身份关联命令（#234）。
//
// 身份图本体在 framework identity 包中，是节点级、按租户隔离的服务；
// 本插件只处理聊天侧的显式关联流程：
//
//   - /link                 在当前账号私聊签发一次性关联码（10 分钟，单次使用）
//   - /link redeem <code>   在另一个账号私聊兑换，显式建立关联
//   - /link list            查看自己（或管理员指定主体）的关联
//   - /link unlink [账号]    解除当前身份或某个账号的关联
//   - /link erase confirm   删除自己的全部身份图关联
//   - /link bind <A> <B>    管理员显式合并两个主体
//
// 不按昵称/头像自动关联；两个身份已分别属于不同主体时，兑换关联码会返回
// 冲突并要求管理员先执行 bind。所有关联变更写入 Context.Audit。
package identity

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	coreidentity "github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const defaultCodeTTL = 10 * time.Minute

// Config 是 plugins.identity 的类型化配置，同时作为 ConfigSchema 的唯一来源。
type Config struct {
	CodeTTL time.Duration `yaml:"code_ttl" plugin:"default=10m;description=一次性关联码有效期"`
}

// Plugin 是 /link 命令插件。
type Plugin struct {
	engine  *engine.Engine
	account coreidentity.AccountRef
	manager coreidentity.Manager
	ttl     time.Duration
	audit   func(plugin.AuditRecord)
}

// New 返回 identity 插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "identity",
			Version:     "2.0.0",
			Description: "跨平台身份关联（/link、一次性关联码、管理员 bind/unlink）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup:        setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	cfg, err := plugin.DecodeConfig[Config](pctx.Config)
	if err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}
	p := &Plugin{ttl: defaultCodeTTL, audit: pctx.Audit}
	if pctx.Account != nil {
		p.account = *pctx.Account
	}
	if cfg.CodeTTL > 0 {
		p.ttl = cfg.CodeTTL
	}
	manager, _ := plugin.OptionalService[coreidentity.Manager](pctx, "identity")
	if manager == nil || !manager.Enabled() || coreidentity.ValidateTenant(p.account.Tenant) != nil {
		// identity.enabled=false：/link 不注册，保持账号级默认行为。
		return p, nil
	}
	if pctx.Engine == nil {
		return nil, fmt.Errorf("identity: engine is required")
	}
	p.manager = manager
	p.engine = pctx.Engine
	p.register()
	return p, nil
}

func (p *Plugin) register() {
	public := command.Definition{
		Name:     "link",
		Usage:    "/link [create|redeem|list|unlink|erase] ...",
		Summary:  "关联跨平台身份（opt-in）",
		Category: "管理",
		Subcommands: []command.Subcommand{
			{Name: "create", Usage: "/link", Summary: "生成一次性关联码"},
			{Name: "redeem", Usage: "/link redeem <code>", Summary: "兑换关联码，关联当前身份"},
			{Name: "list", Usage: "/link list", Summary: "查看自己的关联"},
			{Name: "unlink", Usage: "/link unlink [账号]", Summary: "解除当前身份或指定账号的关联"},
			{Name: "erase", Usage: "/link erase confirm", Summary: "删除自己的全部身份图关联"},
		},
		Examples: []string{
			"/link",
			"/link redeem ABCD234567",
			"/link erase confirm",
		},
	}
	admin := public
	admin.Hidden = true
	admin.Permissions = []string{"admin"}
	admin.Usage = "/link <bind|unlink|list|erase> <userID> ..."
	admin.Subcommands = []command.Subcommand{
		{Name: "bind", Usage: "/link bind <userA> <userB>", Summary: "显式合并两个主体"},
		{Name: "unlink", Usage: "/link unlink <userID> [账号]", Summary: "解除主体的关联"},
		{Name: "list", Usage: "/link list <userID>", Summary: "查看指定主体的关联"},
		{Name: "erase", Usage: "/link erase <userID> confirm", Summary: "删除主体的全部关联"},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		p.engine.OnDefinition(kind, public, isPublicCommand).
			ID("identity/link/public/" + string(kind)).
			Block().
			Handle(p.handlePublic)
		p.engine.OnDefinition(kind, admin, isAdminCommand).
			ID("identity/link/admin/" + string(kind)).
			Block().
			OnDenied(denyAdmin).
			Handle(p.handleAdmin)
	}
}

// isAdminCommand 判断是否应走管理员 matcher。
//
// 管理员命令用 usr_ 前缀区分主体 ID 与账号名；这样 /link unlink <账号> 仍是
// 普通用户可用的自助解除，而 /link unlink usr_... 需要 admin。
func isAdminCommand(c *engine.Context) bool {
	args := c.Args()
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "bind":
		return true
	case "unlink", "list", "erase":
		return len(args) >= 2 && coreidentity.IsUserID(args[1])
	default:
		return false
	}
}

func isPublicCommand(c *engine.Context) bool { return !isAdminCommand(c) }

func denyAdmin(c *engine.Context) error {
	return reply(c, "权限不足：需要 admin 权限。")
}

func reply(c *engine.Context, text string) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}

func (p *Plugin) graph() coreidentity.Graph {
	if p.manager == nil {
		return coreidentity.Disabled().Graph(p.account.Tenant)
	}
	return p.manager.Graph(p.account.Tenant)
}

func (p *Plugin) selfLink(c *engine.Context) coreidentity.Link {
	ev := c.Event()
	return coreidentity.Link{
		Platform: p.account.Platform,
		Account:  p.account.Account,
		UID:      ev.Sender.ID,
		LinkedBy: ev.Sender.ID,
	}
}

// selfUser 返回当前事件发送者对应的主体；未关联时 ok=false。
func (p *Plugin) selfUser(c *engine.Context) (coreidentity.User, bool, error) {
	link := p.selfLink(c)
	user, ok, err := p.graph().Resolve(c.Context(), p.account.Tenant, link.Platform, link.Account, link.UID)
	return user, ok, err
}

func (p *Plugin) handlePublic(c *engine.Context) error {
	args := c.Args()
	sub := "create"
	if len(args) > 0 {
		sub = strings.ToLower(args[0])
	}
	switch sub {
	case "create":
		return p.createCode(c)
	case "redeem":
		return p.redeemCode(c, args[1:])
	case "list":
		if len(args) > 1 {
			return reply(c, "用法：/link list")
		}
		return p.listSelf(c)
	case "unlink":
		return p.unlinkSelf(c, args[1:])
	case "erase":
		return p.eraseSelf(c, args[1:])
	default:
		return reply(c, "未知子命令："+sub+"。用法：/link [create|redeem|list|unlink|erase] ...")
	}
}

// isPrivateChat 报告事件是否来自私聊/DM 会话。
//
// 关联码是 bearer 凭据：只要在群聊/频道中生成或兑换，消息本身就会对所有成员
// 可见。因此默认拒绝非私聊会话，而不是依赖消息可见性（#379）。
func isPrivateChat(ev event.Event) bool {
	if ev.Chat.IsGroup {
		return false
	}
	return ev.Kind == event.KindPrivateMessage || ev.Chat.IsDM
}

func (p *Plugin) createCode(c *engine.Context) error {
	if !isPrivateChat(c.Event()) {
		return reply(c, "关联码只能在私聊中生成：群聊消息对所有成员可见，会泄露一次性关联码。请在与机器人的私聊中发送 /link。")
	}
	link := p.selfLink(c)
	if link.UID == "" {
		return reply(c, "无法识别当前账号的用户 ID。")
	}
	code, err := p.graph().CreateLinkCode(c.Context(), p.account.Tenant, link, link.UID, p.ttl)
	if err != nil {
		return reply(c, "生成关联码失败："+err.Error())
	}
	return reply(c, fmt.Sprintf("关联码：%s（%s 内有效，仅可使用一次）。\n在另一个账号发送 /link redeem %s 完成关联。",
		code.Code, p.ttl, code.Code))
}

func (p *Plugin) redeemCode(c *engine.Context, args []string) error {
	if len(args) < 1 {
		return reply(c, "用法：/link redeem <code>")
	}
	if !isPrivateChat(c.Event()) {
		return reply(c, "关联码只能在私聊中兑换：群聊消息会暴露关联码。请在另一个账号的私聊中发送 /link redeem <code>。")
	}
	link := p.selfLink(c)
	if link.UID == "" {
		return reply(c, "无法识别当前账号的用户 ID。")
	}
	user, err := p.graph().RedeemLinkCode(c.Context(), p.account.Tenant, link, args[0])
	switch {
	case errors.Is(err, coreidentity.ErrLinkConflict):
		return reply(c, "关联冲突：两个身份已分别属于不同主体。出于隐私保护不会自动合并；请管理员执行 /link bind <userA> <userB> 后重试。")
	case errors.Is(err, coreidentity.ErrInvalidCode):
		return reply(c, "关联码无效或已过期。")
	case errors.Is(err, coreidentity.ErrSelfLink):
		return reply(c, "不能把当前身份关联到它自己。")
	case err != nil:
		return reply(c, "兑换失败："+err.Error())
	}
	p.auditEvent(c, "identity.link", map[string]any{
		"user":     user.ID,
		"platform": link.Platform,
		"account":  link.Account,
		"uid":      link.UID,
		"links":    len(user.Links),
	})
	return reply(c, fmt.Sprintf("已关联到主体 %s（共 %d 个身份）。", user.ID, len(user.Links)))
}

func (p *Plugin) listSelf(c *engine.Context) error {
	user, ok, err := p.selfUser(c)
	if err != nil {
		return reply(c, "读取身份图失败："+err.Error())
	}
	if !ok {
		return reply(c, "当前账号尚未关联任何跨平台身份。发送 /link 生成关联码。")
	}
	return reply(c, formatUser(user))
}

func (p *Plugin) unlinkSelf(c *engine.Context, args []string) error {
	user, ok, err := p.selfUser(c)
	if err != nil {
		return reply(c, "读取身份图失败："+err.Error())
	}
	if !ok {
		return reply(c, "当前账号尚未关联任何跨平台身份。")
	}
	account := ""
	if len(args) > 0 && !strings.EqualFold(args[0], "me") {
		account = args[0]
	}
	targets := make([]coreidentity.Link, 0, len(user.Links))
	if account == "" {
		current := p.selfLink(c)
		for _, link := range user.Links {
			if link.SameIdentity(current) {
				targets = append(targets, link)
			}
		}
		if len(targets) == 0 {
			return reply(c, "当前账号的身份不在该主体中。")
		}
	} else {
		for _, link := range user.Links {
			if link.Account == account {
				targets = append(targets, link)
			}
		}
		if len(targets) == 0 {
			return reply(c, "没有找到账号 "+account+" 的关联。")
		}
	}
	if err := p.unlinkLinks(c, user.ID, targets); err != nil {
		return reply(c, "解除关联失败："+err.Error())
	}
	return reply(c, "已解除关联；平台本地权限、警告与消息记录不受影响。")
}

func (p *Plugin) eraseSelf(c *engine.Context, args []string) error {
	if len(args) == 0 || !strings.EqualFold(args[0], "confirm") {
		return reply(c, "此操作会删除你的全部跨平台关联（平台本地权限/警告不受影响）。确认请发送 /link erase confirm。")
	}
	user, ok, err := p.selfUser(c)
	if err != nil {
		return reply(c, "读取身份图失败："+err.Error())
	}
	if !ok {
		return reply(c, "当前账号尚未关联任何跨平台身份。")
	}
	if err := p.graph().Erase(c.Context(), p.account.Tenant, user.ID); err != nil {
		return reply(c, "删除关联失败："+err.Error())
	}
	p.auditEvent(c, "identity.erase", map[string]any{"user": user.ID, "links": len(user.Links)})
	return reply(c, "已删除全部身份图关联；平台本地权限、警告与消息记录不受影响。")
}

func (p *Plugin) handleAdmin(c *engine.Context) error {
	args := c.Args()
	if len(args) < 2 {
		return reply(c, "用法：/link <bind|unlink|list|erase> <userID> ...")
	}
	sub := strings.ToLower(args[0])
	switch sub {
	case "bind":
		return p.adminBind(c, args[1:])
	case "unlink":
		return p.adminUnlink(c, args[1:])
	case "list":
		return p.adminList(c, args[1:])
	case "erase":
		return p.adminErase(c, args[1:])
	default:
		return reply(c, "未知管理子命令："+sub)
	}
}

func (p *Plugin) adminBind(c *engine.Context, args []string) error {
	if len(args) < 2 || !coreidentity.IsUserID(args[0]) || !coreidentity.IsUserID(args[1]) {
		return reply(c, "用法：/link bind <userA> <userB>（两个参数都必须是 usr_ 主体 ID）。")
	}
	target, source := args[0], args[1]
	user, err := p.graph().Bind(c.Context(), p.account.Tenant, target, source)
	if err != nil {
		return reply(c, "合并身份失败："+err.Error())
	}
	p.auditEvent(c, "identity.bind", map[string]any{
		"target": target,
		"source": source,
		"links":  len(user.Links),
	})
	return reply(c, fmt.Sprintf("已将 %s 合并到 %s（当前 %d 个身份）。", source, target, len(user.Links)))
}

func (p *Plugin) adminUnlink(c *engine.Context, args []string) error {
	userID := args[0]
	if !coreidentity.IsUserID(userID) {
		return reply(c, "管理员 unlink 需要 usr_ 主体 ID。")
	}
	user, ok, err := p.graph().Get(c.Context(), p.account.Tenant, userID)
	if err != nil {
		return reply(c, "读取身份图失败："+err.Error())
	}
	if !ok {
		return reply(c, "主体不存在："+userID)
	}
	account := ""
	if len(args) > 1 {
		account = args[1]
	}
	targets := make([]coreidentity.Link, 0, len(user.Links))
	for _, link := range user.Links {
		if account == "" || link.Account == account {
			targets = append(targets, link)
		}
	}
	if len(targets) == 0 {
		return reply(c, "没有找到匹配的关联。")
	}
	if err := p.unlinkLinks(c, user.ID, targets); err != nil {
		return reply(c, "解除关联失败："+err.Error())
	}
	return reply(c, fmt.Sprintf("已解除 %s 的 %d 个关联。", userID, len(targets)))
}

func (p *Plugin) adminList(c *engine.Context, args []string) error {
	userID := args[0]
	if !coreidentity.IsUserID(userID) {
		return reply(c, "管理员 list 需要 usr_ 主体 ID。")
	}
	user, ok, err := p.graph().Get(c.Context(), p.account.Tenant, userID)
	if err != nil {
		return reply(c, "读取身份图失败："+err.Error())
	}
	if !ok {
		return reply(c, "主体不存在："+userID)
	}
	return reply(c, formatUser(user))
}

func (p *Plugin) adminErase(c *engine.Context, args []string) error {
	if len(args) < 2 || !coreidentity.IsUserID(args[0]) || !strings.EqualFold(args[1], "confirm") {
		return reply(c, "用法：/link erase <userID> confirm")
	}
	userID := args[0]
	user, ok, err := p.graph().Get(c.Context(), p.account.Tenant, userID)
	if err != nil {
		return reply(c, "读取身份图失败："+err.Error())
	}
	if !ok {
		return reply(c, "主体不存在："+userID)
	}
	if err := p.graph().Erase(c.Context(), p.account.Tenant, userID); err != nil {
		return reply(c, "删除关联失败："+err.Error())
	}
	p.auditEvent(c, "identity.erase", map[string]any{"user": userID, "links": len(user.Links)})
	return reply(c, "已删除主体 "+userID+" 的全部身份图关联；平台本地状态不受影响。")
}

func (p *Plugin) unlinkLinks(c *engine.Context, userID string, links []coreidentity.Link) error {
	for _, link := range links {
		if _, err := p.graph().Unlink(c.Context(), p.account.Tenant, userID, link); err != nil && !errors.Is(err, coreidentity.ErrLinkNotFound) {
			return err
		}
		p.auditEvent(c, "identity.unlink", map[string]any{
			"user":     userID,
			"platform": link.Platform,
			"account":  link.Account,
			"uid":      link.UID,
		})
	}
	return nil
}

func formatUser(user coreidentity.User) string {
	var b strings.Builder
	fmt.Fprintf(&b, "主体 %s（创建于 %s，共 %d 个身份）", user.ID, user.CreatedAt.Local().Format("2006-01-02 15:04"), len(user.Links))
	for _, link := range user.Links {
		fmt.Fprintf(&b, "\n- %s/%s/%s", link.Platform, link.Account, link.UID)
	}
	return b.String()
}

// redactAuditContent 在审计正文中遮蔽 /link redeem 的一次性关联码。
// 关联码是 bearer 凭据，审计记录不得保存完整明文（#234/#379）。
func redactAuditContent(content string) string {
	fields := strings.Fields(strings.TrimSpace(content))
	if len(fields) >= 3 && strings.EqualFold(fields[0], "/link") && strings.EqualFold(fields[1], "redeem") {
		fields[2] = "<redacted>"
		return strings.Join(fields, " ")
	}
	return strings.TrimSpace(content)
}

func (p *Plugin) auditEvent(c *engine.Context, action string, meta map[string]any) {
	if p.audit == nil {
		return
	}
	ev := c.Event()
	p.audit(plugin.AuditRecord{
		Time:    time.Now().UTC(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  action,
		Content: redactAuditContent(event.Content(ev)),
		Account: ev.AccountRef().Key(),
		Meta:    meta,
	})
}
