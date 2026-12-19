package wasm

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestNodeAndClusterScopeEventDispatch(t *testing.T) {
	for _, scope := range []plugin.Scope{plugin.ScopeNode, plugin.ScopeCluster} {
		t.Run(string(scope), func(t *testing.T) {
			name := "routed-" + string(scope)
			path := writeFixture(t, fixtureOptions{})
			factory, err := Factory(path, manifestWithCapabilities(name, scope), Options{})
			if err != nil {
				t.Fatalf("Factory: %v", err)
			}
			registry := plugin.NewRegistry()
			if err := registry.Register(factory); err != nil {
				t.Fatalf("Register: %v", err)
			}
			host, err := plugin.NewHost(plugin.HostConfig{Scope: scope, Registry: registry})
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			ctx := context.Background()
			if err := host.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			em := &bridgeEmitter{}
			ev := testEvent()
			if err := host.DispatchEvent(ctx, ev, em); err != nil {
				t.Fatalf("DispatchEvent: %v", err)
			}
			effects := em.snapshot()
			if len(effects) != 1 || effects[0].Chat.ID != ev.Chat.ID || effects[0].Message.Segments[0].Text != "pong" {
				t.Fatalf("dispatched effects = %+v", effects)
			}
			if effects[0].ID == "" || effects[0].DedupKey == "" || effects[0].ShardKey == "" {
				t.Fatalf("dispatched effect identity incomplete: %+v", effects[0])
			}

			notice := ev
			notice.Kind = event.KindNotice
			if err := host.DispatchEvent(ctx, notice, em); err != nil {
				t.Fatalf("DispatchEvent notice: %v", err)
			}
			if got := len(em.snapshot()); got != 1 {
				t.Fatalf("unconfigured kind delivered: effects=%d", got)
			}

			if err := host.DisablePlugin(ctx, name); err != nil {
				t.Fatalf("DisablePlugin: %v", err)
			}
			if err := host.DispatchEvent(ctx, ev, em); err != nil {
				t.Fatalf("DispatchEvent disabled: %v", err)
			}
			if got := len(em.snapshot()); got != 1 {
				t.Fatalf("disabled plugin received event: effects=%d", got)
			}
			if err := host.EnablePlugin(ctx, name); err != nil {
				t.Fatalf("EnablePlugin: %v", err)
			}
			if err := host.DispatchEvent(ctx, ev, em); err != nil {
				t.Fatalf("DispatchEvent enabled: %v", err)
			}
			if got := len(em.snapshot()); got != 2 {
				t.Fatalf("re-enabled plugin effects=%d, want 2", got)
			}
			if err := host.Stop(ctx); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if err := host.DispatchEvent(ctx, ev, em); err != nil {
				t.Fatalf("DispatchEvent stopped: %v", err)
			}
			if got := len(em.snapshot()); got != 2 {
				t.Fatalf("stopped plugin received event: effects=%d", got)
			}
		})
	}
}

func TestAccountScopeEngineBridgePreservesFixtureBehavior(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	path := writeFixture(t, fixtureOptions{})
	factory, err := Factory(path, manifestWithCapabilities("account-echo", plugin.ScopeAccount), Options{})
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(factory); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: registry,
		Engine:   eng,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	ev := testEvent()
	ev.Tenant, ev.Platform, ev.Account = account.Tenant, account.Platform, account.Account
	em := &bridgeEmitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	effects := em.snapshot()
	if len(effects) != 1 || effects[0].Chat.ID != ev.Chat.ID || effects[0].Message.Segments[0].Text != "pong" {
		t.Fatalf("effects = %+v", effects)
	}
}
