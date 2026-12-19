package plugin

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func TestRegistryReportsInPlaceReloadCapability(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "reloadable", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			Reload: func(prev any, _ *Context) (any, error) { return prev, nil },
			Setup:  func(*Context) (any, error) { return struct{}{}, nil },
		}
	}); err != nil {
		t.Fatalf("Register reloadable: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "plain", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			Setup: func(*Context) (any, error) { return struct{}{}, nil },
		}
	}); err != nil {
		t.Fatalf("Register plain: %v", err)
	}
	if !reg.SupportsInPlaceReload("reloadable") {
		t.Fatal("reloadable descriptor not reported as supporting in-place reload")
	}
	if reg.SupportsInPlaceReload("plain") {
		t.Fatal("descriptor without Reload reported as supporting in-place reload")
	}
	if reg.SupportsInPlaceReload("missing") {
		t.Fatal("unknown plugin reported as supporting in-place reload")
	}
	var nilReg *Registry
	if nilReg.SupportsInPlaceReload("reloadable") {
		t.Fatal("nil registry reported reload support")
	}
	// 手动 /plugin reload 路径仍支持无 Reload 钩子的插件（Teardown + Setup）。
	accountRef := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	host, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &accountRef, Registry: reg,
		Config: map[string]map[string]any{},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	if err := host.ReloadPlugin(context.Background(), "plain"); err != nil {
		t.Fatalf("manual ReloadPlugin(plain): %v", err)
	}
}
