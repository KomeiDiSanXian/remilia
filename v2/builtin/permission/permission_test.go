package permission

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestPermissionPlugin(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())
	inst, ok := h.Get("permission")
	if !ok {
		t.Fatal("permission instance missing")
	}
	p := inst.(*Plugin)
	if p.Has("u1", "admin") {
		t.Fatal("unexpected permission before grant")
	}
	p.Grant(context.Background(), "u1", "admin")
	if !p.Has("u1", "admin") {
		t.Fatal("permission should be granted")
	}
	p.Revoke(context.Background(), "u1", "admin")
	if p.Has("u1", "admin") {
		t.Fatal("permission should be revoked")
	}
}

func TestPermissionStateIsolatedPerAccount(t *testing.T) {
	registry := plugin.NewRegistry()
	if err := registry.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	newHost := func(account string) *plugin.Host {
		t.Helper()
		ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: account}
		h, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeAccount, Account: &ref, Registry: registry})
		if err != nil {
			t.Fatalf("NewHost %s: %v", account, err)
		}
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start %s: %v", account, err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		return h
	}
	h1 := newHost("a")
	h2 := newHost("b")
	inst1, _ := h1.Get("permission")
	inst2, _ := h2.Get("permission")
	p1 := inst1.(*Plugin)
	p2 := inst2.(*Plugin)
	p1.Grant(context.Background(), "u1", "admin")
	if !p1.Has("u1", "admin") {
		t.Fatal("account a should have permission")
	}
	if p2.Has("u1", "admin") {
		t.Fatal("account b must not see account a state")
	}
}
