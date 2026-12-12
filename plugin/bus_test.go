package plugin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestBusDeliveryOrderAndPayload(t *testing.T) {
	bus := NewBus()
	var got []string
	for _, name := range []string{"first", "second", "third"} {
		bus.Subscribe("topic", func(_ context.Context, payload any) error {
			text, ok := payload.(string)
			if !ok {
				t.Errorf("payload type = %T", payload)
			}
			got = append(got, name+":"+text)
			return nil
		})
	}
	bus.Subscribe("other", func(context.Context, any) error {
		got = append(got, "other")
		return nil
	})
	if err := bus.Publish(context.Background(), "topic", "x"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	want := []string{"first:x", "second:x", "third:x"}
	if len(got) != len(want) {
		t.Fatalf("deliveries = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("deliveries = %v, want %v", got, want)
		}
	}
	if err := bus.Publish(context.Background(), "unsubscribed", "y"); err != nil {
		t.Fatalf("Publish without subscribers: %v", err)
	}
}

func TestBusPanicAndErrorAggregation(t *testing.T) {
	bus := NewBus()
	var delivered []string
	bus.Subscribe("topic", func(context.Context, any) error {
		panic("handler exploded")
	})
	bus.Subscribe("topic", func(context.Context, any) error {
		delivered = append(delivered, "second")
		return errors.New("handler failed")
	})
	bus.Subscribe("topic", func(context.Context, any) error {
		delivered = append(delivered, "third")
		return nil
	})
	err := bus.Publish(context.Background(), "topic", nil)
	if err == nil {
		t.Fatal("expected aggregated error")
	}
	msg := err.Error()
	for _, want := range []string{"panic", "handler exploded", "handler failed"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("err = %v, want it to contain %q", err, want)
		}
	}
	if len(delivered) != 2 || delivered[0] != "second" || delivered[1] != "third" {
		t.Fatalf("delivered = %v, want panic to not stop later subscribers", delivered)
	}
}

func TestBusUnsubscribeIsIdempotent(t *testing.T) {
	bus := NewBus()
	var calls atomic.Int32
	unsubscribe := bus.Subscribe("topic", func(context.Context, any) error {
		calls.Add(1)
		return nil
	})
	if err := bus.Publish(context.Background(), "topic", nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	unsubscribe()
	unsubscribe()
	if err := bus.Publish(context.Background(), "topic", nil); err != nil {
		t.Fatalf("Publish after unsubscribe: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	// 退订后可以重新订阅，且不会被旧的退订函数影响。
	bus.Subscribe("topic", func(context.Context, any) error {
		calls.Add(1)
		return nil
	})
	unsubscribe()
	if err := bus.Publish(context.Background(), "topic", nil); err != nil {
		t.Fatalf("Publish resubscribed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestBusConcurrentPublishAndUnsubscribe(t *testing.T) {
	bus := NewBus()
	var calls atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		unsubscribe := bus.Subscribe("topic", func(context.Context, any) error {
			calls.Add(1)
			return nil
		})
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := range 50 {
				if err := bus.Publish(context.Background(), "topic", j); err != nil {
					t.Errorf("Publish: %v", err)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			unsubscribe()
			unsubscribe()
		}()
	}
	wg.Wait()
	before := calls.Load()
	if err := bus.Publish(context.Background(), "topic", "final"); err != nil {
		t.Fatalf("Publish after concurrent unsubscribe: %v", err)
	}
	if calls.Load() != before {
		t.Fatalf("unsubscribed handler still called: %d -> %d", before, calls.Load())
	}
}

func TestBusNilAndCanceledContext(t *testing.T) {
	var bus *Bus
	unsubscribe := bus.Subscribe("topic", func(context.Context, any) error { return nil })
	unsubscribe()
	if err := bus.Publish(context.Background(), "topic", nil); err != nil {
		t.Fatalf("nil bus Publish: %v", err)
	}

	live := NewBus()
	var called bool
	live.Subscribe("topic", func(context.Context, any) error {
		called = true
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := live.Publish(ctx, "topic", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("handler must not run with a canceled context")
	}

	// 非法订阅（nil handler / 空 topic）是安全的空操作。
	live.Subscribe("", func(context.Context, any) error { return nil })()
	if err := live.Publish(context.Background(), "", nil); err != nil {
		t.Fatalf("empty topic Publish: %v", err)
	}
}

func TestBusOwnerScoping(t *testing.T) {
	root := NewBus()
	hostA := root.withOwner("host-a")
	hostB := root.withOwner("host-b")
	var aCalls, bCalls, nestedCalls atomic.Int32
	hostA.withOwner("p").Subscribe("t", func(context.Context, any) error {
		aCalls.Add(1)
		return nil
	})
	hostB.withOwner("p").Subscribe("t", func(context.Context, any) error {
		bCalls.Add(1)
		return nil
	})
	nested := hostA.withOwner("p").withOwner("child")
	nested.Subscribe("t", func(context.Context, any) error {
		nestedCalls.Add(1)
		return nil
	})
	if err := root.Publish(context.Background(), "t", nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if aCalls.Load() != 1 || bCalls.Load() != 1 || nestedCalls.Load() != 1 {
		t.Fatalf("calls = %d/%d/%d, want 1/1/1", aCalls.Load(), bCalls.Load(), nestedCalls.Load())
	}
	if removed := hostA.closeOwner("p"); removed != 2 {
		t.Fatalf("closeOwner removed = %d, want 2 (self + child)", removed)
	}
	if err := root.Publish(context.Background(), "t", nil); err != nil {
		t.Fatalf("Publish after close: %v", err)
	}
	if aCalls.Load() != 1 || nestedCalls.Load() != 1 {
		t.Fatalf("host-a subscriptions survived close: %d/%d", aCalls.Load(), nestedCalls.Load())
	}
	if bCalls.Load() != 2 {
		t.Fatalf("host-b subscription was closed by host-a: %d", bCalls.Load())
	}
}

func TestHostPublishesLifecycleEvents(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	var events []string
	bus.Subscribe(TopicPluginLoaded, func(_ context.Context, payload any) error {
		event, ok := payload.(LoadedEvent)
		if !ok {
			t.Errorf("loaded payload type = %T", payload)
			return nil
		}
		events = append(events, "loaded:"+event.Name)
		if event.Version != "1.0.0" || event.Scope != ScopeAccount || !event.Generation.Valid() {
			t.Errorf("loaded payload = %+v", event)
		}
		return nil
	})
	bus.Subscribe(TopicPluginReloaded, func(_ context.Context, payload any) error {
		event, ok := payload.(ReloadedEvent)
		if !ok {
			t.Errorf("reloaded payload type = %T", payload)
			return nil
		}
		events = append(events, "reloaded:"+event.Name)
		if event.InPlace {
			t.Errorf("reloaded payload should not be in-place: %+v", event)
		}
		return nil
	})
	bus.Subscribe(TopicPluginDisabled, func(_ context.Context, payload any) error {
		event, ok := payload.(DisabledEvent)
		if !ok {
			t.Errorf("disabled payload type = %T", payload)
			return nil
		}
		events = append(events, "disabled:"+event.Name+":"+event.Reason)
		return nil
	})

	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("p", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "p", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := h.ReloadPlugin(ctx, "p"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if err := h.DisablePlugin(ctx, "p"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if err := h.EnablePlugin(ctx, "p"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	want := []string{"loaded:p", "reloaded:p", "disabled:p:disabled", "loaded:p"}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events = %v, want %v", events, want)
		}
	}
}

func TestDerivedPluginSubscribesToInternalEvents(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("base", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "base", nil },
		}
	}); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	var (
		received []string
		hasBus   bool
	)
	if err := reg.Register(func() *Descriptor {
		m := testManifest("derived", ScopeAccount)
		m.OptionalDeps = []string{"base"}
		return &Descriptor{
			Manifest: m,
			Setup: func(pctx *Context) (any, error) {
				hasBus = pctx.Bus != nil
				pctx.Bus.Subscribe(TopicPluginLoaded, func(_ context.Context, payload any) error {
					event, ok := payload.(LoadedEvent)
					if !ok {
						return errors.New("unexpected payload")
					}
					received = append(received, event.Name)
					return nil
				})
				return "derived", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register derived: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if !hasBus {
		t.Fatal("Context.Bus is nil even though HostConfig.Bus was set")
	}
	want := []string{"base", "derived"}
	if len(received) != len(want) || received[0] != want[0] || received[1] != want[1] {
		t.Fatalf("loaded events = %v, want %v", received, want)
	}
}

func TestHostAutoUnsubscribesPluginOnTeardown(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	reg := NewRegistry()
	var setups, hits atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("sub", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				setups.Add(1)
				pctx.Bus.Subscribe("custom.event", func(context.Context, any) error {
					hits.Add(1)
					return nil
				})
				return "sub", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := bus.Publish(ctx, "custom.event", nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	if err := h.DisablePlugin(ctx, "sub"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if err := bus.Publish(ctx, "custom.event", nil); err != nil {
		t.Fatalf("Publish after disable: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("disabled plugin still receives events: %d", hits.Load())
	}
	if err := h.EnablePlugin(ctx, "sub"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if err := bus.Publish(ctx, "custom.event", nil); err != nil {
		t.Fatalf("Publish after enable: %v", err)
	}
	if hits.Load() != 2 || setups.Load() != 2 {
		t.Fatalf("hits=%d setups=%d, want 2/2", hits.Load(), setups.Load())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := bus.Publish(ctx, "custom.event", nil); err != nil {
		t.Fatalf("Publish after stop: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("stopped plugin still receives events: %d", hits.Load())
	}
}

func TestHostDoesNotPublishLoadedOnFailedPrepare(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	var loaded atomic.Int32
	bus.Subscribe(TopicPluginLoaded, func(context.Context, any) error {
		loaded.Add(1)
		return nil
	})
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("ok", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "ok", nil },
		}
	}); err != nil {
		t.Fatalf("Register ok: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("bad", ScopeAccount, "ok"),
			Setup:    func(*Context) (any, error) { return nil, errors.New("boom") },
		}
	}); err != nil {
		t.Fatalf("Register bad: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err == nil {
		t.Fatal("expected setup failure")
	}
	if loaded.Load() != 0 {
		t.Fatalf("loaded events = %d, want 0 after rolled back Prepare", loaded.Load())
	}
}

func TestHostWithoutBus(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var busNil bool
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("p", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				busNil = pctx.Bus == nil
				return "p", nil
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
	if !busNil {
		t.Fatal("Context.Bus should be nil when HostConfig.Bus is not set")
	}
	if h.Bus() != nil {
		t.Fatal("Host.Bus should be nil when not configured")
	}
}
