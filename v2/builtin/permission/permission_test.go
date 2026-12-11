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
	p.Grant("u1", "admin")
	if !p.Has("u1", "admin") {
		t.Fatal("permission should be granted")
	}
	p.Revoke("u1", "admin")
	if p.Has("u1", "admin") {
		t.Fatal("permission should be revoked")
	}
}
