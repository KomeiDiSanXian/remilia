package permission

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func newRolePluginWithStore(store state.Store) *Plugin {
	return &Plugin{
		store:     store,
		owners:    map[string]bool{"boss": true},
		admins:    map[string]bool{"mod": true},
		trusted:   map[string]bool{"friend": true},
		grants:    make(map[string]map[string]bool),
		roles:     make(map[string]Role),
		userRoles: make(map[string]map[string]bool),
	}
}

func reloadRolePlugin(t *testing.T, store state.Store) *Plugin {
	t.Helper()
	p := newRolePluginWithStore(store)
	if err := p.load(context.Background()); err != nil {
		t.Fatalf("load: %v", err)
	}
	return p
}

// TestRoleMutationsRollbackOnPersistFailure 覆盖 #357：define/assign/revoke 在
// 持久化失败时不得改变内存角色表与有效授权；后端恢复后重试成功，重载只看到
// 已持久化的状态。
func TestRoleMutationsRollbackOnPersistFailure(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	fs := &failStore{Store: base, failPut: true}
	p := newRolePluginWithStore(fs)

	// define：Put 失败后内存和 store 都不应出现新角色。
	ops := Role{Name: "ops", Level: 1, Permissions: []string{"command:*"}}
	if err := p.DefineRole(ctx, ops); err == nil {
		t.Fatal("DefineRole should fail when store Put fails")
	}
	if _, ok := p.RoleLevel("ops"); ok {
		t.Fatal("failed define must not publish role in memory")
	}
	if _, ok := reloadRolePlugin(t, base).RoleLevel("ops"); ok {
		t.Fatal("failed define must not persist role")
	}

	// 后端恢复：定义与分配都应成功。
	fs.failPut = false
	if err := p.DefineRole(ctx, ops); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := p.DefineRole(ctx, Role{Name: "viewer", Level: 0}); err != nil {
		t.Fatalf("DefineRole viewer: %v", err)
	}

	fs.failPut = true
	if err := p.AssignRole(ctx, "u1", "ops"); err == nil {
		t.Fatal("AssignRole should fail when store Put fails")
	}
	if p.HasRole("u1", "ops") {
		t.Fatal("failed assign must not change in-memory roles")
	}
	if p.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("failed assign must not grant authorization")
	}
	if got := reloadRolePlugin(t, base).HasRole("u1", "ops"); got {
		t.Fatal("failed assign must not be persisted")
	}

	fs.failPut = false
	if err := p.AssignRole(ctx, "u1", "ops"); err != nil {
		t.Fatalf("AssignRole retry: %v", err)
	}
	if err := p.AssignRole(ctx, "u1", "viewer"); err != nil {
		t.Fatalf("AssignRole viewer: %v", err)
	}
	if !p.HasRole("u1", "ops") || !p.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("successful assign should grant role and authorization")
	}

	// revoke（仍有其它角色时走 Put）：失败后保留内存授权。
	fs.failPut = true
	if err := p.RevokeRole(ctx, "u1", "ops"); err == nil {
		t.Fatal("RevokeRole should fail when store Put fails")
	}
	if !p.HasRole("u1", "ops") || !p.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("failed revoke must keep in-memory role authorization")
	}
	if !reloadRolePlugin(t, base).HasRole("u1", "ops") {
		t.Fatal("failed revoke must not delete persisted role")
	}

	fs.failPut = false
	if err := p.RevokeRole(ctx, "u1", "ops"); err != nil {
		t.Fatalf("RevokeRole ops: %v", err)
	}
	if p.HasRole("u1", "ops") {
		t.Fatal("successful revoke should remove role from memory")
	}

	// revoke（最后一个角色走 Delete）：删除失败后仍保留内存角色。
	fs.failDelete = true
	if err := p.RevokeRole(ctx, "u1", "viewer"); err == nil {
		t.Fatal("RevokeRole should fail when store Delete fails")
	}
	if !p.HasRole("u1", "viewer") {
		t.Fatal("failed delete must keep in-memory role")
	}
	if !reloadRolePlugin(t, base).HasRole("u1", "viewer") {
		t.Fatal("failed delete must keep persisted assignment")
	}
	fs.failDelete = false
	if err := p.RevokeRole(ctx, "u1", "viewer"); err != nil {
		t.Fatalf("RevokeRole viewer: %v", err)
	}
	if p.HasRole("u1", "viewer") {
		t.Fatal("failed revoke retry should remove role")
	}
	if reloadRolePlugin(t, base).HasRole("u1", "viewer") {
		t.Fatal("revoked role resurrected after reload")
	}

	// define 覆盖已有角色失败：保留旧定义，不出现半更新。
	fs.failPut = true
	if err := p.DefineRole(ctx, Role{Name: "ops", Level: 2, Permissions: []string{"command:*"}}); err == nil {
		t.Fatal("overwrite DefineRole should fail when store Put fails")
	}
	if level, ok := p.RoleLevel("ops"); !ok || level != 1 {
		t.Fatalf("failed overwrite changed in-memory role: level=%d ok=%v", level, ok)
	}
	if level, ok := reloadRolePlugin(t, base).RoleLevel("ops"); !ok || level != 1 {
		t.Fatalf("failed overwrite changed persisted role: level=%d ok=%v", level, ok)
	}
	fs.failPut = false
	if err := p.DefineRole(ctx, Role{Name: "ops", Level: 2, Permissions: []string{"command:*"}}); err != nil {
		t.Fatalf("DefineRole overwrite retry: %v", err)
	}
	if level, ok := reloadRolePlugin(t, base).RoleLevel("ops"); !ok || level != 2 {
		t.Fatalf("successful overwrite not persisted: level=%d ok=%v", level, ok)
	}
}

// prefixFailStore 只让指定 key 前缀的 Put 失败，用于复现邀请码在角色写入
// 失败时被提前消耗的原问题（#357）。
type prefixFailStore struct {
	state.Store
	failPutPrefix string
}

func (s *prefixFailStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if s.failPutPrefix != "" && strings.HasPrefix(key, s.failPutPrefix) {
		return errors.New("boom put")
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

// TestRedeemCodeDoesNotConsumeOnRolePersistFailure 覆盖 #357：角色分配持久化
// 失败时兑换返回错误，但邀请码保持未使用，后端恢复后重试可以成功兑换。
func TestRedeemCodeDoesNotConsumeOnRolePersistFailure(t *testing.T) {
	ctx := context.Background()
	base := state.NewMemory()
	store := &prefixFailStore{Store: base}
	p := newRolePluginWithStore(store)
	if err := p.DefineRole(ctx, Role{Name: "ops", Level: 1, Permissions: []string{"command:*"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	record, err := p.createCode(ctx, "mod", "ops", time.Hour)
	if err != nil {
		t.Fatalf("createCode: %v", err)
	}

	store.failPutPrefix = "roles:"
	if _, err := p.redeemCode(ctx, "u1", record.Code); err == nil {
		t.Fatal("redeemCode should fail when role assignment persist fails")
	}
	if p.HasRole("u1", "ops") || p.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("failed redeem must not grant role in memory")
	}
	raw, err := base.Get(ctx, namespace, codeKeyPrefix+record.Code)
	if err != nil {
		t.Fatalf("get code: %v", err)
	}
	var stored RoleCode
	if err := jsonx.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("unmarshal code: %v", err)
	}
	if stored.UsedBy != "" || !stored.UsedAt.IsZero() {
		t.Fatalf("failed redeem consumed invitation code: %+v", stored)
	}

	// 后端仍未恢复时重试仍失败，邀请码依然可用。
	if _, err := p.redeemCode(ctx, "u1", record.Code); err == nil {
		t.Fatal("second redeem should still fail while role persist fails")
	}
	if p.HasRole("u1", "ops") {
		t.Fatal("failed retry must not grant role")
	}

	// 清除注入故障后重试成功；邀请码变为已使用，重载后角色仍在。
	store.failPutPrefix = ""
	role, err := p.redeemCode(ctx, "u1", record.Code)
	if err != nil {
		t.Fatalf("redeemCode after recovery: %v", err)
	}
	if role.Name != "ops" {
		t.Fatalf("redeemed role = %q, want ops", role.Name)
	}
	if !p.HasRole("u1", "ops") || !p.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("successful redeem should grant role and authorization")
	}
	raw, err = base.Get(ctx, namespace, codeKeyPrefix+record.Code)
	if err != nil {
		t.Fatalf("get consumed code: %v", err)
	}
	if err := jsonx.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("unmarshal consumed code: %v", err)
	}
	if stored.UsedBy != "u1" || stored.UsedAt.IsZero() {
		t.Fatalf("successful redeem did not mark code used: %+v", stored)
	}
	if _, err := p.redeemCode(ctx, "u2", record.Code); !errors.Is(err, errCodeInvalid) {
		t.Fatalf("redeem used code err = %v, want invalid", err)
	}
	if p.HasRole("u2", "ops") {
		t.Fatal("used invitation code must not grant a second user")
	}
	if !reloadRolePlugin(t, base).HasRole("u1", "ops") {
		t.Fatal("redeemed role missing after reload")
	}
}
