package permission

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/help"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

var codePattern = regexp.MustCompile(`[A-Z2-9]{10}`)

// newCodeHost 启动 auditlog(假) + permission，返回 engine、Host 与审计 sink。
func newCodeHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host, *auditSink) {
	t.Helper()
	sink := &auditSink{}
	reg := plugin.NewRegistry()
	if err := reg.Register(auditDescriptor(sink)); err != nil {
		t.Fatalf("Register auditlog: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	hostCfg := plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
	}
	if cfg != nil {
		hostCfg.Config = map[string]map[string]any{"permission": cfg}
	}
	h, err := plugin.NewHost(hostCfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h, sink
}

func permissionPlugin(t *testing.T, h *plugin.Host) *Plugin {
	t.Helper()
	inst, ok := h.Get("permission")
	if !ok {
		t.Fatal("permission instance missing")
	}
	return inst.(*Plugin)
}

func createdCode(t *testing.T, reply string) string {
	t.Helper()
	code := codePattern.FindString(reply)
	if code == "" {
		t.Fatalf("reply has no invite code: %q", reply)
	}
	return code
}

// codeConfig 提供 owner/admin 与两个角色：ops(1, command:*) 与 admin 内置。
func codeConfig() map[string]any {
	return map[string]any{
		"owners": []any{"boss"},
		"admins": []any{"mod"},
		"roles": map[string]any{
			"ops":  map[string]any{"level": 1, "permissions": []any{"command:*"}},
			"root": map[string]any{"level": rankOwner, "permissions": []any{"admin"}},
			"star": map[string]any{"level": 1, "permissions": []any{"*"}},
		},
	}
}

func TestRoleCodeCreateRedeemSingleUse(t *testing.T) {
	eng, h, sink := newCodeHost(t, codeConfig())
	p := permissionPlugin(t, h)
	ctx := context.Background()

	createReply := processText(t, eng, makePrivateEvent("mod", "/perm code create ops 1h"))
	code := createdCode(t, createReply)
	if !strings.Contains(createReply, "角色 ops") || !strings.Contains(createReply, "有效期 1h0m0s") {
		t.Fatalf("create reply = %q", createReply)
	}

	list := processText(t, eng, makePrivateEvent("mod", "/perm code list"))
	for _, want := range []string{"角色邀请码：", code, "角色=ops", "创建者=mod", "未使用"} {
		if !strings.Contains(list, want) {
			t.Fatalf("list missing %q:\n%s", want, list)
		}
	}

	// 非管理员也能兑换；大小写不敏感。
	redeem := processText(t, eng, makeEvent("u1", event.GroupRoleMember, "/perm code redeem "+strings.ToLower(code)))
	if redeem != "已兑换角色 ops。" {
		t.Fatalf("redeem reply = %q", redeem)
	}
	if !p.HasRole("u1", "ops") {
		t.Fatal("redeemed role missing")
	}
	if !p.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("redeemed role should authorize command")
	}

	// 二次兑换（不同用户）必须失败，错误文本与无效码一致。
	second := processText(t, eng, makeEvent("u2", event.GroupRoleMember, "/perm code redeem "+code))
	if second != errCodeInvalid.Error() {
		t.Fatalf("double redeem = %q", second)
	}
	if p.HasRole("u2", "ops") {
		t.Fatal("single-use code must not grant a second user")
	}

	list = processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code list"))
	if !strings.Contains(list, "已使用（u1）") {
		t.Fatalf("used list = %q", list)
	}

	// 审计：create + redeem，只记录成功操作，且 Meta 只保存前缀（#372）。
	var actions []string
	for _, rec := range sink.all() {
		actions = append(actions, rec.Action)
		if strings.Contains(fmt.Sprint(rec.Meta), code) {
			t.Fatalf("audit meta leaks raw code: %+v", rec)
		}
		if rec.Action == "permission.code.create" {
			if rec.UserID != "mod" || rec.Meta["code_prefix"] != codePrefix(code) || rec.Meta["role"] != "ops" {
				t.Fatalf("create audit = %+v", rec)
			}
		}
		if rec.Action == "permission.code.redeem" {
			if rec.UserID != "u1" || rec.Meta["code_prefix"] != codePrefix(code) || rec.Meta["role"] != "ops" || rec.Meta["target"] != "u1" {
				t.Fatalf("redeem audit = %+v", rec)
			}
		}
	}
	want := []string{"permission.code.create", "permission.code.redeem"}
	if strings.Join(actions, ",") != strings.Join(want, ",") {
		t.Fatalf("audit actions = %v, want %v", actions, want)
	}
}

func TestRoleCodeCreateEscalationDenied(t *testing.T) {
	eng, h, sink := newCodeHost(t, codeConfig())
	p := permissionPlugin(t, h)
	ctx := context.Background()

	// admin 不能创建 owner 内置角色、owner 级或含全局通配的邀请码。
	for _, role := range []string{"owner", "root", "star"} {
		got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code create "+role))
		if !strings.Contains(got, "创建邀请码失败") || !strings.Contains(got, "不能操作该角色邀请码") {
			t.Fatalf("create %s reply = %q", role, got)
		}
		if _, err := p.createCode(ctx, "mod", role, time.Hour); !errors.Is(err, errCodeDenied) {
			t.Fatalf("createCode(%s) err = %v", role, err)
		}
	}

	// 普通用户（含群主）不能创建邀请码。
	for _, user := range []string{"u1", "gowner"} {
		role := event.GroupRoleMember
		if user == "gowner" {
			role = event.GroupRoleOwner
		}
		got := processText(t, eng, makeEvent(user, role, "/perm code create ops"))
		if got != "权限不足：需要 admin 权限。" {
			t.Fatalf("%s create reply = %q", user, got)
		}
	}

	// 拒绝的操作不产生邀请码，也不写审计。
	list := processText(t, eng, makeEvent("boss", event.GroupRoleMember, "/perm code list"))
	if list != "暂无角色邀请码。" {
		t.Fatalf("list after denied creates = %q", list)
	}
	for _, rec := range sink.all() {
		if rec.Action == "permission.code.create" {
			t.Fatalf("denied create must not be audited: %+v", rec)
		}
	}

	// owner 可以创建 owner 级邀请码。
	got := processText(t, eng, makeEvent("boss", event.GroupRoleMember, "/perm code create owner 30m"))
	if !strings.Contains(got, "已创建角色邀请码") || !strings.Contains(got, "角色 owner") {
		t.Fatalf("owner create reply = %q", got)
	}
}

func TestRoleCodeInvalidIndistinguishable(t *testing.T) {
	eng, h, _ := newCodeHost(t, codeConfig())
	p := permissionPlugin(t, h)
	ctx := context.Background()

	unknown := processText(t, eng, makeEvent("u1", event.GroupRoleMember, "/perm code redeem ZZZZZZZZZZ"))
	malformed := processText(t, eng, makeEvent("u1", event.GroupRoleMember, "/perm code redeem short"))
	missing := processText(t, eng, makeEvent("u1", event.GroupRoleMember, "/perm code redeem"))

	createReply := processText(t, eng, makePrivateEvent("mod", "/perm code create ops 1h"))
	usedCode := createdCode(t, createReply)
	if got := processText(t, eng, makeEvent("u2", event.GroupRoleMember, "/perm code redeem "+usedCode)); got != "已兑换角色 ops。" {
		t.Fatalf("first redeem = %q", got)
	}
	used := processText(t, eng, makeEvent("u3", event.GroupRoleMember, "/perm code redeem "+usedCode))

	// 手工写入一个已过期但仍在存储中的邀请码（模拟不支持 TTL 的后端）。
	expiredReply := processText(t, eng, makePrivateEvent("mod", "/perm code create ops 1h"))
	expiredCode := createdCode(t, expiredReply)
	raw, err := p.store.Get(ctx, namespace, codeKeyPrefix+expiredCode)
	if err != nil {
		t.Fatalf("get code: %v", err)
	}
	var record RoleCode
	if err := jsonx.Unmarshal(raw, &record); err != nil {
		t.Fatalf("unmarshal code: %v", err)
	}
	record.ExpiresAt = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	raw, err = jsonx.Marshal(record)
	if err != nil {
		t.Fatalf("marshal code: %v", err)
	}
	if err := p.store.Put(ctx, namespace, codeKeyPrefix+expiredCode, raw); err != nil {
		t.Fatalf("put expired code: %v", err)
	}
	expired := processText(t, eng, makeEvent("u4", event.GroupRoleMember, "/perm code redeem "+expiredCode))

	for name, got := range map[string]string{
		"unknown":   unknown,
		"malformed": malformed,
		"used":      used,
		"expired":   expired,
	} {
		if got != errCodeInvalid.Error() {
			t.Fatalf("%s message = %q, want %q", name, got, errCodeInvalid.Error())
		}
	}
	if missing != "用法：/perm code redeem <code>" {
		t.Fatalf("missing code reply = %q", missing)
	}

	list := processText(t, eng, makePrivateEvent("mod", "/perm code list"))
	if strings.Contains(list, expiredCode) {
		t.Fatalf("expired code should not be listed: %q", list)
	}
	if !strings.Contains(list, "已使用（u2）") {
		t.Fatalf("used code should remain listed: %q", list)
	}
}

func TestRoleCodeListRevoke(t *testing.T) {
	eng, h, sink := newCodeHost(t, codeConfig())
	p := permissionPlugin(t, h)

	opsCode := createdCode(t, processText(t, eng, makePrivateEvent("mod", "/perm code create ops")))
	list := processText(t, eng, makePrivateEvent("mod", "/perm code list"))
	if !strings.Contains(list, opsCode) || !strings.Contains(list, "过期=") {
		t.Fatalf("list = %q", list)
	}

	// admin 不能撤销 owner 创建的 owner 级邀请码。
	ownerCode := createdCode(t, processText(t, eng, makePrivateEvent("boss", "/perm code create owner")))
	got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code revoke "+ownerCode))
	if !strings.Contains(got, "撤销邀请码失败") || !strings.Contains(got, "不能操作该角色邀请码") {
		t.Fatalf("admin revoke owner code = %q", got)
	}

	// admin 可以撤销自己权限范围内的邀请码。
	got = processText(t, eng, makePrivateEvent("mod", "/perm code revoke "+strings.ToLower(opsCode)))
	if got != "已撤销角色邀请码 "+opsCode+"。" {
		t.Fatalf("revoke reply = %q", got)
	}
	if _, err := p.store.Get(context.Background(), namespace, codeKeyPrefix+opsCode); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("revoked code still present: %v", err)
	}
	if got := processText(t, eng, makeEvent("u1", event.GroupRoleMember, "/perm code redeem "+opsCode)); got != errCodeInvalid.Error() {
		t.Fatalf("redeem revoked = %q", got)
	}

	// 撤销不存在的码给出明确（仅 admin 可见）的错误。
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code revoke ZZZZZZZZZZ")); got != "撤销邀请码失败：验证码不存在" {
		t.Fatalf("revoke unknown = %q", got)
	}
	if got := processText(t, eng, makeEvent("u1", event.GroupRoleMember, "/perm code revoke "+ownerCode)); got != "权限不足：需要 admin 权限。" {
		t.Fatalf("non-admin revoke = %q", got)
	}

	var actions []string
	for _, rec := range sink.all() {
		actions = append(actions, rec.Action)
		if strings.Contains(fmt.Sprint(rec.Meta), opsCode) || strings.Contains(fmt.Sprint(rec.Meta), ownerCode) {
			t.Fatalf("audit meta leaks raw code: %+v", rec)
		}
		if rec.Action == "permission.code.revoke" {
			if rec.Meta["code_prefix"] != codePrefix(opsCode) || rec.Meta["role"] != "ops" || rec.UserID != "mod" {
				t.Fatalf("revoke audit = %+v", rec)
			}
		}
	}
	if strings.Join(actions, ",") != "permission.code.create,permission.code.create,permission.code.revoke" {
		t.Fatalf("audit actions = %v", actions)
	}
}

// TestFirstRunNoImplicitOwner 覆盖首启安全：owners/admins 为空时，
// 群主身份也不能授予权限、分配角色或创建邀请码。
func TestFirstRunNoImplicitOwner(t *testing.T) {
	eng, h := newPermissionHost(t, nil)
	p := permissionPlugin(t, h)
	ctx := context.Background()

	if got := processText(t, eng, makeEvent("first", event.GroupRoleOwner, "/perm grant first owner")); !strings.Contains(got, "权限不足") {
		t.Fatalf("grant reply = %q", got)
	}
	if got := processText(t, eng, makeEvent("first", event.GroupRoleOwner, "/perm role assign first owner")); !strings.Contains(got, "权限不足") {
		t.Fatalf("role assign reply = %q", got)
	}
	if got := processText(t, eng, makeEvent("first", event.GroupRoleOwner, "/perm code create owner")); !strings.Contains(got, "权限不足") {
		t.Fatalf("code create reply = %q", got)
	}
	if got := processText(t, eng, makeEvent("first", event.GroupRoleOwner, "/perm code list")); !strings.Contains(got, "权限不足") {
		t.Fatalf("code list reply = %q", got)
	}
	if _, err := p.createCode(ctx, "first", "owner", time.Hour); !errors.Is(err, errCodeDenied) {
		t.Fatalf("createCode err = %v", err)
	}
	if p.Has("first", "owner") || p.HasRole("first", "owner") {
		t.Fatal("no implicit privilege must be granted")
	}
	if p.Authorize(ctx, roleEvent("first"), "owner") {
		t.Fatal("group owner must not become account owner")
	}
}

// TestRoleCodePersistsAcrossReload 覆盖邀请码与兑换结果都持久化在权限状态：
// 重启后管理员仍能列出/兑换邀请码，已使用状态也不会丢失。
func TestRoleCodePersistsAcrossReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	ctx := context.Background()
	open := func(st state.Store) (*engine.Engine, *plugin.Host, *Plugin) {
		t.Helper()
		reg := plugin.NewRegistry()
		if err := reg.Register(New); err != nil {
			t.Fatalf("Register: %v", err)
		}
		eng := engine.New()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		h, err := plugin.NewHost(plugin.HostConfig{
			Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
			Config: map[string]map[string]any{"permission": codeConfig()},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		return eng, h, permissionPlugin(t, h)
	}

	store1, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng1, h1, _ := open(store1)
	code := createdCode(t, processText(t, eng1, makePrivateEvent("mod", "/perm code create ops 1h")))
	_ = h1.Stop(ctx)

	store2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	eng2, h2, p2 := open(store2)
	if list := processText(t, eng2, makePrivateEvent("mod", "/perm code list")); !strings.Contains(list, code) {
		t.Fatalf("code did not persist: %q", list)
	}
	if got := processText(t, eng2, makeEvent("u1", event.GroupRoleMember, "/perm code redeem "+code)); got != "已兑换角色 ops。" {
		t.Fatalf("redeem after reopen = %q", got)
	}
	if !p2.HasRole("u1", "ops") {
		t.Fatal("redeemed role did not persist")
	}
	_ = h2.Stop(ctx)

	store3, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen2: %v", err)
	}
	eng3, h3, _ := open(store3)
	defer func() { _ = h3.Stop(ctx) }()
	if got := processText(t, eng3, makeEvent("u2", event.GroupRoleMember, "/perm code redeem "+code)); got != errCodeInvalid.Error() {
		t.Fatalf("used state did not persist: %q", got)
	}
	if list := processText(t, eng3, makeEvent("mod", event.GroupRoleMember, "/perm code list")); !strings.Contains(list, "已使用（u1）") {
		t.Fatalf("used code list after reopen = %q", list)
	}
}

// TestRoleCodeListHidesRolesActorCannotManage 覆盖 #372：list 按
// checkCodeRole(actor, record.Role) 过滤，admin 看不到 owner 级邀请码；
// 群聊回复不打印任何可兑换的原始邀请码，审计 Meta 只保存前缀。
func TestRoleCodeListHidesRolesActorCannotManage(t *testing.T) {
	eng, _, sink := newCodeHost(t, codeConfig())

	ownerCreate := processText(t, eng, makePrivateEvent("boss", "/perm code create owner 1h"))
	ownerCode := createdCode(t, ownerCreate)
	opsCreate := processText(t, eng, makePrivateEvent("mod", "/perm code create ops 1h"))
	opsCode := createdCode(t, opsCreate)

	// admin 的私聊列表只显示自己可管理的 ops 邀请码，不显示 owner 邀请码。
	modList := processText(t, eng, makePrivateEvent("mod", "/perm code list"))
	if !strings.Contains(modList, "角色=ops") || !strings.Contains(modList, opsCode) {
		t.Fatalf("admin list missing manageable ops code:\n%s", modList)
	}
	if strings.Contains(modList, "角色=owner") || strings.Contains(modList, ownerCode) {
		t.Fatalf("admin list leaked owner code:\n%s", modList)
	}

	// admin 的群聊列表保留可管理角色的条目但掩码原始邀请码。
	modGroupList := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code list"))
	if !strings.Contains(modGroupList, "角色=ops") {
		t.Fatalf("admin group list missing ops entry:\n%s", modGroupList)
	}
	if codePattern.MatchString(modGroupList) || strings.Contains(modGroupList, opsCode) || strings.Contains(modGroupList, ownerCode) {
		t.Fatalf("admin group list exposed raw code:\n%s", modGroupList)
	}

	// owner 可以看到全部（owner 级与普通级）邀请码；群聊仍掩码。
	ownerList := processText(t, eng, makePrivateEvent("boss", "/perm code list"))
	for _, want := range []string{"角色=owner", "角色=ops", ownerCode, opsCode} {
		if !strings.Contains(ownerList, want) {
			t.Fatalf("owner list missing %q:\n%s", want, ownerList)
		}
	}
	ownerGroupList := processText(t, eng, makeEvent("boss", event.GroupRoleMember, "/perm code list"))
	if codePattern.MatchString(ownerGroupList) || strings.Contains(ownerGroupList, ownerCode) || strings.Contains(ownerGroupList, opsCode) {
		t.Fatalf("owner group list exposed raw code:\n%s", ownerGroupList)
	}

	// 普通成员不能列出邀请码。
	memberList := processText(t, eng, makeEvent("u1", event.GroupRoleMember, "/perm code list"))
	if !strings.Contains(memberList, "权限不足") {
		t.Fatalf("member list reply = %q", memberList)
	}

	// 创建/列表/撤销的审计 Meta 不得包含原始邀请码。
	for _, rec := range sink.all() {
		meta := fmt.Sprint(rec.Meta)
		if strings.Contains(meta, ownerCode) || strings.Contains(meta, opsCode) {
			t.Fatalf("audit meta leaks raw code: %+v", rec)
		}
	}
}

// TestAdminCannotRedeemOwnerInvitationCode 覆盖 #372：admin 不能通过 list+redeem
// 获得 owner；普通成员也不能兑换 owner 级邀请码；未消耗的码仍可被 owner 兑换。
func TestAdminCannotRedeemOwnerInvitationCode(t *testing.T) {
	eng, h, sink := newCodeHost(t, codeConfig())
	p := permissionPlugin(t, h)
	ctx := context.Background()

	ownerCreate := processText(t, eng, makePrivateEvent("boss", "/perm code create owner 1h"))
	ownerCode := createdCode(t, ownerCreate)
	modEvent := makeEvent("mod", event.GroupRoleMember, "/perm whoami")

	// admin 尝试兑换 owner 码：必须被拒绝且不获得 owner 授权。
	modReply := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code redeem "+ownerCode))
	if modReply == "已兑换角色 owner。" || !strings.Contains(modReply, "不能操作该角色邀请码") {
		t.Fatalf("admin redeem owner code reply = %q", modReply)
	}
	if p.HasRole("mod", "owner") || p.Authorize(ctx, modEvent, "owner") {
		t.Fatal("admin obtained owner via invitation code")
	}

	// 普通成员同样不能兑换 owner 级邀请码。
	memberReply := processText(t, eng, makeEvent("u1", event.GroupRoleMember, "/perm code redeem "+ownerCode))
	if memberReply == "已兑换角色 owner。" || !strings.Contains(memberReply, "不能操作该角色邀请码") {
		t.Fatalf("member redeem owner code reply = %q", memberReply)
	}
	if p.HasRole("u1", "owner") || p.Authorize(ctx, roleEvent("u1"), "owner") {
		t.Fatal("member obtained owner via invitation code")
	}

	// 被拒绝的兑换不能消耗邀请码。
	bossList := processText(t, eng, makePrivateEvent("boss", "/perm code list"))
	if !strings.Contains(bossList, ownerCode) || !strings.Contains(bossList, "未使用") {
		t.Fatalf("owner code was consumed by rejected redeem:\n%s", bossList)
	}

	// owner 自己仍可兑换，且成功后会标记已使用。
	ownerReply := processText(t, eng, makeEvent("boss", event.GroupRoleMember, "/perm code redeem "+ownerCode))
	if ownerReply != "已兑换角色 owner。" {
		t.Fatalf("owner redeem reply = %q", ownerReply)
	}
	if !p.HasRole("boss", "owner") {
		t.Fatal("owner redeem did not assign role")
	}
	if again := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code redeem "+ownerCode)); again != errCodeInvalid.Error() {
		t.Fatalf("redeem consumed owner code reply = %q", again)
	}

	for _, rec := range sink.all() {
		if strings.Contains(fmt.Sprint(rec.Meta), ownerCode) {
			t.Fatalf("audit meta leaks raw owner code: %+v", rec)
		}
	}
}

// TestPermCodeHelpRendering 覆盖帮助元数据：/help perm 展示 code 子命令，
// 且 redeem 的开放语义写在帮助里。
func TestPermCodeHelpRendering(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(help.New); err != nil {
		t.Fatalf("Register help: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		Config: map[string]map[string]any{"permission": {"admins": []any{"mod"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(context.Background()) }()

	got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/help perm"))
	for _, want := range []string{
		"/perm <grant|revoke|list|whoami|role|code>",
		"code",
		"/perm code <create|list|revoke|redeem>",
		"redeem 所有人可用",
		"/perm role <list|define|delete|assign|revoke>",
		"v1 /perm role 的替代",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("help missing %q:\n%s", want, got)
		}
	}
}
