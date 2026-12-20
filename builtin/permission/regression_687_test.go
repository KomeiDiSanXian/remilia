package permission

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// sharedRoleFaultStore687 在共享角色 key 上注入读取失败/损坏或写入失败。
type sharedRoleFaultStore687 struct {
	state.Store
	mu         sync.Mutex
	mode       string
	failPut    string
	gets       map[string]int
	putFailure int
}

func (s *sharedRoleFaultStore687) setMode(mode string) {
	s.mu.Lock()
	s.mode = mode
	s.mu.Unlock()
}

func (s *sharedRoleFaultStore687) setFailPut(roleName string) {
	s.mu.Lock()
	s.failPut = roleName
	s.mu.Unlock()
}

func (s *sharedRoleFaultStore687) roleGetCount(roleName string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gets == nil {
		return 0
	}
	return s.gets[roleKeyPrefix+roleName]
}

func (s *sharedRoleFaultStore687) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	mode := s.mode
	if strings.HasPrefix(key, roleKeyPrefix) {
		if s.gets == nil {
			s.gets = make(map[string]int)
		}
		s.gets[key]++
	}
	s.mu.Unlock()
	if strings.HasPrefix(key, roleKeyPrefix) {
		switch mode {
		case "fail":
			return nil, errors.New("injected shared role read failure 687")
		case "corrupt":
			return []byte("{broken-shared-role-687"), nil
		}
	}
	return s.Store.Get(ctx, namespace, key)
}

func (s *sharedRoleFaultStore687) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	fail := s.failPut != "" && key == roleKeyPrefix+s.failPut
	if fail {
		s.putFailure++
	}
	s.mu.Unlock()
	if fail {
		return errors.New("injected shared role put failure 687")
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func seedSharedRole687(t *testing.T, hub *identity.Hub, role Role) {
	t.Helper()
	raw, err := jsonx.Marshal(role)
	if err != nil {
		t.Fatalf("marshal shared role %s: %v", role.Name, err)
	}
	seedSharedRoleRaw687(t, hub, role.Name, raw)
}

func seedSharedRoleRaw687(t *testing.T, hub *identity.Hub, name string, raw []byte) {
	t.Helper()
	shared := sharedStore686(t, hub)
	if err := shared.Put(context.Background(), namespace, roleKeyPrefix+name, raw); err != nil {
		t.Fatalf("seed shared role %s: %v", name, err)
	}
}

func seedSharedAssignment687(t *testing.T, hub *identity.Hub, subject string, names ...string) {
	t.Helper()
	raw, err := jsonx.Marshal(names)
	if err != nil {
		t.Fatalf("marshal shared assignment: %v", err)
	}
	shared := sharedStore686(t, hub)
	if err := shared.Put(context.Background(), namespace, rolesKeyPrefix+subject, raw); err != nil {
		t.Fatalf("seed shared assignment: %v", err)
	}
}

func seedLocalRole687(t *testing.T, store state.Store, role Role) {
	t.Helper()
	raw, err := jsonx.Marshal(role)
	if err != nil {
		t.Fatalf("marshal local role: %v", err)
	}
	if err := store.Put(context.Background(), namespace, roleKeyPrefix+role.Name, raw); err != nil {
		t.Fatalf("seed local role: %v", err)
	}
}

func sharedRaw687(t *testing.T, hub *identity.Hub, name string) []byte {
	t.Helper()
	shared := sharedStore686(t, hub)
	raw, err := shared.Get(context.Background(), namespace, roleKeyPrefix+name)
	if err != nil {
		t.Fatalf("get shared role %s: %v", name, err)
	}
	return raw
}

func assertRolePermissions687(t *testing.T, role Role, wantName string, wantLevel int, wantPerms []string) {
	t.Helper()
	if role.Name != wantName || role.Level != wantLevel || !slices.Equal(role.Permissions, wantPerms) {
		t.Fatalf("role = %+v, want name=%s level=%d permissions=%v", role, wantName, wantLevel, wantPerms)
	}
}

// assertConfigOpsRole687 触发所有角色刷新入口（ListRoles/RoleLevel/lookupRole/
// Authorize/refreshAllKnownRoles/refreshRole/refreshRolesForIDs）并断言 config
// 定义始终生效，陈旧共享角色不能提升权限。
func assertConfigOpsRole687(t *testing.T, p *Plugin, subject, account, uid string, wantPerms, allowed, denied []string) {
	t.Helper()
	ctx := context.Background()
	p.refreshAllKnownRoles(ctx)
	p.refreshRole(ctx, "ops")
	p.refreshRolesForIDs(ctx, []string{subject})

	var found Role
	ok := false
	for _, role := range p.ListRoles() {
		if role.Name == "ops" {
			found = role
			ok = true
		}
	}
	if !ok {
		t.Fatal("config role ops missing from ListRoles")
	}
	assertRolePermissions687(t, found, "ops", 1, wantPerms)

	level, ok := p.RoleLevel("ops")
	if !ok || level != 1 {
		t.Fatalf("RoleLevel(ops) = %d, %v; want 1, true", level, ok)
	}
	looked, ok := p.lookupRole("ops")
	if !ok {
		t.Fatal("lookupRole(ops) missing")
	}
	assertRolePermissions687(t, looked, "ops", 1, wantPerms)

	p.mu.RLock()
	origin := p.roleOriginLocked("ops")
	p.mu.RUnlock()
	if origin != roleOriginConfig {
		t.Fatalf("ops origin = %v, want roleOriginConfig", origin)
	}

	for _, perm := range allowed {
		if !p.Authorize(ctx, idEvent(account, uid), perm) {
			t.Fatalf("config role ops failed to authorize %q", perm)
		}
	}
	for _, perm := range denied {
		if p.Authorize(ctx, idEvent(account, uid), perm) {
			t.Fatalf("config role ops unexpectedly authorized %q (stale shared role leaked)", perm)
		}
	}
}

// TestPermissionConfigRolePriorityAcrossRefreshEntryPoints687 覆盖 #687：
// config 定义 ops 收紧后，即使存在陈旧/缺失/损坏共享 role:ops 或本地持久化
// 旧定义，所有刷新入口仍保持 config 定义并继续生效；共享原始字节不被刷新写回。
func TestPermissionConfigRolePriorityAcrossRefreshEntryPoints687(t *testing.T) {
	stale := Role{Name: "ops", Level: 3, Permissions: []string{"*"}}
	cases := []struct {
		name string
		seed func(t *testing.T, hub *identity.Hub, local state.Store, subject string)
	}{
		{
			name: "stale_shared_and_local",
			seed: func(t *testing.T, hub *identity.Hub, local state.Store, subject string) {
				seedSharedRole687(t, hub, stale)
				seedLocalRole687(t, local, stale)
				seedSharedAssignment687(t, hub, subject, "ops")
			},
		},
		{
			name: "missing_shared",
			seed: func(t *testing.T, hub *identity.Hub, local state.Store, subject string) {
				seedLocalRole687(t, local, stale)
				seedSharedAssignment687(t, hub, subject, "ops")
			},
		},
		{
			name: "corrupt_shared_at_startup",
			seed: func(t *testing.T, hub *identity.Hub, local state.Store, subject string) {
				seedSharedRoleRaw687(t, hub, "ops", []byte("{broken-ops-687"))
				seedLocalRole687(t, local, stale)
				seedSharedAssignment687(t, hub, subject, "ops")
			},
		},
	}
	cfgA := map[string]any{
		"admins": []any{"admin"},
		"roles": map[string]any{
			"ops": map[string]any{"level": 1, "permissions": []any{"ai.use"}},
		},
	}
	for _, backend := range sharedBackends686() {
		for _, tc := range cases {
			t.Run(backend.name+"/"+tc.name, func(t *testing.T) {
				fixture := backend.newStore(t)
				hub, user := linkSharedUsers686(t, fixture.store)
				localA := state.NewMemory()
				tc.seed(t, hub, localA, user.ID)
				env := startSharedAccountEnv686(t, hub, user, localA, nil, cfgA, nil)
				shared := sharedStore686(t, hub)
				ctx := context.Background()

				assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
					[]string{"ai.use"}, []string{"admin", "message:delete"})
				// 直接调用 invalidateSharedRole（缺失/损坏刷新共享同一入口）也不得删除 config 角色。
				env.a.p.invalidateSharedRole("ops", false)
				env.a.p.invalidateSharedRole("ops", true)
				assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
					[]string{"ai.use"}, []string{"admin", "message:delete"})

				// 刷新前后共享陈旧记录不被 config 角色写回或删除（只读刷新）。
				switch tc.name {
				case "stale_shared_and_local":
					raw := sharedRaw687(t, hub, "ops")
					wantRaw, err := jsonx.Marshal(stale)
					if err != nil {
						t.Fatalf("marshal stale: %v", err)
					}
					if string(raw) != string(wantRaw) {
						t.Fatalf("shared stale role mutated by refresh: %s, want %s", raw, wantRaw)
					}
				case "corrupt_shared_at_startup":
					if raw := sharedRaw687(t, hub, "ops"); string(raw) != "{broken-ops-687" {
						t.Fatalf("corrupt shared role overwritten: %q", raw)
					}
				}

				// 删除共享记录：config 角色不得被 invalidateSharedRole 删除。
				if err := shared.Delete(ctx, namespace, roleKeyPrefix+"ops"); err != nil && !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("delete shared role: %v", err)
				}
				assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
					[]string{"ai.use"}, []string{"admin", "message:delete"})

				// 损坏共享记录：fail closed 不得误删 config 角色或覆盖原字节。
				corrupt := []byte("{corrupt-ops-687-after-delete")
				seedSharedRoleRaw687(t, hub, "ops", corrupt)
				assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
					[]string{"ai.use"}, []string{"admin", "message:delete"})
				if raw := sharedRaw687(t, hub, "ops"); string(raw) != string(corrupt) {
					t.Fatalf("corrupt shared record changed: %q", raw)
				}

				// 再次写入陈旧有效共享记录：config 仍优先。
				seedSharedRole687(t, hub, stale)
				assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
					[]string{"ai.use"}, []string{"admin", "message:delete"})
			})
		}
	}
}

// TestPermissionConfigRolePrioritySharedOnlySemanticsAndFaults687 覆盖 #687：
// config 角色优先的同时，shared-only 角色仍能刷新/降级/删除、读取失败或损坏
// fail closed、写入失败回滚并在恢复后重新加载；config 角色不受这些故障影响。
func TestPermissionConfigRolePrioritySharedOnlySemanticsAndFaults687(t *testing.T) {
	ctx := context.Background()
	ringStore := &sharedRoleFaultStore687{Store: state.NewMemory()}
	hub, user := linkSharedUsers686(t, ringStore)
	stale := Role{Name: "ops", Level: 3, Permissions: []string{"admin"}}
	seedSharedRole687(t, hub, stale)
	seedSharedRole687(t, hub, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}})
	seedSharedAssignment687(t, hub, user.ID, "ops", "moderator")
	cfgA := map[string]any{
		"admins": []any{"admin"},
		"roles": map[string]any{
			"ops": map[string]any{"level": 1, "permissions": []any{"ai.use"}},
		},
	}
	env := startSharedAccountEnv686(t, hub, user, nil, nil, cfgA, nil)
	shared := sharedStore686(t, hub)
	sharedStale := sharedRaw687(t, hub, "ops")
	sharedModerator := sharedRaw687(t, hub, "moderator")

	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})
	if !env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("shared-only moderator role not applied")
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B did not load shared-only moderator role")
	}
	// config 角色的刷新入口不读取共享 role:ops（直接跳过）。
	beforeGet := ringStore.roleGetCount("ops")
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})
	if got := ringStore.roleGetCount("ops"); got != beforeGet {
		t.Fatalf("config role refresh read shared role:ops %d times, want 0", got-beforeGet)
	}
	if raw := sharedRaw687(t, hub, "ops"); string(raw) != string(sharedStale) {
		t.Fatalf("config-aware refresh mutated shared role:ops: %s", raw)
	}

	// 共享读失败：shared-only fail closed 移除缓存；config 角色保留。
	ringStore.setMode("fail")
	if env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("shared-only moderator survived shared read failure")
	}
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})
	if _, ok := env.a.p.RoleLevel("moderator"); ok {
		t.Fatal("shared-only moderator still present after read failure")
	}
	ringStore.setMode("")
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("shared-only moderator did not reload after transient read failure")
	}

	// 损坏共享记录：shared-only fail closed；config 角色不受影响。
	ringStore.setMode("corrupt")
	if env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("shared-only moderator survived corrupt shared record")
	}
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})
	if _, ok := env.a.p.RoleLevel("moderator"); ok {
		t.Fatal("shared-only moderator still present after corrupt record")
	}
	ringStore.setMode("")
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("shared-only moderator did not reload after corrupt record cleared")
	}

	// 共享角色定义写入失败：返回错误、共享旧定义不变、config 角色不变。
	ringStore.setFailPut("moderator")
	if err := env.b.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:ping"}}); err == nil {
		t.Fatal("DefineRole succeeded despite shared Put failure")
	}
	ringStore.setFailPut("")
	if raw := sharedRaw687(t, hub, "moderator"); string(raw) != string(sharedModerator) {
		t.Fatalf("failed shared role write changed stored definition: %s", raw)
	}
	if !env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") || env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:ping") {
		t.Fatal("failed shared role write changed effective permissions")
	}
	if err := env.b.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:ping"}}); err != nil {
		t.Fatalf("DefineRole retry after recovery: %v", err)
	}
	if env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") || !env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:ping") {
		t.Fatal("shared-only downgrade did not propagate after recovery")
	}
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})

	// 删除 shared-only 角色：清理租户分配但保留同主体其他角色（ops）与 config 定义。
	if err := env.a.p.DeleteRole(ctx, "moderator"); err != nil {
		t.Fatalf("DeleteRole moderator: %v", err)
	}
	if env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:ping") {
		t.Fatal("deleted shared-only role still authorized")
	}
	assertSharedSet686(t, shared, rolesKeyPrefix+user.ID, "ops")
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})

	// shared-only 角色重新添加后恢复生效；config 角色仍优先。
	seedSharedRole687(t, hub, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}})
	if err := env.b.p.AssignRole(ctx, user.ID, "moderator"); err != nil {
		t.Fatalf("AssignRole moderator after re-add: %v", err)
	}
	if !env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("re-added shared-only role did not become effective")
	}
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})
}

// TestPermissionConfigRolePriorityRestartConfigChanges687 覆盖 #687：
// 多账号共享租户存储，config 角色在共享角色被其他账号改写、共享删除、实例
// 重启/配置变更后仍优先；shared-only 角色更新/删除/重加正常传播。
func TestPermissionConfigRolePriorityRestartConfigChanges687(t *testing.T) {
	ctx := context.Background()
	hub, user := linkSharedUsers686(t, state.NewMemory())
	stale := Role{Name: "ops", Level: 3, Permissions: []string{"admin"}}
	seedSharedRole687(t, hub, stale)
	seedSharedRole687(t, hub, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}})
	seedSharedAssignment687(t, hub, user.ID, "ops", "moderator")

	cfgA := map[string]any{
		"admins": []any{"admin"},
		"roles": map[string]any{
			"ops": map[string]any{"level": 1, "permissions": []any{"ai.use", "message:delete"}},
		},
	}
	env := startSharedAccountEnv686(t, hub, user, nil, nil, cfgA, nil)
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use", "message:delete"},
		[]string{"ai.use", "message:delete"}, []string{"admin", "owner"})
	// B 没有 config，仍按共享定义看到旧 ops（shared-only 语义保持不变）。
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "admin") {
		t.Fatal("account B without config did not use shared ops definition")
	}

	// shared-only 降级通过共享传播到 B。
	if err := env.a.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:ping"}}); err != nil {
		t.Fatalf("DefineRole moderator downgrade: %v", err)
	}
	if env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("B retained stale moderator permission after downgrade")
	}
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "user:ping") {
		t.Fatal("B did not see downgraded moderator permission")
	}
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use", "message:delete"},
		[]string{"ai.use", "message:delete"}, []string{"admin", "owner"})

	// 删除 shared-only 角色清理主体分配但保留 ops 分配与 A config 角色。
	if err := env.a.p.DeleteRole(ctx, "moderator"); err != nil {
		t.Fatalf("DeleteRole moderator: %v", err)
	}
	shared := sharedStore686(t, hub)
	assertSharedSet686(t, shared, rolesKeyPrefix+user.ID, "ops")
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use", "message:delete"},
		[]string{"ai.use", "message:delete"}, []string{"admin", "owner"})

	// 重新添加并分配 shared-only 角色，A 仍可看到生效且 config 角色不变。
	if err := env.b.p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole moderator re-add: %v", err)
	}
	if err := env.b.p.AssignRole(ctx, user.ID, "moderator"); err != nil {
		t.Fatalf("AssignRole moderator re-add: %v", err)
	}
	if !env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("re-added moderator role not effective on A")
	}
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use", "message:delete"},
		[]string{"ai.use", "message:delete"}, []string{"admin", "owner"})

	// 另一账号运行时改写同名共享角色 ops 为宽权限：A 仍以 config 为准。
	if err := env.b.p.DefineRole(ctx, Role{Name: "ops", Level: 3, Permissions: []string{"*"}}); err != nil {
		t.Fatalf("B DefineRole ops broad: %v", err)
	}
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use", "message:delete"},
		[]string{"ai.use", "message:delete"}, []string{"admin", "owner"})
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "admin") {
		t.Fatal("B shared-only ops did not take shared broad definition")
	}

	// 模拟重启 + 配置收紧（移除 message:delete）：新实例仍优先 config，忽略共享宽角色与本地旧定义。
	localA2 := state.NewMemory()
	seedLocalRole687(t, localA2, stale)
	cfgA2 := map[string]any{
		"admins": []any{"admin"},
		"roles": map[string]any{
			"ops": map[string]any{"level": 1, "permissions": []any{"ai.use"}},
		},
	}
	a2 := startPermissionHostWithLocalStore686(t, hub, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, localA2, cfgA2)
	assertConfigOpsRole687(t, a2.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete", "owner"})

	// 之前无 config 的账号重启时新增 config 角色（config role added after shared use）。
	cfgB2 := map[string]any{
		"admins": []any{"admin"},
		"roles": map[string]any{
			"ops": map[string]any{"level": 1, "permissions": []any{"ai.use"}},
		},
	}
	b2 := startPermissionHostWithLocalStore686(t, hub, identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}, nil, cfgB2)
	assertConfigOpsRole687(t, b2.p, user.ID, "b", "u2", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete", "owner"})

	// 共享删除 ops 定义：config 账号仍保留并生效；无 config 的旧 B 实例 fail closed 移除。
	if err := shared.Delete(ctx, namespace, roleKeyPrefix+"ops"); err != nil && !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("delete shared ops: %v", err)
	}
	assertConfigOpsRole687(t, a2.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete", "owner"})
	assertConfigOpsRole687(t, b2.p, user.ID, "b", "u2", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete", "owner"})
	if _, ok := env.b.p.RoleLevel("ops"); ok {
		t.Fatal("shared-only ops on B was not removed after shared role deletion")
	}
	// 共享-only moderator 仍存在并继续生效，证明共享删除未影响其他角色。
	if !a2.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("shared-only moderator lost after deleting ops")
	}
}

// TestPermissionConfigRolePriorityConcurrentRefreshAndSharedUpdates687 覆盖 #687：
// config 角色刷新/授权与另一账号并发改写同名共享角色无数据竞争，且始终不会
// 用共享宽定义覆盖 config。
func TestPermissionConfigRolePriorityConcurrentRefreshAndSharedUpdates687(t *testing.T) {
	ctx := context.Background()
	hub, user := linkSharedUsers686(t, state.NewMemory())
	seedSharedRole687(t, hub, Role{Name: "ops", Level: 3, Permissions: []string{"*"}})
	seedSharedAssignment687(t, hub, user.ID, "ops")
	cfgA := map[string]any{
		"admins": []any{"admin"},
		"roles": map[string]any{
			"ops": map[string]any{"level": 1, "permissions": []any{"ai.use"}},
		},
	}
	env := startSharedAccountEnv686(t, hub, user, nil, nil, cfgA, nil)
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})

	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	recordErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	const rounds = 40
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for i := range rounds {
			env.a.p.refreshAllKnownRoles(ctx)
			env.a.p.refreshRole(ctx, "ops")
			env.a.p.refreshRolesForIDs(ctx, []string{user.ID})
			for _, role := range env.a.p.ListRoles() {
				if role.Name == "ops" {
					if role.Level != 1 || !slices.Equal(role.Permissions, []string{"ai.use"}) {
						recordErr(fmt.Errorf("round %d config ops overwritten: %+v", i, role))
					}
				}
			}
			if !env.a.p.Authorize(ctx, idEvent("a", "u1"), "ai.use") {
				recordErr(fmt.Errorf("round %d config ops no longer authorizes ai.use", i))
			}
			if env.a.p.Authorize(ctx, idEvent("a", "u1"), "admin") {
				recordErr(fmt.Errorf("round %d stale shared ops authorized admin", i))
			}
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := range rounds {
			if err := env.b.p.DefineRole(ctx, Role{Name: "ops", Level: 3, Permissions: []string{"*"}}); err != nil {
				recordErr(fmt.Errorf("round %d B DefineRole ops: %w", i, err))
				return
			}
		}
	}()
	close(start)
	wg.Wait()
	if firstErr != nil {
		t.Fatal(firstErr)
	}
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})
	// 共享存储确实被 B 写成宽定义，证明 A 的优先保护生效而非依赖共享陈旧值。
	sharedOps := sharedRaw687(t, hub, "ops")
	var stored Role
	if err := jsonx.Unmarshal(sharedOps, &stored); err != nil {
		t.Fatalf("unmarshal shared ops: %v", err)
	}
	if stored.Level != 3 || !slices.Equal(stored.Permissions, []string{"*"}) {
		t.Fatalf("shared ops = %+v, want B's broad definition", stored)
	}
	// 无 config 的 B 仍按共享定义生效（shared-only 传播保持）。
	if !env.b.p.Authorize(ctx, idEvent("b", "u2"), "admin") {
		t.Fatal("B did not observe shared broad ops definition")
	}
}

// TestPermissionConfigRolePriorityCanceledRefreshAndFaults687 覆盖 #687：
// 取消的共享读取不会删除当前 config 角色或留下部分缓存；恢复 context 后
// shared-only 角色重新加载，config 角色保持。
func TestPermissionConfigRolePriorityCanceledRefreshAndFaults687(t *testing.T) {
	ctx := context.Background()
	hub, user := linkSharedUsers686(t, state.NewMemory())
	seedSharedRole687(t, hub, Role{Name: "ops", Level: 3, Permissions: []string{"*"}})
	seedSharedRole687(t, hub, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}})
	seedSharedAssignment687(t, hub, user.ID, "ops", "moderator")
	cfgA := map[string]any{
		"admins": []any{"admin"},
		"roles": map[string]any{
			"ops": map[string]any{"level": 1, "permissions": []any{"ai.use"}},
		},
	}
	env := startSharedAccountEnv686(t, hub, user, nil, nil, cfgA, nil)
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})
	if !env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("shared-only moderator not effective before cancellation")
	}
	sharedOps := sharedRaw687(t, hub, "ops")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	env.a.p.refreshAllKnownRoles(canceled)
	env.a.p.refreshRole(canceled, "ops")
	env.a.p.refreshRolesForIDs(canceled, []string{user.ID})
	// Authorize 在取消 context 下会 fail closed 清共享主体缓存，但不得改写角色定义。
	_ = env.a.p.Authorize(canceled, idEvent("a", "u1"), "ai.use")

	var found Role
	ok := false
	for _, role := range env.a.p.ListRoles() {
		if role.Name == "ops" {
			found = role
			ok = true
		}
	}
	if !ok {
		t.Fatal("config role ops removed by canceled refresh")
	}
	assertRolePermissions687(t, found, "ops", 1, []string{"ai.use"})
	if level, ok := env.a.p.RoleLevel("ops"); !ok || level != 1 {
		t.Fatalf("RoleLevel(ops) after canceled refresh = %d, %v; want 1, true", level, ok)
	}
	if raw := sharedRaw687(t, hub, "ops"); string(raw) != string(sharedOps) {
		t.Fatalf("canceled refresh mutated shared ops: %s", raw)
	}
	// 取消导致的 shared-only 读失败 fail closed 后，正常 context 能重新加载；
	// config 角色在恢复后仍然优先并继续生效。
	assertConfigOpsRole687(t, env.a.p, user.ID, "a", "u1", []string{"ai.use"},
		[]string{"ai.use"}, []string{"admin", "message:delete"})
	if !env.a.p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("shared-only moderator did not reload after cancellation cleared")
	}
}
