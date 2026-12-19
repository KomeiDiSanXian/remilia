package permission

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// roleFaultStore 在共享存储上对 role:moderator 注入读取失败或损坏记录。
type roleFaultStore struct {
	state.Store
	mu   sync.Mutex
	mode string
}

func (s *roleFaultStore) setMode(mode string) {
	s.mu.Lock()
	s.mode = mode
	s.mu.Unlock()
}

func (s *roleFaultStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	mode := s.mode
	s.mu.Unlock()
	if strings.HasSuffix(key, "role:moderator") {
		switch mode {
		case "fail":
			return nil, errors.New("shared role store down 598")
		case "corrupt":
			return []byte("{broken-role-598"), nil
		}
	}
	return s.Store.Get(ctx, namespace, key)
}

type linkedRoleHost struct {
	eng *engine.Engine
	h   *plugin.Host
	p   *Plugin
}

func startLinkedRoleHost(t *testing.T, hub *identity.Hub, account identity.AccountRef, cfg map[string]any) *linkedRoleHost {
	t.Helper()
	if cfg == nil {
		cfg = map[string]any{"admins": []any{"admin"}}
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	eng := engine.New()
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    state.NewMemory(),
		Services: map[string]any{"identity": hub},
		Config:   map[string]map[string]any{"permission": cfg},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	inst, ok := h.Get("permission")
	if !ok {
		t.Fatal("permission instance missing")
	}
	return &linkedRoleHost{eng: eng, h: h, p: inst.(*Plugin)}
}

type linkedRoleEnv struct {
	hub  *identity.Hub
	a    *linkedRoleHost
	b    *linkedRoleHost
	user identity.User
}

func newLinkedRoleEnv(t *testing.T, base state.Store) *linkedRoleEnv {
	t.Helper()
	if base == nil {
		base = state.NewMemory()
	}
	ctx := context.Background()
	hub := identity.NewHub(base)
	graph := hub.Graph("t")
	user, err := graph.Link(ctx, "t", "", identity.Link{Platform: "p", Account: "a", UID: "u1"})
	if err != nil {
		t.Fatalf("Link u1: %v", err)
	}
	if _, err := graph.Link(ctx, "t", user.ID, identity.Link{Platform: "p", Account: "b", UID: "u2"}); err != nil {
		t.Fatalf("Link u2: %v", err)
	}
	return &linkedRoleEnv{
		hub:  hub,
		a:    startLinkedRoleHost(t, hub, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, nil),
		b:    startLinkedRoleHost(t, hub, identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}, nil),
		user: user,
	}
}

// TestPermissionRoleDefinitionDowngradePropagates598 覆盖 #598：
// 账号 A 定义/降级共享角色后，账号 B 下一次授权必须使用最新定义，不能因
// 本账号已缓存旧定义继续授予已撤销的权限。
func TestPermissionRoleDefinitionDowngradePropagates598(t *testing.T) {
	ctx := context.Background()
	env := newLinkedRoleEnv(t, nil)
	if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := env.a.p.AssignRoleChecked(ctx, "admin", env.user.ID, "moderator"); err != nil {
		t.Fatalf("AssignRoleChecked: %v", err)
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B did not see initial shared role permission")
	}

	if err := env.a.p.DefineRoleChecked(ctx, "admin", Role{Name: "moderator", Level: 1, Permissions: []string{"user:ping"}}); err != nil {
		t.Fatalf("downgrade DefineRoleChecked: %v", err)
	}
	if env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B kept stale revoked permission after downgrade")
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:ping") {
		t.Fatal("account B did not observe downgraded permission")
	}
}

// TestPermissionDeleteRoleCleansTenantAssignments598 覆盖 #598：
// 账号 A 删除角色时必须清理租户共享存储中所有主体的分配（含 A 尚未缓存的
// 其他账号主体），并让已缓存的账号 B 与引用该角色的本地 raw 分配停止授权。
func TestPermissionDeleteRoleCleansTenantAssignments598(t *testing.T) {
	ctx := context.Background()
	env := newLinkedRoleEnv(t, nil)
	graph := env.hub.Graph("t")
	user2, err := graph.Link(ctx, "t", "", identity.Link{Platform: "p", Account: "b", UID: "u9"})
	if err != nil {
		t.Fatalf("Link u9: %v", err)
	}

	if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := env.a.p.AssignRoleChecked(ctx, "admin", env.user.ID, "moderator"); err != nil {
		t.Fatalf("AssignRoleChecked user1: %v", err)
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B did not load shared role before delete")
	}
	// 账号 B 分配另一个主体（A 从未同步过该主体）以及账号本地 raw UID。
	if err := env.b.p.AssignRoleChecked(ctx, "admin", user2.ID, "moderator"); err != nil {
		t.Fatalf("AssignRoleChecked user2 in B: %v", err)
	}
	if err := env.b.p.AssignRole(ctx, "braw", "moderator"); err != nil {
		t.Fatalf("AssignRole braw in B: %v", err)
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "braw"), "user:mute") {
		t.Fatal("account B local raw assignment not authorized before delete")
	}

	if err := env.a.p.DeleteRoleChecked(ctx, "admin", "moderator"); err != nil {
		t.Fatalf("DeleteRoleChecked: %v", err)
	}
	shared, ok := env.hub.SharedStore("t")
	if !ok {
		t.Fatal("shared store missing")
	}
	for _, subject := range []string{env.user.ID, user2.ID} {
		raw, err := shared.Get(ctx, namespace, rolesKeyPrefix+subject)
		if err == nil && strings.Contains(string(raw), "moderator") {
			t.Fatalf("shared assignment for %s still references deleted role: %s", subject, raw)
		}
		if err != nil && !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("get shared assignment for %s: %v", subject, err)
		}
	}
	if env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B still authorized deleted role for linked user2")
	}
	if env.b.p.HasRole(user2.ID, "moderator") {
		t.Fatal("account B still reports assignment to deleted role for user2")
	}
	if env.b.p.Authorize(ctx, idEvent("b", "u9"), "user:mute") {
		t.Fatal("account B still authorized deleted role for subject u9")
	}
	if env.b.p.Authorize(ctx, idEvent("b", "braw"), "user:mute") {
		t.Fatal("account B local raw assignment still authorized deleted role")
	}
	if _, ok := env.b.p.RoleLevel("moderator"); ok {
		t.Fatal("account B role cache still contains deleted role")
	}
}

// TestPermissionSharedRoleStoreFaultsFailClosed598 覆盖 #598：
// 共享角色存储读取失败或记录损坏时，账号 B 必须 fail closed 清除已缓存的
// 共享角色定义，不能继续用旧缓存授权；后端恢复后重新加载。
func TestPermissionSharedRoleStoreFaultsFailClosed598(t *testing.T) {
	ctx := context.Background()
	faults := &roleFaultStore{Store: state.NewMemory()}
	env := newLinkedRoleEnv(t, faults)
	if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := env.a.p.AssignRoleChecked(ctx, "admin", env.user.ID, "moderator"); err != nil {
		t.Fatalf("AssignRoleChecked: %v", err)
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B did not load shared role")
	}

	faults.setMode("fail")
	if env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("role store read failure kept stale cached role permission")
	}
	faults.setMode("")
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B did not recover shared role after store recovery")
	}

	faults.setMode("corrupt")
	if env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("corrupt shared role record kept stale cached permission")
	}
	faults.setMode("")
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B did not recover valid shared role after corruption cleared")
	}
}

// TestPermissionCodeRedeemAssignsResolvedSubject598 覆盖 #598：
// 关联身份下的普通成员兑换角色邀请码必须把角色写入解析后的主体/共享存储，
// 使所有关联账号一致授权；审计/使用记录目标同样使用解析后的主体。
func TestPermissionCodeRedeemAssignsResolvedSubject598(t *testing.T) {
	ctx := context.Background()
	env := newLinkedRoleEnv(t, nil)
	if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	record, err := env.a.p.createCode(ctx, "admin", "moderator", time.Hour)
	if err != nil {
		t.Fatalf("createCode: %v", err)
	}
	reply := processText(t, env.a.eng, makeEvent("u1", event.GroupRoleMember, "/perm code redeem "+record.Code))
	if reply != "已兑换角色 moderator。" {
		t.Fatalf("redeem reply = %q", reply)
	}
	if !env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("account A did not authorize redeemed role for u1")
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B did not authorize redeemed role for linked u2")
	}
	if env.a.p.HasRole("u1", "moderator") {
		t.Fatal("redeemed role was assigned to raw platform UID in account A")
	}
	if !env.a.p.HasRole(env.user.ID, "moderator") {
		t.Fatal("redeemed role not assigned to resolved shared subject")
	}
	raw, err := env.a.p.store.Get(ctx, namespace, codeKeyPrefix+record.Code)
	if err != nil {
		t.Fatalf("get used code: %v", err)
	}
	var stored RoleCode
	if err := jsonx.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("unmarshal used code: %v", err)
	}
	if stored.UsedBy != env.user.ID {
		t.Fatalf("code UsedBy = %q, want resolved subject %q", stored.UsedBy, env.user.ID)
	}
}

// TestPermissionConcurrentRoleUpdateAndAuthorize598 覆盖 #598 并发安全：
// 账号 A 并发更新共享角色定义与账号 B 并发授权不得产生数据竞争或最终陈旧授权。
func TestPermissionConcurrentRoleUpdateAndAuthorize598(t *testing.T) {
	ctx := context.Background()
	env := newLinkedRoleEnv(t, nil)
	if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := env.a.p.AssignRoleChecked(ctx, "admin", env.user.ID, "moderator"); err != nil {
		t.Fatalf("AssignRoleChecked: %v", err)
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("warm authorization failed")
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for i := range 20 {
			perms := []string{"user:mute"}
			if i%2 == 1 {
				perms = []string{"user:ping"}
			}
			if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: perms}); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for range 50 {
			_ = env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute")
			_ = env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:ping")
		}
	}()
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent define: %v", err)
	}
	if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1}); err != nil {
		t.Fatalf("final downgrade: %v", err)
	}
	if env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") || env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:ping") {
		t.Fatal("account B retained permission after final role downgrade")
	}
}
