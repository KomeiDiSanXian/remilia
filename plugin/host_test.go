package plugin

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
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

// manualTimeoutHook 返回可手动取消的超时 context，并把 cancel 交给测试。
func manualTimeoutHook() (hostHooks, <-chan context.CancelFunc) {
	cancels := make(chan context.CancelFunc, 8)
	return hostHooks{
		timeoutCtx: func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(parent)
			cancels <- cancel
			return ctx, cancel
		},
	}, cancels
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

func TestCrossScopeDependencyResolvedByParent(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	mustRegister := func(f Factory) {
		t.Helper()
		if err := reg.Register(f); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	mustRegister(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("cluster-config", ScopeCluster),
			Setup: func(*Context) (any, error) {
				return "cluster-config-instance", nil
			},
		}
	})
	mustRegister(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("node-infra", ScopeNode, "cluster-config"),
			Setup: func(c *Context) (any, error) {
				if c.Services["cluster-config"] != "cluster-config-instance" {
					return nil, errors.New("cluster dependency missing")
				}
				return "node-infra-instance", nil
			},
		}
	})
	mustRegister(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("account-feature", ScopeAccount, "node-infra"),
			Setup: func(c *Context) (any, error) {
				if c.Services["node-infra"] != "node-infra-instance" {
					return nil, errors.New("node dependency missing")
				}
				return "account-feature-instance", nil
			},
		}
	})

	cluster, err := NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost cluster: %v", err)
	}
	if err := cluster.Start(ctx); err != nil {
		t.Fatalf("cluster Start: %v", err)
	}
	defer cluster.Stop(ctx)

	node, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Resolver: cluster})
	if err != nil {
		t.Fatalf("NewHost node: %v", err)
	}
	if err := node.Start(ctx); err != nil {
		t.Fatalf("node Start: %v", err)
	}
	defer node.Stop(ctx)

	account := identityForTest()
	acc, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Resolver: Resolvers{node, cluster},
	})
	if err != nil {
		t.Fatalf("NewHost account: %v", err)
	}
	if err := acc.Start(ctx); err != nil {
		t.Fatalf("account Start: %v", err)
	}
	defer acc.Stop(ctx)

	if inst, ok := acc.Get("account-feature"); !ok || inst != "account-feature-instance" {
		t.Fatalf("account-feature = %v, %v", inst, ok)
	}
	if _, ok := acc.Get("node-infra"); ok {
		t.Fatal("account host must not start node-scoped plugins")
	}
	if _, ok := node.Get("account-feature"); ok {
		t.Fatal("node host must not start account-scoped plugins")
	}
}

func TestMissingWiderScopeDependencyFailsStart(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{Manifest: testManifest("node-infra", ScopeNode)}
	}); err != nil {
		t.Fatalf("Register node: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{Manifest: testManifest("account-feature", ScopeAccount, "node-infra")}
	}); err != nil {
		t.Fatalf("Register account: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err == nil {
		t.Fatal("expected missing node dependency to fail")
	}
}

func TestPrepareActivateDeactivateLifecycle(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var order []string
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("p", ScopeAccount),
			Setup: func(*Context) (any, error) {
				order = append(order, "setup")
				return "p", nil
			},
			Activate: func(*Context) error {
				order = append(order, "activate")
				return nil
			},
			Deactivate: func(*Context) error {
				order = append(order, "deactivate")
				return nil
			},
			Teardown: func(*Context) error {
				order = append(order, "teardown")
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	acc := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &acc, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(order) != 1 || order[0] != "setup" {
		t.Fatalf("after Prepare order = %v", order)
	}
	if err := h.Activate(ctx); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if len(order) != 2 || order[1] != "activate" {
		t.Fatalf("after Activate order = %v", order)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	want := []string{"setup", "activate", "deactivate", "teardown"}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
}

func TestActivateFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	deactivated := 0
	teardowns := 0
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("ok", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "ok", nil },
			Activate: func(*Context) error { return nil },
			Deactivate: func(*Context) error {
				deactivated++
				return nil
			},
			Teardown: func(*Context) error {
				teardowns++
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register ok: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("bad", ScopeAccount, "ok"),
			Setup:    func(*Context) (any, error) { return "bad", nil },
			Activate: func(*Context) error { return errors.New("boom") },
			Teardown: func(*Context) error {
				teardowns++
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register bad: %v", err)
	}
	acc := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &acc, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err == nil {
		t.Fatal("expected activate failure")
	}
	if deactivated != 1 || teardowns != 2 {
		t.Fatalf("deactivated=%d teardowns=%d, want 1/2", deactivated, teardowns)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop after rollback: %v", err)
	}
}

func TestSetupTimeout(t *testing.T) {
	// #729：Setup 超时与后续清理在 synctest 气泡内确定性验证。
	synctest.Test(t, func(t *testing.T) {
		reg := NewRegistry()
		slowStarted := make(chan struct{})
		var torndown int
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("fast", ScopeAccount),
				Setup:    func(*Context) (any, error) { return "fast", nil },
				Teardown: func(*Context) error {
					torndown++
					return nil
				},
			}
		}); err != nil {
			t.Fatalf("Register fast: %v", err)
		}
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("slow", ScopeAccount, "fast"),
				Setup: func(c *Context) (any, error) {
					close(slowStarted)
					<-c.Ctx.Done()
					return nil, c.Ctx.Err()
				},
			}
		}); err != nil {
			t.Fatalf("Register slow: %v", err)
		}
		acc := identityForTest()
		hooks, cancels := manualTimeoutHook()
		h, err := newHostWithHooks(HostConfig{
			Scope:        ScopeAccount,
			Account:      &acc,
			Registry:     reg,
			SetupTimeout: 20 * time.Millisecond,
		}, hooks)
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() {
			for {
				select {
				case cancel := <-cancels:
					cancel()
				default:
					_ = h.Stop(context.Background())
					return
				}
			}
		})
		started := make(chan error, 1)
		go func() { started <- h.Start(context.Background()) }()
		select {
		case <-slowStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("slow setup did not start (deadlock guard)")
		}
		select {
		case fastCancel := <-cancels:
			fastCancel()
		case <-time.After(5 * time.Second):
			t.Fatal("fast setup timeout context missing")
		}
		select {
		case slowCancel := <-cancels:
			slowCancel()
		case <-time.After(5 * time.Second):
			t.Fatal("slow setup timeout context missing")
		}
		select {
		case err := <-started:
			if err == nil {
				t.Fatal("expected setup timeout")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return after setup timeout (deadlock guard)")
		}
		if torndown != 1 {
			t.Fatalf("fast plugin teardown = %d, want 1", torndown)
		}
	})
}

func TestHostGenerationLifecycle(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("g", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "g", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	acc := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &acc, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	g1 := h.Generation()
	if !g1.Valid() {
		t.Fatal("generation should be valid after Prepare")
	}
	if err := h.Activate(ctx); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if got := h.Generation(); got != g1 {
		t.Fatalf("generation changed on Activate: %d -> %d", g1, got)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := h.Generation(); got != 0 {
		t.Fatalf("generation after Stop = %d, want 0", got)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if g2 := h.Generation(); g2 <= g1 {
		t.Fatalf("restart generation = %d, want > %d", g2, g1)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop 2: %v", err)
	}
}

func TestContextGenerationsAndResolverSwap(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	must := func(f Factory) {
		t.Helper()
		if err := reg.Register(f); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	must(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("base", ScopeNode),
			Setup:    func(*Context) (any, error) { return "base-node", nil },
		}
	})
	var captured *Context
	must(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("feature", ScopeAccount, "base"),
			Setup: func(c *Context) (any, error) {
				captured = c
				return "feature", nil
			},
		}
	})
	node1, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg})
	if err != nil {
		t.Fatalf("node1: %v", err)
	}
	if err := node1.Start(ctx); err != nil {
		t.Fatalf("node1 Start: %v", err)
	}
	defer node1.Stop(ctx)
	dyn := &DynamicResolver{}
	dyn.Set(node1)
	acc := identityForTest()
	accHost, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &acc, Registry: reg, Resolver: dyn})
	if err != nil {
		t.Fatalf("account host: %v", err)
	}
	if err := accHost.Start(ctx); err != nil {
		t.Fatalf("account Start: %v", err)
	}
	defer accHost.Stop(ctx)

	if captured == nil {
		t.Fatal("Setup did not capture context")
	}
	if captured.Generation != accHost.Generation() {
		t.Fatalf("context generation = %d, host = %d", captured.Generation, accHost.Generation())
	}
	if got := captured.Generations["base"]; got != node1.Generation() {
		t.Fatalf("dep generation = %d, node = %d", got, node1.Generation())
	}
	if stale, known := captured.DepStale("base"); !known || stale {
		t.Fatalf("DepStale = %v/%v, want false/true", stale, known)
	}

	node2, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg})
	if err != nil {
		t.Fatalf("node2: %v", err)
	}
	if err := node2.Start(ctx); err != nil {
		t.Fatalf("node2 Start: %v", err)
	}
	defer node2.Stop(ctx)
	dyn.Set(node2)
	if stale, known := captured.DepStale("base"); !known || !stale {
		t.Fatalf("after swap DepStale = %v/%v, want true/true", stale, known)
	}
	inst, ok := captured.ResolveDep("base")
	if !ok || inst.Value != "base-node" || inst.Generation != node2.Generation() {
		t.Fatalf("ResolveDep = %+v/%v", inst, ok)
	}

	status := accHost.DependencyStatus()
	if len(status) != 1 {
		t.Fatalf("dependency status = %+v", status)
	}
	dep := status[0]
	if dep.Name != "base" || dep.Scope != ScopeNode || !dep.Stale || !dep.Present {
		t.Fatalf("dependency status = %+v", dep)
	}
	if dep.Injected != node1.Generation() || dep.Current != node2.Generation() {
		t.Fatalf("generations = %d/%d, want %d/%d", dep.Injected, dep.Current, node1.Generation(), node2.Generation())
	}
}

func TestHostPluginConfigLoggerAndDisable(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var seen map[string]any
	var loggerOK bool
	factory := func(name string) Factory {
		return func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest(name, ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if name == "a" {
						seen = pctx.Config
						loggerOK = pctx.Logger != nil && pctx.Logger.Enabled(ctx, slog.LevelInfo)
					}
					return name, nil
				},
			}
		}
	}
	for _, name := range []string{"a", "b"} {
		if err := reg.Register(factory(name)); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Config:   map[string]map[string]any{"a": {"owner": "42"}},
		Disabled: map[string]bool{"b": true},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if seen["owner"] != "42" {
		t.Fatalf("config = %+v", seen)
	}
	if !loggerOK {
		t.Fatal("logger missing or disabled")
	}
	if _, ok := h.Get("b"); ok {
		t.Fatal("disabled plugin should not start")
	}
}

func TestHostRejectsDependencyOnDisabledPlugin(t *testing.T) {
	reg := NewRegistry()
	factory := func(name string, deps ...string) Factory {
		return func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest(name, ScopeAccount, deps...),
				Setup:    func(*Context) (any, error) { return name, nil },
			}
		}
	}
	if err := reg.Register(factory("a", "b")); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := reg.Register(factory("b")); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Disabled: map[string]bool{"b": true},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err == nil {
		t.Fatal("dependency on disabled plugin should fail")
	}
}

func TestHostReloadDisableEnable(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var setups atomic.Int32
	var hits atomic.Int32
	factory := func(name, commandName string) Factory {
		return func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest(name, ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					setups.Add(1)
					if pctx.Engine != nil {
						pctx.Engine.OnCommand("group_message", commandName).ID(name + "/cmd").Handle(func(*engine.Context) error {
							hits.Add(1)
							return nil
						})
					}
					return name, nil
				},
			}
		}
	}
	if err := reg.Register(factory("a", "cmd-a")); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(ctx)
	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: "group_message", Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/cmd-a"}},
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("process: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d", hits.Load())
	}
	if err := h.DisablePlugin(ctx, "a"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("process disabled: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("disabled plugin still handled: hits=%d", hits.Load())
	}
	if err := h.EnablePlugin(ctx, "a"); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("process enabled: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("enabled hits = %d", hits.Load())
	}
	before := setups.Load()
	if err := h.ReloadPlugin(ctx, "a"); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if setups.Load() != before+1 {
		t.Fatalf("setup count = %d, want %d", setups.Load(), before+1)
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("process reloaded: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("reloaded hits = %d", hits.Load())
	}
}

func TestHostReloadTransientFailureRestoresPlugin(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var setups atomic.Int32
	var hits atomic.Int32
	var failNext atomic.Bool
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("flaky", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				setups.Add(1)
				if pctx.Engine != nil {
					// 失败之前先注册 matcher，模拟 Setup 失败时留下的半成品。
					pctx.Engine.OnCommand("group_message", "flaky-cmd").ID("flaky/cmd").Handle(func(*engine.Context) error {
						hits.Add(1)
						return nil
					})
				}
				if failNext.CompareAndSwap(true, false) {
					return nil, errors.New("transient setup failure")
				}
				return "flaky", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()

	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: "group_message", Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/flaky-cmd"}},
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("process: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("initial hits = %d, want 1", hits.Load())
	}

	// #207：重载的第一次 Setup 失败，Host 应清理残留并按注册表重建。
	failNext.Store(true)
	if err := h.ReloadPlugin(ctx, "flaky"); err != nil {
		t.Fatalf("reload should recover from one transient failure: %v", err)
	}
	if _, ok := h.Get("flaky"); !ok {
		t.Fatal("plugin missing after failed reload rollback")
	}
	hits.Store(0)
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("process after reload: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("matcher count after rollback = %d, want exactly 1", hits.Load())
	}
	// 回滚后仍然可以正常重载，不会退化成 "not loaded"。
	if err := h.ReloadPlugin(ctx, "flaky"); err != nil {
		t.Fatalf("reload after rollback: %v", err)
	}
	if got := setups.Load(); got != 4 {
		t.Fatalf("setup count = %d, want 4 (initial + failed + restore + reload)", got)
	}
}

func TestHostReloadDoubleFailureMarksDisabled(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var fail atomic.Bool
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("flaky", ScopeAccount),
			Setup: func(*Context) (any, error) {
				if fail.Load() {
					return nil, errors.New("persistent setup failure")
				}
				return "flaky", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()

	// #207：首次准备与回滚重建都失败时，插件必须被显式标记停用，
	// 错误信息要能说明状态，而不是只留下 "not loaded"。
	fail.Store(true)
	err = h.ReloadPlugin(ctx, "flaky")
	if err == nil {
		t.Fatal("expected reload to fail")
	}
	if !strings.Contains(err.Error(), "marked disabled") {
		t.Fatalf("reload error = %v, want it to mention marked disabled", err)
	}
	if _, ok := h.Get("flaky"); ok {
		t.Fatal("plugin should be unloaded after double failure")
	}
	if err := h.ReloadPlugin(ctx, "flaky"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("reload on disabled plugin = %v, want disabled error", err)
	}
	// EnablePlugin 是失败后的重试路径。
	fail.Store(false)
	if err := h.EnablePlugin(ctx, "flaky"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if _, ok := h.Get("flaky"); !ok {
		t.Fatal("plugin missing after EnablePlugin")
	}
}

// TestSetupTimeoutLeavesNoMatchers 覆盖 #281：忽略 ctx 的 Setup 在超时后
// 再注册 matcher，不能让它在引擎里继续处理事件。
func TestSetupTimeoutLeavesNoMatchers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewRegistry()
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		started := make(chan struct{})
		lateDone := make(chan struct{})
		var hits atomic.Int32
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("slow", ScopeAccount),
				Setup: func(c *Context) (any, error) {
					close(started)
					<-release
					if c.Engine != nil {
						c.Engine.OnCommand("group_message", "slowcmd").ID("slow/cmd").Handle(func(*engine.Context) error {
							hits.Add(1)
							return nil
						})
					}
					close(lateDone)
					return nil, errors.New("late setup")
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		eng := engine.New()
		account := identityForTest()
		hooks, cancels := manualTimeoutHook()
		h, err := newHostWithHooks(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng,
			SetupTimeout: 20 * time.Millisecond,
		}, hooks)
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() {
			releaseNow()
			for {
				select {
				case cancel := <-cancels:
					cancel()
				default:
					_ = h.Stop(context.Background())
					return
				}
			}
		})
		startDone := make(chan error, 1)
		go func() { startDone <- h.Start(context.Background()) }()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("slow setup did not start (deadlock guard)")
		}
		select {
		case cancel := <-cancels:
			cancel()
		case <-time.After(5 * time.Second):
			t.Fatal("setup timeout context missing")
		}
		select {
		case err := <-startDone:
			if err == nil {
				t.Fatal("expected setup timeout")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return after setup timeout (deadlock guard)")
		}
		releaseNow()
		select {
		case <-lateDone:
		case <-time.After(2 * time.Second):
			t.Fatal("late setup did not finish")
		}
		// Engine 的命令索引可能已在迟到注册前构建；Process 会读取最新 state。
		ev := event.Event{
			ID: "e", DedupKey: "d", Kind: "group_message", Seq: 1,
			Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
			Segments: []event.Segment{{Type: event.SegmentText, Text: "/slowcmd"}},
		}
		if err := eng.Process(context.Background(), ev); err != nil {
			t.Fatalf("process: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("timed-out setup registered a live matcher: hits=%d", hits.Load())
		}
	})
}

// TestDisablePluginTeardownErrorRemainsRecoverable 覆盖 #281：teardown 报错
// 后插件必须处于“已停用、可 Enable”的状态，而不是未加载且未停用。
func TestDisablePluginTeardownErrorRemainsRecoverable(t *testing.T) {
	reg := NewRegistry()
	var failTeardown atomic.Bool
	failTeardown.Store(true)
	var hits atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("dummy", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				pctx.Engine.OnCommand("group_message", "dummy").ID("dummy/cmd").Handle(func(*engine.Context) error {
					hits.Add(1)
					return nil
				})
				return "dummy", nil
			},
			Teardown: func(*Context) error {
				if failTeardown.CompareAndSwap(true, false) {
					return errors.New("teardown boom")
				}
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	ctx := context.Background()
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()

	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: "group_message", Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/dummy"}},
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("process: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("initial hits = %d", hits.Load())
	}
	if err := h.DisablePlugin(ctx, "dummy"); err == nil {
		t.Fatal("expected teardown error from DisablePlugin")
	}
	if _, ok := h.Get("dummy"); ok {
		t.Fatal("failed disable should still unload the instance")
	}
	if hits.Load() != 1 {
		t.Fatalf("matcher survived failed disable: hits=%d", hits.Load())
	}
	if err := h.EnablePlugin(ctx, "dummy"); err != nil {
		t.Fatalf("EnablePlugin after failed disable: %v", err)
	}
	if _, ok := h.Get("dummy"); !ok {
		t.Fatal("plugin not loaded after EnablePlugin")
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("process after enable: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("enabled hits = %d, want 2", hits.Load())
	}
}

// TestEnablePluginUnloadedReturnsError 覆盖 #281：未加载且未停用的插件不能
// 把 EnablePlugin 伪装成成功。
func TestEnablePluginUnloadedReturnsError(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("loaded", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "loaded", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	ctx := context.Background()
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if err := h.EnablePlugin(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "not loaded") {
		t.Fatalf("EnablePlugin missing = %v, want not loaded", err)
	}
	if err := h.EnablePlugin(ctx, "loaded"); err != nil {
		t.Fatalf("EnablePlugin loaded plugins should be idempotent: %v", err)
	}
}

func TestHostInjectsSharedServices(t *testing.T) {
	reg := NewRegistry()
	var got any
	desc := func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("svc", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				got = pctx.Services["platform"]
				return nil, nil
			},
		}
	}
	if err := reg.Register(desc); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Services: map[string]any{"platform": "adapter"},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())
	if got != "adapter" {
		t.Fatalf("service = %#v", got)
	}
}

// auditSinkRecorder 是测试用 AuditSink。
type auditSinkRecorder struct {
	mu      sync.Mutex
	records []AuditRecord
	err     error
}

func (s *auditSinkRecorder) Audit(rec AuditRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.records = append(s.records, rec)
	return nil
}

func (s *auditSinkRecorder) all() []AuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]AuditRecord(nil), s.records...)
}

// auditSinkDescriptor 注册一个名为 auditlog、返回 sink 的插件。
func auditSinkDescriptor(sink *auditSinkRecorder) Factory {
	return func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("auditlog", ScopeAccount),
			Setup: func(*Context) (any, error) {
				return sink, nil
			},
		}
	}
}

// producerDescriptor 注册一个捕获 pctx.Audit 的普通插件。
func producerDescriptor(captured *func(AuditRecord)) Factory {
	return func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("producer", ScopeAccount),
			Setup: func(c *Context) (any, error) {
				if c.Audit == nil {
					return nil, errors.New("pctx.Audit is nil")
				}
				*captured = c.Audit
				return struct{}{}, nil
			},
		}
	}
}

// hostTestAuthorizer 是测试用 Authorizer，始终允许。
type hostTestAuthorizer struct{}

func (*hostTestAuthorizer) Authorize(context.Context, event.Event, ...string) bool { return true }

// TestAdminDisablePermissionClearsAuthorizer 覆盖 #359：禁用一个持有
// engine.Authorizer 的插件（permission 路径）后，engine 不得继续引用该实例；
// Host.DisablePlugin 与 Stop 都必须 fail closed。
func TestAdminDisablePermissionClearsAuthorizer(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("permission", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				inst := &hostTestAuthorizer{}
				if pctx.Engine != nil {
					pctx.Engine.SetAuthorizer(inst)
				}
				return inst, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ev := event.Event{Sender: event.User{ID: "owner"}}
	if !eng.Authorize(ctx, ev, "admin") {
		t.Fatal("authorizer should allow before disable")
	}
	if err := h.DisablePlugin(ctx, "permission"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if _, ok := h.Get("permission"); ok {
		t.Fatal("disabled plugin instance still resolvable")
	}
	if eng.Authorize(ctx, ev, "admin") {
		t.Fatal("stale authorizer still authorizes after DisablePlugin")
	}

	// 重新启用后重新注入 Authorizer；Stop 同样必须清除。
	if err := h.EnablePlugin(ctx, "permission"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if !eng.Authorize(ctx, ev, "admin") {
		t.Fatal("authorizer should be restored after EnablePlugin")
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if eng.Authorize(ctx, ev, "admin") {
		t.Fatal("stale authorizer still authorizes after Stop")
	}
}

func TestHostAuditRoutesToCurrentSink(t *testing.T) {
	reg := NewRegistry()
	var (
		sinkMu  sync.Mutex
		current *auditSinkRecorder
	)
	// 每次 Setup 返回新实例，验证 Host 不缓存旧 auditlog 实例。
	factory := func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("auditlog", ScopeAccount),
			Setup: func(*Context) (any, error) {
				sink := &auditSinkRecorder{}
				sinkMu.Lock()
				current = sink
				sinkMu.Unlock()
				return sink, nil
			},
		}
	}
	if err := reg.Register(factory); err != nil {
		t.Fatalf("Register auditlog: %v", err)
	}
	var producerAudit func(AuditRecord)
	if err := reg.Register(producerDescriptor(&producerAudit)); err != nil {
		t.Fatalf("Register producer: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())

	sinkMu.Lock()
	first := current
	sinkMu.Unlock()

	h.Audit(AuditRecord{Action: "host.call", UserID: "u1"})
	producerAudit(AuditRecord{Action: "plugin.call", UserID: "u2"})
	recs := first.all()
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	if recs[0].Action != "host.call" || recs[1].Action != "plugin.call" {
		t.Fatalf("records = %+v", recs)
	}
	for _, rec := range recs {
		if rec.Time.IsZero() {
			t.Fatalf("record %q should have Time filled by Host", rec.Action)
		}
	}

	// 重载后必须路由到新实例，而不是 Setup 时捕获的旧实例。
	if err := h.ReloadPlugin(context.Background(), "auditlog"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	sinkMu.Lock()
	second := current
	sinkMu.Unlock()
	if second == first {
		t.Fatal("reload should create a new auditlog instance")
	}
	h.Audit(AuditRecord{Action: "after.reload", UserID: "u3"})
	if got := first.all(); len(got) != 2 {
		t.Fatalf("old sink received %d records after reload, want 2", len(got))
	}
	after := second.all()
	if len(after) != 1 || after[0].Action != "after.reload" {
		t.Fatalf("new sink records = %+v", after)
	}
}

func TestHostAuditIsNilSafe(t *testing.T) {
	account := identityForTest()
	newHost := func(disabled map[string]bool, factory Factory) (*Host, func(AuditRecord)) {
		t.Helper()
		reg := NewRegistry()
		if factory != nil {
			if err := reg.Register(factory); err != nil {
				t.Fatalf("Register: %v", err)
			}
		}
		var captured func(AuditRecord)
		if err := reg.Register(producerDescriptor(&captured)); err != nil {
			t.Fatalf("Register producer: %v", err)
		}
		h, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Disabled: disabled,
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		return h, captured
	}

	t.Run("absent", func(t *testing.T) {
		h, audit := newHost(nil, nil)
		h.Audit(AuditRecord{Action: "no.sink"})
		audit(AuditRecord{Action: "no.sink"})
	})

	t.Run("disabled", func(t *testing.T) {
		sink := &auditSinkRecorder{}
		h, audit := newHost(map[string]bool{"auditlog": true}, auditSinkDescriptor(sink))
		h.Audit(AuditRecord{Action: "disabled"})
		audit(AuditRecord{Action: "disabled"})
		if got := sink.all(); len(got) != 0 {
			t.Fatalf("disabled sink received %+v", got)
		}
	})

	t.Run("not-a-sink", func(t *testing.T) {
		notSink := func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("auditlog", ScopeAccount),
				Setup:    func(*Context) (any, error) { return struct{}{}, nil },
			}
		}
		h, audit := newHost(nil, notSink)
		h.Audit(AuditRecord{Action: "not-a-sink"})
		audit(AuditRecord{Action: "not-a-sink"})
	})

	t.Run("sink-error", func(t *testing.T) {
		sink := &auditSinkRecorder{err: errors.New("boom")}
		h, audit := newHost(nil, auditSinkDescriptor(sink))
		h.Audit(AuditRecord{Action: "sink-error"})
		audit(AuditRecord{Action: "sink-error"})
	})
}
