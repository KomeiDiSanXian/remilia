package permission

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func idEvent(account, sender string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: account,
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: sender},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "hello"}},
	}
}

// newIdentityPermissionHost 启动 permission，并按需注入身份解析器。
func newIdentityPermissionHost(t *testing.T, resolver identity.Resolver, st state.Store) *Plugin {
	t.Helper()
	return newIdentityPermissionInstance(t, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, resolver, st)
}

func newIdentityPermissionInstance(t *testing.T, account identity.AccountRef, resolver identity.Resolver, st state.Store) *Plugin {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if st == nil {
		st = state.NewMemory()
	}
	services := map[string]any{}
	if resolver != nil {
		services["identity"] = resolver
	}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   engine.New(),
		State:    st,
		Services: services,
		Config:   map[string]map[string]any{"permission": {"admins": []any{"admin"}}},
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
	return inst.(*Plugin)
}

func TestPermissionLinkedAccountsShareRole(t *testing.T) {
	ctx := context.Background()
	hub := identity.NewHub(state.NewMemory())
	graph := hub.Graph("t")
	user, err := graph.Link(ctx, "t", "", identity.Link{Platform: "p", Account: "a", UID: "u1"})
	if err != nil {
		t.Fatalf("Link u1: %v", err)
	}
	if _, err := graph.Link(ctx, "t", user.ID, identity.Link{Platform: "p", Account: "b", UID: "u2"}); err != nil {
		t.Fatalf("Link u2: %v", err)
	}
	p := newIdentityPermissionHost(t, hub, nil)
	if err := p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := p.AssignRoleChecked(ctx, "admin", user.ID, "moderator"); err != nil {
		t.Fatalf("AssignRoleChecked: %v", err)
	}
	if got := p.Subject(idEvent("a", "u1")); got != user.ID {
		t.Fatalf("Subject(u1) = %q, want %q", got, user.ID)
	}
	for _, ev := range []event.Event{idEvent("a", "u1"), idEvent("b", "u2")} {
		if !p.Authorize(ctx, ev, "user:mute") {
			t.Fatalf("linked account %s/%s did not share role", ev.Account, ev.Sender.ID)
		}
	}

	// 未注入解析器时保持旧行为：只有被显式分配角色的原始 UID 生效。
	plain := newIdentityPermissionHost(t, nil, nil)
	if err := plain.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := plain.AssignRoleChecked(ctx, "admin", "u1", "moderator"); err != nil {
		t.Fatalf("AssignRoleChecked: %v", err)
	}
	if plain.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("without resolver, u2 must not inherit u1's role")
	}
}

func TestPermissionUnlinkKeepsPlatformLocalState(t *testing.T) {
	ctx := context.Background()
	st := state.NewMemory()
	hub := identity.NewHub(st)
	graph := hub.Graph("t")
	user, err := graph.Link(ctx, "t", "", identity.Link{Platform: "p", Account: "a", UID: "u1"})
	if err != nil {
		t.Fatalf("Link u1: %v", err)
	}
	second, err := graph.Link(ctx, "t", user.ID, identity.Link{Platform: "p", Account: "b", UID: "u2"})
	if err != nil {
		t.Fatalf("Link u2: %v", err)
	}
	p := newIdentityPermissionHost(t, hub, st)
	if err := p.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if err := p.AssignRoleChecked(ctx, "admin", user.ID, "moderator"); err != nil {
		t.Fatalf("AssignRoleChecked: %v", err)
	}
	// 平台本地直接授权（原始 UID），不属于身份图数据。
	if err := p.Grant(ctx, "u1", "admin"); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	if !p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("u2 should share the linked role before unlink")
	}

	var secondLink identity.Link
	for _, link := range second.Links {
		if link.Account == "b" {
			secondLink = link
		}
	}
	if _, err := graph.Unlink(ctx, "t", user.ID, secondLink); err != nil {
		t.Fatalf("Unlink u2: %v", err)
	}
	if p.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("cross-account role must disappear after unlink")
	}
	if !p.Authorize(ctx, idEvent("a", "u1"), "admin") {
		t.Fatal("platform-local grant must survive unlink")
	}

	if err := graph.Erase(ctx, "t", user.ID); err != nil {
		t.Fatalf("Erase: %v", err)
	}
	if p.Authorize(ctx, idEvent("a", "u1"), "user:mute") {
		t.Fatal("subject role must be unreachable after erase")
	}
	if !p.Authorize(ctx, idEvent("a", "u1"), "admin") {
		t.Fatal("platform-local grant must survive erase")
	}
	if raw, err := st.Get(ctx, namespace, "user:u1"); err != nil || len(raw) == 0 {
		t.Fatalf("permission state for u1 was deleted: %q, %v", raw, err)
	}
}

func TestPermissionConfigAdminAliasIsLinked(t *testing.T) {
	ctx := context.Background()
	hub := identity.NewHub(state.NewMemory())
	graph := hub.Graph("t")
	user, err := graph.Link(ctx, "t", "", identity.Link{Platform: "p", Account: "a", UID: "admin"})
	if err != nil {
		t.Fatalf("Link admin: %v", err)
	}
	if _, err := graph.Link(ctx, "t", user.ID, identity.Link{Platform: "p", Account: "b", UID: "u2"}); err != nil {
		t.Fatalf("Link u2: %v", err)
	}
	p := newIdentityPermissionHost(t, hub, nil)
	// 配置里的账号级 admin 在关联后仍然通过主体生效。
	if !p.Authorize(ctx, idEvent("b", "u2"), "admin") {
		t.Fatal("linked subject of a configured admin should stay admin")
	}
}

// TestPermissionSharedSubjectStoreAcrossAccountInstances 验证两个账号插件实例
// （各自独立的账号本地状态）通过租户共享存储看到同一份主体角色。
func TestPermissionSharedSubjectStoreAcrossAccountInstances(t *testing.T) {
	ctx := context.Background()
	hub := identity.NewHub(state.NewMemory())
	graph := hub.Graph("t")
	user, err := graph.Link(ctx, "t", "", identity.Link{Platform: "p", Account: "a", UID: "u1"})
	if err != nil {
		t.Fatalf("Link u1: %v", err)
	}
	if _, err := graph.Link(ctx, "t", user.ID, identity.Link{Platform: "p", Account: "b", UID: "u2"}); err != nil {
		t.Fatalf("Link u2: %v", err)
	}
	hostA := newIdentityPermissionInstance(t, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, hub, state.NewMemory())
	hostB := newIdentityPermissionInstance(t, identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}, hub, state.NewMemory())

	if err := hostA.DefineRole(ctx, Role{Name: "moderator", Level: 1, Permissions: []string{"user:mute"}}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if hostB.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B must not see role before assignment")
	}
	if err := hostA.AssignRoleChecked(ctx, "admin", user.ID, "moderator"); err != nil {
		t.Fatalf("AssignRoleChecked: %v", err)
	}
	if !hostB.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B should see subject role written by account A")
	}
	if err := hostA.RevokeRoleChecked(ctx, "admin", user.ID, "moderator"); err != nil {
		t.Fatalf("RevokeRoleChecked: %v", err)
	}
	if hostB.Authorize(ctx, idEvent("b", "u2"), "user:mute") {
		t.Fatal("account B should see subject role revocation written by account A")
	}
}
