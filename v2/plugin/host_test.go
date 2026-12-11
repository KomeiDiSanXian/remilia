package plugin

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func identityForTest() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
}

func testManifest(name string, scope Scope, deps ...string) Manifest {
	return Manifest{
		APIVersion: "v2",
		Name:       name,
		Version:    "1.0.0",
		Scope:      scope,
		Source:     SourceBuiltin,
		Isolation:  IsolationInProc,
		Deps:       deps,
	}
}

func TestRegistryAndHostLifecycle(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var order []string
	factory := func(name string, deps ...string) Factory {
		return func() *Descriptor {
			m := testManifest(name, ScopeAccount, deps...)
			return &Descriptor{
				Manifest: m,
				Setup: func(*Context) (any, error) {
					order = append(order, "setup:"+name)
					return name, nil
				},
				Teardown: func(*Context) error {
					order = append(order, "teardown:"+name)
					return nil
				},
			}
		}
	}
	if err := reg.Register(factory("b")); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	if err := reg.Register(factory("a", "b")); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := reg.Register(factory("a")); err == nil {
		t.Fatal("duplicate register should fail")
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(order) != 2 || order[0] != "setup:b" || order[1] != "setup:a" {
		t.Fatalf("setup order = %v", order)
	}
	if _, ok := h.Get("a"); !ok {
		t.Fatal("instance a missing")
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(order) != 4 || order[2] != "teardown:a" || order[3] != "teardown:b" {
		t.Fatalf("teardown order = %v", order)
	}
}

func TestScopeDependencyDirection(t *testing.T) {
	reg := NewRegistry()
	node := func() *Descriptor {
		return &Descriptor{Manifest: testManifest("node", ScopeNode, "account")}
	}
	account := func() *Descriptor {
		return &Descriptor{Manifest: testManifest("account", ScopeAccount)}
	}
	if err := reg.Register(account); err != nil {
		t.Fatalf("Register account: %v", err)
	}
	if err := reg.Register(node); err != nil {
		t.Fatalf("Register node: %v", err)
	}
	acc := identityForTest()
	if _, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &acc, Registry: reg}); err == nil {
		t.Fatal("Node -> Account dependency should be rejected")
	}
}

func TestManifestValidation(t *testing.T) {
	m := testManifest("x", ScopeAccount)
	m.Source = SourceWASM
	m.Isolation = IsolationInProc
	if err := m.Validate(); err == nil {
		t.Fatal("wasm + inproc should fail")
	}
	m.Isolation = IsolationSandbox
	if err := m.Validate(); err != nil {
		t.Fatalf("wasm + sandbox: %v", err)
	}
}

func TestSetupFailureRollsBack(t *testing.T) {
	reg := NewRegistry()
	order := 0
	reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("ok", ScopeAccount),
			Setup: func(*Context) (any, error) {
				order++
				return "ok", nil
			},
			Teardown: func(*Context) error {
				order++
				return nil
			},
		}
	})
	reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("bad", ScopeAccount, "ok"),
			Setup: func(*Context) (any, error) {
				return nil, errors.New("boom")
			},
		}
	})
	acc := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &acc, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err == nil {
		t.Fatal("expected setup failure")
	}
	if order != 2 {
		t.Fatalf("rollback order count = %d, want 2", order)
	}
}
