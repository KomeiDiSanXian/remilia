package permission

import (
	"context"
	"errors"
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

	createReply := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code create ops 1h"))
	code := createdCode(t, createReply)
	if !strings.Contains(createReply, "角色 ops") || !strings.Contains(createReply, "有效期 1h0m0s") {
		t.Fatalf("create reply = %q", createReply)
	}

	list := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code list"))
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

	// 审计：create + redeem，只记录成功操作。
	var actions []string
	for _, rec := range sink.all() {
		actions = append(actions, rec.Action)
		if rec.Action == "permission.code.create" {
			if rec.UserID != "mod" || rec.Meta["code"] != code || rec.Meta["role"] != "ops" {
				t.Fatalf("create audit = %+v", rec)
			}
		}
		if rec.Action == "permission.code.redeem" {
			if rec.UserID != "u1" || rec.Meta["code"] != code || rec.Meta["role"] != "ops" || rec.Meta["target"] != "u1" {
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

	createReply := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code create ops 1h"))
	usedCode := createdCode(t, createReply)
	if got := processText(t, eng, makeEvent("u2", event.GroupRoleMember, "/perm code redeem "+usedCode)); got != "已兑换角色 ops。" {
		t.Fatalf("first redeem = %q", got)
	}
	used := processText(t, eng, makeEvent("u3", event.GroupRoleMember, "/perm code redeem "+usedCode))

	// 手工写入一个已过期但仍在存储中的邀请码（模拟不支持 TTL 的后端）。
	expiredReply := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code create ops 1h"))
	expiredCode := createdCode(t, expiredReply)
	raw, err := p.store.Get(ctx, namespace, codeKeyPrefix+expiredCode)
	if err != nil {
		t.Fatalf("get code: %v", err)
	}
	var record RoleCode
	if err := jsonx.Unmarshal(raw, &record); err != nil {
		t.Fatalf("unmarshal code: %v", err)
	}
	record.ExpiresAt = time.Now().Add(-time.Minute)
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

	list := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code list"))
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

	opsCode := createdCode(t, processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code create ops")))
	list := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code list"))
	if !strings.Contains(list, opsCode) || !strings.Contains(list, "过期=") {
		t.Fatalf("list = %q", list)
	}

	// admin 不能撤销 owner 创建的 owner 级邀请码。
	ownerCode := createdCode(t, processText(t, eng, makeEvent("boss", event.GroupRoleMember, "/perm code create owner")))
	got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code revoke "+ownerCode))
	if !strings.Contains(got, "撤销邀请码失败") || !strings.Contains(got, "不能操作该角色邀请码") {
		t.Fatalf("admin revoke owner code = %q", got)
	}

	// admin 可以撤销自己权限范围内的邀请码。
	got = processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm code revoke "+strings.ToLower(opsCode)))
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
		if rec.Action == "permission.code.revoke" {
			if rec.Meta["code"] != opsCode || rec.Meta["role"] != "ops" || rec.UserID != "mod" {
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
	code := createdCode(t, processText(t, eng1, makeEvent("mod", event.GroupRoleMember, "/perm code create ops 1h")))
	_ = h1.Stop(ctx)

	store2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	eng2, h2, p2 := open(store2)
	if list := processText(t, eng2, makeEvent("mod", event.GroupRoleMember, "/perm code list")); !strings.Contains(list, code) {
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
