package permission

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// 角色邀请码（v1 /code 的对等实现）。
//
// 与 builtin/verifycode 的入群验证码是两件事：这里发放的是“角色邀请码”，
// 单次使用，兑换后把角色分配给兑换者；入群验证码只用于新成员准入。
//
// 安全约束：
//   - 只有 admin 及以上可以创建/列出/撤销；
//   - 只能为操作者有权分配的角色创建/列出/撤销（owner 级角色只有 owner 可以）；
//   - 普通角色邀请码对所有用户开放兑换，但覆盖 owner/全局通配的角色
//     只有 owner 级可以兑换，防止 admin/成员通过 list+redeem 提权（#372）；
//   - 完整邀请码只在私聊回复中展示，群聊回复与审计 Meta 只记录掩码/前缀；
//   - 无效、过期、已使用、格式错误的错误文本完全一致，避免探测。

// RoleCode 是持久化的角色邀请码。
//
// 状态键为 code:<CODE>，JSON 形状固定为
// {code, role, created_by, created_at, expires_at, used_by, used_at}。
type RoleCode struct {
	Code      string    `json:"code"`
	Role      string    `json:"role"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	UsedBy    string    `json:"used_by"`
	UsedAt    time.Time `json:"used_at"`
}

const (
	codeKeyPrefix = "code:"
	// codeLength 是邀请码长度；字母表剔除了易混淆的 I/O/0/1。
	codeLength = 10
	// defaultCodeTTL 是未指定有效期时的默认值。
	defaultCodeTTL = 24 * time.Hour
)

// codeAlphabet 的长度是 32，crypto/rand 单字节取模不会引入偏置。
const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

var (
	// errCodeInvalid 对无效/过期/已使用/格式错误统一返回，避免探测。
	errCodeInvalid = errors.New("验证码无效或已过期")
	// errCodeDenied 表示操作者等级或权限不足以操作该邀请码。
	errCodeDenied = errors.New("不能操作该角色邀请码")
	// errCodeNotFound 是撤销时“不存在”的明确反馈（仅 admin 可见）。
	errCodeNotFound = errors.New("验证码不存在")
)

// normalizeCode 把用户输入规范化为大写并去掉分隔符，实现大小写不敏感。
func normalizeCode(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// validCodeFormat 校验规范化后的邀请码形状。
func validCodeFormat(code string) bool {
	if len(code) != codeLength {
		return false
	}
	for _, r := range code {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// generateCode 生成一个随机邀请码。
func generateCode() (string, error) {
	buf := make([]byte, codeLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	out := make([]byte, codeLength)
	for i, v := range buf {
		out[i] = codeAlphabet[int(v)%len(codeAlphabet)]
	}
	return string(out), nil
}

// checkCodeRole 校验操作者能否为指定角色发放邀请码。
//
// 规则与 AssignRoleChecked 一致（不含目标用户）：操作者至少 admin；
// 角色等级不高于操作者；角色权限不超出操作者可授予的范围。
func (p *Plugin) checkCodeRole(actor, roleName string) error {
	actorRank := p.rank(actor)
	if actorRank < rankAdmin {
		return fmt.Errorf("%w：需要 admin 权限", errCodeDenied)
	}
	role, ok := p.lookupRole(roleName)
	if !ok {
		return fmt.Errorf("%w: %s", ErrRoleNotFound, roleName)
	}
	if !canManageLevel(actorRank, role.Level) {
		return fmt.Errorf("%w：角色 %s 等级 %d 高于操作者等级 %d", errCodeDenied, roleName, role.Level, actorRank)
	}
	if err := p.checkRolePermissions(actor, role); err != nil {
		return fmt.Errorf("%w：%v", errCodeDenied, err)
	}
	return nil
}

// createCode 生成并持久化一个单次角色邀请码。
func (p *Plugin) createCode(ctx context.Context, actor, roleName string, ttl time.Duration) (RoleCode, error) {
	if ttl <= 0 {
		ttl = defaultCodeTTL
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if err := p.checkCodeRole(actor, roleName); err != nil {
		return RoleCode{}, err
	}
	code, err := p.uniqueCode(ctx)
	if err != nil {
		return RoleCode{}, err
	}
	now := time.Now().UTC()
	record := RoleCode{
		Code:      code,
		Role:      roleName,
		CreatedBy: actor,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	raw, err := jsonx.Marshal(record)
	if err != nil {
		return RoleCode{}, err
	}
	if err := p.store.Put(ctx, namespace, codeKeyPrefix+code, raw, state.WithTTL(ttl)); err != nil {
		return RoleCode{}, err
	}
	return record, nil
}

func (p *Plugin) uniqueCode(ctx context.Context) (string, error) {
	for range 5 {
		code, err := generateCode()
		if err != nil {
			return "", err
		}
		if _, err := p.store.Get(ctx, namespace, codeKeyPrefix+code); errors.Is(err, state.ErrNotFound) {
			return code, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("permission: failed to generate a unique code")
}

// roleRequiresOwner 报告角色是否只能由 owner 级操作者授予/兑换。
//
// 等级 >= owner 或权限覆盖 owner/全局通配（owner、owner:*、*、*:*）的角色
// 受 #166/#173 的不提权约束保护，非 owner 不能通过邀请码获得（#372）。
func roleRequiresOwner(role Role) bool {
	if role.Level >= rankOwner {
		return true
	}
	for _, perm := range role.Permissions {
		if permissionAllows(perm, "owner") {
			return true
		}
	}
	return false
}

// checkRedeemRole 阻止非 owner 兑换 owner 级/全局通配角色邀请码（#372）。
func (p *Plugin) checkRedeemRole(actor string, role Role) error {
	if !roleRequiresOwner(role) {
		return nil
	}
	if p.rank(actor) < rankOwner {
		return errCodeDenied
	}
	return nil
}

// redeemCode 校验并消耗邀请码，把角色分配给 user。
//
// 兼容既有包内调用：角色资格检查与角色分配都针对同一 user。
func (p *Plugin) redeemCode(ctx context.Context, user, raw string) (Role, error) {
	return p.redeemCodeFor(ctx, user, user, raw)
}

// redeemCodeFor 校验并消耗邀请码，把角色分配给 target。
//
// actor 用于兑换资格判定（owner 级/全局通配角色只有 owner 可兑换，#372）；
// target 是实际获得角色的跨平台主体/原始 UID（#598：identity 启用时由
// handleCode 解析为 usr_ 主体，从而写入租户共享存储并对所有关联账号生效）。
func (p *Plugin) redeemCodeFor(ctx context.Context, actor, target, raw string) (Role, error) {
	code := normalizeCode(raw)
	if !validCodeFormat(code) {
		return Role{}, errCodeInvalid
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	body, err := p.store.Get(ctx, namespace, codeKeyPrefix+code)
	if err != nil {
		return Role{}, errCodeInvalid
	}
	var record RoleCode
	if err := jsonx.Unmarshal(body, &record); err != nil {
		return Role{}, errCodeInvalid
	}
	now := time.Now().UTC()
	if record.UsedBy != "" || !now.Before(record.ExpiresAt) {
		return Role{}, errCodeInvalid
	}
	role, ok := p.lookupRole(record.Role)
	if !ok {
		// 角色已被删除：邀请码失效，不泄露具体原因。
		return Role{}, errCodeInvalid
	}
	if err := p.checkRedeemRole(actor, role); err != nil {
		return Role{}, err
	}
	record.UsedBy = target
	record.UsedAt = now
	rawRecord, err := jsonx.Marshal(record)
	if err != nil {
		return Role{}, errCodeInvalid
	}
	// #357：先分配角色再标记邀请码已使用。角色持久化失败时邀请码保持未使用，
	// 后端恢复后可重试兑换，不会出现“码被烧掉但角色未授予”。
	if err := p.assignRole(ctx, target, record.Role); err != nil {
		return Role{}, err
	}
	ttl := time.Until(record.ExpiresAt)
	if err := p.store.Put(ctx, namespace, codeKeyPrefix+code, rawRecord, state.WithTTL(ttl)); err != nil {
		return Role{}, err
	}
	return role, nil
}

// revokeCode 删除一个邀请码；只能撤销自己有权发放的角色邀请码。
//
// 角色已被删除的孤儿邀请码允许 admin 清理（与 RevokeRoleChecked 的
// “清理导入的未知角色”一致）。
func (p *Plugin) revokeCode(ctx context.Context, actor, raw string) (RoleCode, error) {
	code := normalizeCode(raw)
	if !validCodeFormat(code) {
		return RoleCode{}, errCodeInvalid
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	body, err := p.store.Get(ctx, namespace, codeKeyPrefix+code)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return RoleCode{}, errCodeNotFound
		}
		return RoleCode{}, err
	}
	var record RoleCode
	if err := jsonx.Unmarshal(body, &record); err != nil {
		return RoleCode{}, errCodeNotFound
	}
	if err := p.checkCodeRole(actor, record.Role); err != nil {
		if !errors.Is(err, ErrRoleNotFound) || p.rank(actor) < rankAdmin {
			return RoleCode{}, err
		}
	}
	if err := p.store.Delete(ctx, namespace, codeKeyPrefix+code); err != nil && !errors.Is(err, state.ErrNotFound) {
		return RoleCode{}, err
	}
	record.Code = code
	return record, nil
}

// listCodes 返回操作者有权管理的、仍在有效期内的邀请码（含已使用），按创建时间排序。
//
// #372：按 checkCodeRole(actor, record.Role) 过滤，admin 看不到 owner 级或
// 超出自身权限范围的邀请码；角色已删除的孤儿邀请码对所有人隐藏。
func (p *Plugin) listCodes(ctx context.Context, actor string) ([]RoleCode, error) {
	items, err := p.store.List(ctx, namespace, codeKeyPrefix, 0)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := make([]RoleCode, 0, len(items))
	for _, item := range items {
		var record RoleCode
		if err := jsonx.Unmarshal(item.Value, &record); err != nil {
			continue
		}
		if record.Code == "" {
			record.Code = strings.TrimPrefix(item.Key, codeKeyPrefix)
		}
		if !now.Before(record.ExpiresAt) {
			continue
		}
		if err := p.checkCodeRole(actor, record.Role); err != nil {
			continue
		}
		out = append(out, record)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].Code < out[j].Code
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// codePrefix 返回邀请码的不可兑换前缀，用于审计元数据与群聊掩码（#372）。
func codePrefix(code string) string {
	if len(code) > 4 {
		return code[:4]
	}
	return code
}

// displayCode 返回可展示的邀请码：仅私聊展示完整码，群聊使用掩码。
func displayCode(code string, reveal bool) string {
	if reveal {
		return code
	}
	return codePrefix(code) + "******"
}

// describeCodes 渲染 /perm code list 的回复；reveal=false（群聊）时掩码完整码。
func describeCodes(codes []RoleCode, reveal bool) string {
	if len(codes) == 0 {
		return "暂无角色邀请码。"
	}
	var b strings.Builder
	b.WriteString("角色邀请码：")
	for _, record := range codes {
		status := "未使用"
		if record.UsedBy != "" {
			status = "已使用（" + record.UsedBy + "）"
		}
		fmt.Fprintf(&b, "\n%s 角色=%s 创建者=%s 过期=%s %s",
			displayCode(record.Code, reveal), record.Role, record.CreatedBy,
			record.ExpiresAt.UTC().Format(time.RFC3339), status)
	}
	return b.String()
}
