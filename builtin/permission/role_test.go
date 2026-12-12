package permission

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func roleEvent(user string) event.Event {
	return event.Event{Sender: event.User{ID: user}}
}

func newRolePlugin() *Plugin {
	return &Plugin{
		store:     state.NewMemory(),
		owners:    map[string]bool{"boss": true},
		admins:    map[string]bool{"mod": true},
		trusted:   map[string]bool{"friend": true},
		grants:    make(map[string]map[string]bool),
		roles:     make(map[string]Role),
		userRoles: make(map[string]map[string]bool),
	}
}

func TestRoleDefineListDelete(t *testing.T) {
	ctx := context.Background()
	p := newRolePlugin()
	if err := p.DefineRole(ctx, Role{
		Name:        "ops",
		Level:       1,
		Permissions: []string{"command:*", "command:*", " chat-admin "},
	}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	level, ok := p.RoleLevel("ops")
	if !ok || level != 1 {
		t.Fatalf("RoleLevel = %d, %v", level, ok)
	}
	role, ok := p.lookupRole("ops")
	if !ok || strings.Join(role.Permissions, ",") != "chat-admin,command:*" {
		t.Fatalf("role permissions = %v", role.Permissions)
	}
	if !strings.Contains(p.DescribeRoles(), "ops(等级 1)") {
		t.Fatalf("DescribeRoles = %q", p.DescribeRoles())
	}

	if err := p.AssignRole(ctx, "u1", "ops"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	if !p.HasRole("u1", "ops") {
		t.Fatal("role assignment missing")
	}
	if !p.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("role wildcard should authorize command")
	}
	if !p.Authorize(ctx, roleEvent("u1"), permChatAdmin) {
		t.Fatal("role should authorize chat-admin")
	}
	if p.Authorize(ctx, roleEvent("u1"), "admin") {
		t.Fatal("level 1 role must not authorize admin")
	}

	if err := p.DeleteRole(ctx, "ops"); err != nil {
		t.Fatalf("DeleteRole: %v", err)
	}
	if _, ok := p.RoleLevel("ops"); ok {
		t.Fatal("role should be deleted")
	}
	if p.HasRole("u1", "ops") {
		t.Fatal("role assignment should be removed with the role")
	}
	if p.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("deleted role must not authorize")
	}
	if err := p.DeleteRole(ctx, "ops"); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("second delete err = %v", err)
	}
	if err := p.DeleteRole(ctx, "admin"); !errors.Is(err, ErrRoleReserved) {
		t.Fatalf("builtin delete err = %v", err)
	}
}

func TestRoleConfigShapes(t *testing.T) {
	list, err := parseRolesConfig([]any{
		map[string]any{
			"name":        "auditor",
			"level":       1,
			"permissions": []any{"message:delete", "user:mute"},
		},
		map[string]any{"name": "reader", "level": 0, "permissions": "query:*"},
	})
	if err != nil {
		t.Fatalf("list config: %v", err)
	}
	if list["auditor"].Level != 1 || len(list["auditor"].Permissions) != 2 {
		t.Fatalf("auditor = %+v", list["auditor"])
	}
	if got := strings.Join(list["reader"].Permissions, ","); got != "query:*" {
		t.Fatalf("reader permissions = %q", got)
	}

	mapped, err := parseRolesConfig(map[string]any{
		"ops":     map[string]any{"level": 1, "permissions": "command:*"},
		"level0":  map[string]any{"level": 0},
		"scalar":  2,
		"stringy": "1",
	})
	if err != nil {
		t.Fatalf("map config: %v", err)
	}
	if mapped["ops"].Level != 1 || mapped["level0"].Level != 0 ||
		mapped["scalar"].Level != 2 || mapped["stringy"].Level != 1 {
		t.Fatalf("mapped config = %+v", mapped)
	}

	if _, err := parseRolesConfig(map[string]any{"owner": map[string]any{"level": 3}}); !errors.Is(err, ErrRoleReserved) {
		t.Fatalf("builtin config err = %v", err)
	}
	if _, err := parseRolesConfig(map[string]any{"bad": map[string]any{"level": -1}}); err == nil {
		t.Fatal("negative level should fail")
	}
}

func TestRoleConfigAuthorization(t *testing.T) {
	eng, h := newPermissionHost(t, map[string]any{
		"admins": []any{"mod"},
		"roles": map[string]any{
			"ops": map[string]any{"level": 1, "permissions": []any{"command:*"}},
		},
	})
	inst, _ := h.Get("permission")
	p := inst.(*Plugin)
	if err := p.AssignRole(context.Background(), "u1", "ops"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	if !p.Authorize(context.Background(), roleEvent("u1"), "command:weather") {
		t.Fatal("configured role should authorize")
	}
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm role assign u2 ops")); !strings.Contains(got, "已授予") {
		t.Fatalf("assign reply = %q", got)
	}
	if !p.HasRole("u2", "ops") {
		t.Fatal("u2 should receive configured role")
	}
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm roles")); !strings.Contains(got, "ops") {
		t.Fatalf("roles alias = %q", got)
	}
}

func TestRoleEscalationDenied(t *testing.T) {
	ctx := context.Background()
	p := newRolePlugin()

	// admin 不能定义 owner 级角色。
	if err := p.DefineRoleChecked(ctx, "mod", Role{Name: "root", Level: rankOwner}); !errors.Is(err, ErrRoleLevel) {
		t.Fatalf("define level 3 err = %v", err)
	}
	// admin 不能定义含全局通配或 owner 通配的角色，即使等级为 1。
	if err := p.DefineRoleChecked(ctx, "mod", Role{Name: "star", Level: 1, Permissions: []string{"*"}}); !errors.Is(err, ErrRolePermission) {
		t.Fatalf("define wildcard err = %v", err)
	}
	if err := p.DefineRoleChecked(ctx, "mod", Role{Name: "ownerwild", Level: 1, Permissions: []string{"owner:*"}}); !errors.Is(err, ErrRolePermission) {
		t.Fatalf("define owner:* err = %v", err)
	}
	if _, ok := p.RoleLevel("star"); ok {
		t.Fatal("denied role definition must not be stored")
	}

	// owner 可以定义 owner 级角色和全局通配角色。
	if err := p.DefineRoleChecked(ctx, "boss", Role{Name: "root", Level: rankOwner, Permissions: []string{"admin"}}); err != nil {
		t.Fatalf("owner define level 3: %v", err)
	}
	if err := p.DefineRoleChecked(ctx, "boss", Role{Name: "star", Level: 1, Permissions: []string{"*"}}); err != nil {
		t.Fatalf("owner define wildcard: %v", err)
	}
	// admin 不能把 owner 定义的 * 角色改写成同名低权限角色。
	if err := p.DefineRoleChecked(ctx, "mod", Role{Name: "star", Level: 1, Permissions: []string{"command:*"}}); !errors.Is(err, ErrRolePermission) {
		t.Fatalf("admin redefine wildcard err = %v", err)
	}
	if role, _ := p.lookupRole("star"); len(role.Permissions) != 1 || role.Permissions[0] != "*" {
		t.Fatalf("star role was modified: %+v", role)
	}

	// admin 不能分配 owner 内置角色、owner 级角色或含 * 的角色。
	if err := p.AssignRoleChecked(ctx, "mod", "u1", "owner"); !errors.Is(err, ErrRoleLevel) {
		t.Fatalf("assign owner err = %v", err)
	}
	if err := p.AssignRoleChecked(ctx, "mod", "u1", "root"); !errors.Is(err, ErrRoleLevel) {
		t.Fatalf("assign level 3 err = %v", err)
	}
	if err := p.AssignRoleChecked(ctx, "mod", "u1", "star"); !errors.Is(err, ErrRolePermission) {
		t.Fatalf("assign wildcard err = %v", err)
	}
	if err := p.DefineRoleChecked(ctx, "boss", Role{Name: "ownerwild", Level: 1, Permissions: []string{"owner:*"}}); err != nil {
		t.Fatalf("owner define owner:*: %v", err)
	}
	if err := p.AssignRoleChecked(ctx, "mod", "u1", "ownerwild"); !errors.Is(err, ErrRolePermission) {
		t.Fatalf("assign owner:* err = %v", err)
	}
	if p.HasRole("u1", "star") {
		t.Fatal("denied assignment must not be stored")
	}

	// owner 可以分配以上角色。
	for _, role := range []string{"owner", "root", "star"} {
		if err := p.AssignRoleChecked(ctx, "boss", "u1", role); err != nil {
			t.Fatalf("owner assign %s: %v", role, err)
		}
	}
	if !p.Authorize(ctx, roleEvent("u1"), "owner") {
		t.Fatal("assigned wildcard should authorize owner")
	}

	// admin 不能撤销 owner 级角色，也不能修改 owner 级用户。
	if err := p.RevokeRoleChecked(ctx, "mod", "u1", "root"); !errors.Is(err, ErrRoleLevel) {
		t.Fatalf("admin revoke owner role err = %v", err)
	}
	if err := p.AssignRoleChecked(ctx, "mod", "boss", "admin"); !errors.Is(err, ErrRoleLevel) {
		t.Fatalf("admin modify owner err = %v", err)
	}
	// owner 可以清理。
	if err := p.RevokeRoleChecked(ctx, "boss", "u1", "star"); err != nil {
		t.Fatalf("owner revoke star: %v", err)
	}
	if p.HasRole("u1", "star") {
		t.Fatal("star role should be revoked")
	}
}

func TestRoleAssignRevokePersistsAcrossReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	openHost := func(st state.Store) (*plugin.Host, *Plugin) {
		t.Helper()
		reg := plugin.NewRegistry()
		if err := reg.Register(New); err != nil {
			t.Fatalf("Register: %v", err)
		}
		h, err := plugin.NewHost(plugin.HostConfig{
			Scope: plugin.ScopeAccount, Account: &account, Registry: reg, State: st, Engine: engine.New(),
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		inst, _ := h.Get("permission")
		return h, inst.(*Plugin)
	}

	h1, p1 := openHost(store)
	ctx := context.Background()
	if err := p1.DefineRole(ctx, Role{Name: "ops", Level: 1, Permissions: []string{"command:*"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := p1.AssignRole(ctx, "u1", "ops"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	_ = h1.Stop(ctx)

	store2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	h2, p2 := openHost(store2)
	defer h2.Stop(ctx)
	if !p2.HasRole("u1", "ops") {
		t.Fatal("role assignment did not persist")
	}
	if level, ok := p2.RoleLevel("ops"); !ok || level != 1 {
		t.Fatalf("role definition did not persist: %d %v", level, ok)
	}
	if !p2.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("persisted role should authorize")
	}
	if err := p2.RevokeRole(ctx, "u1", "ops"); err != nil {
		t.Fatalf("RevokeRole: %v", err)
	}
	_ = h2.Stop(ctx)

	store3, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen2: %v", err)
	}
	h3, p3 := openHost(store3)
	defer h3.Stop(ctx)
	if p3.HasRole("u1", "ops") {
		t.Fatal("role revocation did not persist")
	}
	if p3.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("revoked role must not authorize after reload")
	}
}

// TestImportedRoleAuthorization 覆盖 importer 写入的 role:<name> 与
// roles:<user> 在插件启动后产生预期的授权结果。
func TestImportedRoleAuthorization(t *testing.T) {
	store := state.NewMemory()
	ctx := context.Background()
	roleRaw, err := jsonx.Marshal(Role{
		Name:        "moderator",
		Level:       1,
		Permissions: []string{"chat-admin", "message:delete"},
	})
	if err != nil {
		t.Fatalf("marshal role: %v", err)
	}
	if err := store.Put(ctx, namespace, "role:moderator", roleRaw); err != nil {
		t.Fatalf("put role: %v", err)
	}
	rolesRaw, err := jsonx.Marshal([]string{"moderator"})
	if err != nil {
		t.Fatalf("marshal roles: %v", err)
	}
	if err := store.Put(ctx, namespace, "roles:u1", rolesRaw); err != nil {
		t.Fatalf("put roles: %v", err)
	}
	grantsRaw, err := jsonx.Marshal([]string{"command:weather"})
	if err != nil {
		t.Fatalf("marshal grants: %v", err)
	}
	if err := store.Put(ctx, namespace, "user:u1", grantsRaw); err != nil {
		t.Fatalf("put grants: %v", err)
	}

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, State: store, Engine: engine.New(),
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(ctx)
	inst, _ := h.Get("permission")
	p := inst.(*Plugin)
	if !p.HasRole("u1", "moderator") {
		t.Fatal("imported role assignment missing")
	}
	for _, perm := range []string{"chat-admin", "message:delete", "command:weather"} {
		if !p.Authorize(ctx, roleEvent("u1"), perm) {
			t.Fatalf("imported role/direct grant should authorize %q", perm)
		}
	}
	for _, perm := range []string{"admin", "owner", "message:pin"} {
		if p.Authorize(ctx, roleEvent("u1"), perm) {
			t.Fatalf("imported role must not authorize %q", perm)
		}
	}
}

func TestRoleResourceWildcard(t *testing.T) {
	ctx := context.Background()
	p := newRolePlugin()
	if err := p.DefineRole(ctx, Role{
		Name:        "weather",
		Level:       0,
		Permissions: []string{"command:weather:*"},
	}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := p.AssignRole(ctx, "u1", "weather"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	if !p.Authorize(ctx, roleEvent("u1"), "command:weather:run") {
		t.Fatal("resource:* should match action")
	}
	if !p.Authorize(ctx, roleEvent("u1"), "command:weather") {
		t.Fatal("resource:* should match resource itself")
	}
	if p.Authorize(ctx, roleEvent("u1"), "command:music") {
		t.Fatal("resource:* must not leak to another resource")
	}
}

func TestPermRoleCommandEscalation(t *testing.T) {
	eng, h := newPermissionHost(t, map[string]any{
		"owners": []any{"boss"},
		"admins": []any{"mod"},
	})
	inst, _ := h.Get("permission")
	p := inst.(*Plugin)

	// admin 可以定义低于自身等级的角色。
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm role define ops 1 command:*")); !strings.Contains(got, "已定义角色 ops") {
		t.Fatalf("define reply = %q", got)
	}
	if level, ok := p.RoleLevel("ops"); !ok || level != 1 {
		t.Fatalf("ops level = %d %v", level, ok)
	}
	// admin 不能定义等级 3。
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm role define root 3 command:*")); !strings.Contains(got, "定义角色失败") {
		t.Fatalf("define level 3 reply = %q", got)
	}
	if _, ok := p.RoleLevel("root"); ok {
		t.Fatal("admin must not define level 3 role")
	}
	// admin 不能定义含 * 的角色。
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm role define star 1 *")); !strings.Contains(got, "定义角色失败") {
		t.Fatalf("define star reply = %q", got)
	}
	if _, ok := p.RoleLevel("star"); ok {
		t.Fatal("admin must not define wildcard role")
	}
	// owner 可以定义。
	if got := processText(t, eng, makeEvent("boss", event.GroupRoleMember, "/perm role define star 1 *")); !strings.Contains(got, "已定义角色 star") {
		t.Fatalf("owner define star reply = %q", got)
	}
	// admin 不能分配含 * 的角色，也不能分配 owner。
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm role assign u1 star")); !strings.Contains(got, "操作角色失败") {
		t.Fatalf("assign star reply = %q", got)
	}
	if p.HasRole("u1", "star") {
		t.Fatal("admin must not assign wildcard role")
	}
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm role assign u1 owner")); !strings.Contains(got, "操作角色失败") {
		t.Fatalf("assign owner reply = %q", got)
	}
	// owner 可以分配，并通过 role list/roles 查看。
	if got := processText(t, eng, makeEvent("boss", event.GroupRoleMember, "/perm role assign u1 star")); !strings.Contains(got, "已授予") {
		t.Fatalf("owner assign reply = %q", got)
	}
	if !p.HasRole("u1", "star") {
		t.Fatal("owner assignment missing")
	}
	if !p.Authorize(context.Background(), roleEvent("u1"), "owner") {
		t.Fatal("assigned wildcard role should authorize owner")
	}
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm role list")); !strings.Contains(got, "ops") || !strings.Contains(got, "star") {
		t.Fatalf("role list = %q", got)
	}
	// admin 不能删除含 * 的角色，owner 可以。
	if got := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm role delete star")); !strings.Contains(got, "删除角色失败") {
		t.Fatalf("admin delete star reply = %q", got)
	}
	if got := processText(t, eng, makeEvent("boss", event.GroupRoleMember, "/perm role delete star")); !strings.Contains(got, "已删除角色 star") {
		t.Fatalf("owner delete star reply = %q", got)
	}
	if _, ok := p.RoleLevel("star"); ok {
		t.Fatal("star should be deleted")
	}
	if p.HasRole("u1", "star") {
		t.Fatal("deleting role should remove assignments")
	}
}
