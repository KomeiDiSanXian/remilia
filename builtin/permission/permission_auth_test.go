package permission

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type captureEmitter struct{ effects []effect.Effect }

func (c *captureEmitter) Emit(_ context.Context, e effect.Effect) error {
	c.effects = append(c.effects, e)
	return nil
}

func makeEvent(user string, role event.GroupRole, text string) event.Event {
	return event.Event{
		ID: "ev-1", DedupKey: "dd-1", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "g1", IsGroup: true},
		Sender:   event.User{ID: user, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func TestAuthorizeSemantics(t *testing.T) {
	p := &Plugin{
		owners:  map[string]bool{"boss": true},
		admins:  map[string]bool{"mod": true},
		trusted: map[string]bool{"friend": true},
		grants:  map[string]map[string]bool{"helper": {"group.*": true}},
	}
	cases := []struct {
		name    string
		ev      event.Event
		perms   []string
		allowed bool
	}{
		{"owner", makeEvent("boss", event.GroupRoleMember, ""), []string{"admin"}, true},
		{"admin satisfies trusted", makeEvent("mod", event.GroupRoleMember, ""), []string{"trusted"}, true},
		{"trusted cannot admin", makeEvent("friend", event.GroupRoleMember, ""), []string{"admin"}, false},
		// #217：群角色只授予 chat-admin，不能提升为账号级 admin/owner。
		{"group admin is chat-admin", makeEvent("stranger", event.GroupRoleAdmin, ""), []string{permChatAdmin}, true},
		{"group owner is chat-admin", makeEvent("stranger", event.GroupRoleOwner, ""), []string{permChatAdmin}, true},
		{"group admin cannot admin", makeEvent("stranger", event.GroupRoleAdmin, ""), []string{"admin"}, false},
		{"group owner cannot owner", makeEvent("stranger", event.GroupRoleOwner, ""), []string{"owner"}, false},
		{"member is not chat-admin", makeEvent("stranger", event.GroupRoleMember, ""), []string{permChatAdmin}, false},
		{"configured admin satisfies chat-admin", makeEvent("mod", event.GroupRoleMember, ""), []string{permChatAdmin}, true},
		{"configured owner satisfies chat-admin", makeEvent("boss", event.GroupRoleMember, ""), []string{permChatAdmin}, true},
		{"wildcard grant", makeEvent("helper", event.GroupRoleMember, ""), []string{"group.ban"}, true},
		{"wildcard does not cross", makeEvent("helper", event.GroupRoleMember, ""), []string{"admin"}, false},
		{"self denied", event.Event{Sender: event.User{ID: "boss", IsSelf: true}}, []string{"admin"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.Authorize(context.Background(), tc.ev, tc.perms...); got != tc.allowed {
				t.Fatalf("Authorize = %v, want %v", got, tc.allowed)
			}
		})
	}
}

func TestGrantPersistsAcrossReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	newHost := func() *plugin.Host {
		t.Helper()
		reg := plugin.NewRegistry()
		if err := reg.Register(New); err != nil {
			t.Fatalf("Register: %v", err)
		}
		eng := engine.New()
		h, err := plugin.NewHost(plugin.HostConfig{
			Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: store,
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		return h
	}
	h1 := newHost()
	inst, _ := h1.Get("permission")
	p1 := inst.(*Plugin)
	if err := p1.Grant(context.Background(), "u1", "admin"); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	_ = h1.Stop(context.Background())

	store2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register2: %v", err)
	}
	h2, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, State: store2,
	})
	if err != nil {
		t.Fatalf("NewHost2: %v", err)
	}
	if err := h2.Start(context.Background()); err != nil {
		t.Fatalf("Start2: %v", err)
	}
	defer h2.Stop(context.Background())
	inst2, _ := h2.Get("permission")
	if !inst2.(*Plugin).Has("u1", "admin") {
		t.Fatal("grant did not persist")
	}
}

func TestPermCommandFlow(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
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
	defer h.Stop(context.Background())
	if err := eng.Validate(); err != nil {
		t.Fatalf("engine definitions: %v", err)
	}

	em := &captureEmitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, makeEvent("mod", event.GroupRoleMember, "/perm grant u1 admin")); err != nil {
		t.Fatalf("Process grant: %v", err)
	}
	inst, _ := h.Get("permission")
	if !inst.(*Plugin).Has("u1", "admin") {
		t.Fatal("grant command did not persist")
	}
	if len(em.effects) != 1 {
		t.Fatalf("effects = %d", len(em.effects))
	}

	em.effects = nil
	if err := eng.Process(ctx, makeEvent("stranger", event.GroupRoleMember, "/perm grant u2 admin")); err != nil {
		t.Fatalf("Process denied: %v", err)
	}
	if len(em.effects) != 1 {
		t.Fatalf("denied effects = %d", len(em.effects))
	}
	if inst.(*Plugin).Has("u2", "admin") {
		t.Fatal("unauthorized grant must not apply")
	}
}
