package plugin

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type reloadTestPlugin struct {
	reloads atomic.Int32
	closed  atomic.Bool
}

func (p *reloadTestPlugin) Close() error {
	p.closed.Store(true)
	return nil
}

func TestInPlaceReloadKeepsInstance(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	instance := &reloadTestPlugin{}
	var setups, teardowns, activates, deactivates, reloads atomic.Int32
	var hookSawPrev atomic.Bool
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("inplace", ScopeAccount),
			Setup: func(*Context) (any, error) {
				setups.Add(1)
				return instance, nil
			},
			Activate:   func(*Context) error { activates.Add(1); return nil },
			Deactivate: func(*Context) error { deactivates.Add(1); return nil },
			Teardown:   func(*Context) error { teardowns.Add(1); return nil },
			Reload: func(prev any, _ *Context) (any, error) {
				reloads.Add(1)
				if prev == instance {
					hookSawPrev.Store(true)
				}
				instance.reloads.Add(1)
				return prev, nil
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

	if err := h.ReloadPlugin(ctx, "inplace"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if setups.Load() != 1 || teardowns.Load() != 0 || deactivates.Load() != 0 {
		t.Fatalf("setups=%d teardowns=%d deactivates=%d, want 1/0/0", setups.Load(), teardowns.Load(), deactivates.Load())
	}
	if activates.Load() != 1 {
		t.Fatalf("activates = %d, want 1 (Activate must not re-run)", activates.Load())
	}
	if reloads.Load() != 1 || !hookSawPrev.Load() {
		t.Fatalf("reloads=%d hookSawPrev=%v", reloads.Load(), hookSawPrev.Load())
	}
	got, ok := h.Get("inplace")
	if !ok || got != instance {
		t.Fatalf("instance = %#v/%v, want the original pointer", got, ok)
	}
	if instance.reloads.Load() != 1 {
		t.Fatalf("instance reloads = %d, want 1", instance.reloads.Load())
	}
	if instance.closed.Load() {
		t.Fatal("in-place reload must not close the instance")
	}
}

func TestInPlaceReloadRollbackOnError(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	oldInstance := &reloadTestPlugin{}
	failedInstance := &reloadTestPlugin{}
	var fail atomic.Bool
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("inplace", ScopeAccount),
			Setup: func(*Context) (any, error) {
				return oldInstance, nil
			},
			Teardown: func(*Context) error {
				return errors.New("teardown must not run for in-place reload")
			},
			Reload: func(prev any, _ *Context) (any, error) {
				if fail.Load() {
					return failedInstance, errors.New("reload boom")
				}
				return prev, nil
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

	fail.Store(true)
	err = h.ReloadPlugin(ctx, "inplace")
	if err == nil || !strings.Contains(err.Error(), "reload boom") {
		t.Fatalf("ReloadPlugin err = %v, want reload error", err)
	}
	if got, ok := h.Get("inplace"); !ok || got != oldInstance {
		t.Fatalf("instance after failed reload = %#v/%v, want old instance", got, ok)
	}
	if !failedInstance.closed.Load() {
		t.Fatal("failed Reload result should be closed when it implements io.Closer")
	}
	if oldInstance.closed.Load() {
		t.Fatal("old instance must stay open after failed reload")
	}
	// 失败不改变插件可用性：再次重载应当成功。
	fail.Store(false)
	if err := h.ReloadPlugin(ctx, "inplace"); err != nil {
		t.Fatalf("second ReloadPlugin: %v", err)
	}
	if got, _ := h.Get("inplace"); got != oldInstance {
		t.Fatal("instance changed after successful in-place reload")
	}
}

func TestInPlaceReloadPreservesStateMatchersAndSubscriptions(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	store := state.NewMemory()

	reg := NewRegistry()
	var hits, events atomic.Int32
	var stateSeen atomic.Bool
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("inplace", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				if err := pctx.State.Put(ctx, "inplace", "key", []byte("value")); err != nil {
					return nil, err
				}
				if pctx.Engine != nil {
					pctx.Engine.OnCommand("group_message", "inplace-cmd").ID("inplace/cmd").Handle(func(*engine.Context) error {
						hits.Add(1)
						return nil
					})
				}
				pctx.Bus.Subscribe("inplace.event", func(context.Context, any) error {
					events.Add(1)
					return nil
				})
				return "inplace", nil
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				raw, err := pctx.State.Get(ctx, "inplace", "key")
				if err == nil && string(raw) == "value" {
					stateSeen.Store(true)
				}
				return prev, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Engine: eng, State: store, Bus: bus,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()

	if err := h.ReloadPlugin(ctx, "inplace"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if !stateSeen.Load() {
		t.Fatal("state.Store data did not survive in-place reload")
	}

	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: "group_message", Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/inplace-cmd"}},
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("process: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("matcher hits = %d, want 1 (matchers kept, not duplicated)", hits.Load())
	}
	if err := bus.Publish(ctx, "inplace.event", nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if events.Load() != 1 {
		t.Fatalf("bus deliveries = %d, want 1 (subscriptions kept, not duplicated)", events.Load())
	}
}

func TestReloadWithoutHookPreservesStateStore(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	reg := NewRegistry()
	var setups atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("stateful", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				setups.Add(1)
				count := 0
				raw, err := pctx.State.Get(ctx, "stateful", "count")
				switch {
				case err == nil:
					count, _ = strconv.Atoi(string(raw))
				case !errors.Is(err, state.ErrNotFound):
					return nil, err
				}
				count++
				if err := pctx.State.Put(ctx, "stateful", "count", []byte(strconv.Itoa(count))); err != nil {
					return nil, err
				}
				return "stateful", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, State: store})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	// 无 Reload 钩子：走 Teardown + Setup，state.Store 数据仍然保留。
	if err := h.ReloadPlugin(ctx, "stateful"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if setups.Load() != 2 {
		t.Fatalf("setups = %d, want 2", setups.Load())
	}
	if raw, err := store.Get(ctx, "plugin/stateful/stateful", "count"); err != nil || string(raw) != "2" {
		t.Fatalf("state after reload = %q/%v, want 2", raw, err)
	}
	// Disable + Enable 同样保留 state.Store：Setup 读到 2 并写回 3，而不是从 0 重来。
	if err := h.DisablePlugin(ctx, "stateful"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if raw, err := store.Get(ctx, "plugin/stateful/stateful", "count"); err != nil || string(raw) != "2" {
		t.Fatalf("state after disable = %q/%v, want 2", raw, err)
	}
	if err := h.EnablePlugin(ctx, "stateful"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if got := setups.Load(); got != 3 {
		t.Fatalf("setups after enable = %d, want 3", got)
	}
	if raw, err := store.Get(ctx, "plugin/stateful/stateful", "count"); err != nil || string(raw) != "3" {
		t.Fatalf("state after enable = %q/%v, want 3", raw, err)
	}
}

func TestInPlaceReloadPublishesReloadedEvent(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	var inPlace atomic.Bool
	bus.Subscribe(TopicPluginReloaded, func(_ context.Context, payload any) error {
		event, ok := payload.(ReloadedEvent)
		if !ok {
			t.Errorf("payload type = %T", payload)
			return nil
		}
		inPlace.Store(event.InPlace)
		return nil
	})
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("inplace", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "inplace", nil },
			Reload:   func(prev any, _ *Context) (any, error) { return prev, nil },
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
	defer func() { _ = h.Stop(ctx) }()
	if err := h.ReloadPlugin(ctx, "inplace"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if !inPlace.Load() {
		t.Fatal("ReloadedEvent.InPlace = false, want true")
	}
}

func TestInPlaceReloadReturnsNewInstance(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var reloaded bool
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("swap", ScopeAccount),
			Setup: func(*Context) (any, error) {
				return "old", nil
			},
			Reload: func(prev any, _ *Context) (any, error) {
				if prev != "old" {
					t.Errorf("prev = %#v, want old", prev)
				}
				reloaded = true
				return "new", nil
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
	if err := h.ReloadPlugin(ctx, "swap"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if !reloaded {
		t.Fatal("Reload hook was not called")
	}
	if got, _ := h.Get("swap"); got != "new" {
		t.Fatalf("instance = %#v, want new", got)
	}
}

// TestDependentResolvesNewInstanceAfterDependencyReload 覆盖 #308：同 scope 依赖
// 被 reload 后，依赖方可以通过 Context.ResolveDep 拿到新实例，DepStale 与
// DependencyStatus 会报告注入引用已过期，并收到 TopicPluginDependencyChanged。
func TestDependentResolvesNewInstanceAfterDependencyReload(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	var changes []DependencyChangedEvent
	bus.Subscribe(TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
		event, ok := payload.(DependencyChangedEvent)
		if !ok {
			t.Errorf("dependency-changed payload type = %T", payload)
			return nil
		}
		changes = append(changes, event)
		return nil
	})

	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("base", ScopeAccount),
			// 无 Reload 钩子：reload 走 Teardown + Setup，旧实例会被 Close。
			Setup: func(*Context) (any, error) { return &reloadTestPlugin{}, nil },
		}
	}); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	var captured *Context
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"base"}
		return &Descriptor{
			Manifest: m,
			Setup: func(pctx *Context) (any, error) {
				captured = pctx
				return "feature", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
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

	oldAny, _ := h.Get("base")
	oldBase, ok := oldAny.(*reloadTestPlugin)
	if !ok {
		t.Fatalf("base instance = %T, want *reloadTestPlugin", oldAny)
	}
	if captured.Services["base"] != oldBase {
		t.Fatal("optional same-scope dependency was not injected at Setup")
	}
	// 同 scope 的 ResolveDep 与跨 scope 一样可用。
	inst, ok := captured.ResolveDep("base")
	if !ok || inst.Value != oldBase || inst.Scope != ScopeAccount || inst.Name != "base" {
		t.Fatalf("ResolveDep(base) before reload = %+v/%v", inst, ok)
	}
	if stale, known := captured.DepStale("base"); !known || stale {
		t.Fatalf("DepStale before reload = %v/%v, want false/true", stale, known)
	}

	if err := h.ReloadPlugin(ctx, "base"); err != nil {
		t.Fatalf("ReloadPlugin(base): %v", err)
	}
	newAny, _ := h.Get("base")
	newBase, ok := newAny.(*reloadTestPlugin)
	if !ok || newBase == oldBase {
		t.Fatalf("base instance after reload = %#v, want a fresh instance", newAny)
	}
	if !oldBase.closed.Load() {
		t.Fatal("old base instance should be closed by the reload")
	}

	// 文档化语义：Setup 时的 Services 快照不会自动更新。
	if captured.Services["base"] != oldBase {
		t.Fatal("Context.Services is a setup-time snapshot; it must not be mutated behind the plugin")
	}
	// 刷新 API 必须看到新实例。
	inst, ok = captured.ResolveDep("base")
	if !ok || inst.Value != newBase {
		t.Fatalf("ResolveDep(base) after reload = %+v/%v, want the new instance", inst, ok)
	}
	if stale, known := captured.DepStale("base"); !known || !stale {
		t.Fatalf("DepStale after reload = %v/%v, want true/true", stale, known)
	}
	status := dependencyStatusFor(t, h, "feature", "base")
	if !status.Present || !status.Stale {
		t.Fatalf("dependency status after reload = %+v, want present+stale", status)
	}

	if len(changes) != 1 {
		t.Fatalf("dependency-changed events = %+v, want 1", changes)
	}
	change := changes[0]
	if change.Plugin != "feature" || change.Name != "base" || change.Scope != ScopeAccount ||
		!change.Present || change.Reason != "reloaded" || !change.Generation.Valid() {
		t.Fatalf("dependency-changed event = %+v", change)
	}
}

// TestDisableDependencyMarksDependentsUnavailable 覆盖 #308 的 disable 侧：
// 可选依赖被停用后依赖方继续运行（#180），但必须能观察到依赖已不可用。
func TestDisableDependencyMarksDependentsUnavailable(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	var changes []DependencyChangedEvent
	bus.Subscribe(TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
		if event, ok := payload.(DependencyChangedEvent); ok {
			changes = append(changes, event)
		}
		return nil
	})

	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("base", ScopeAccount),
			Setup:    func(*Context) (any, error) { return &reloadTestPlugin{}, nil },
		}
	}); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	var captured *Context
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"base"}
		return &Descriptor{
			Manifest: m,
			Setup: func(pctx *Context) (any, error) {
				captured = pctx
				return "feature", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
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

	if err := h.DisablePlugin(ctx, "base"); err != nil {
		t.Fatalf("DisablePlugin(base): %v", err)
	}
	if _, ok := h.Get("feature"); !ok {
		t.Fatal("optional dependent should keep running after disabling its dependency (#180)")
	}
	if _, ok := captured.ResolveDep("base"); ok {
		t.Fatal("ResolveDep(base) should fail after the dependency was disabled")
	}
	if stale, known := captured.DepStale("base"); !known || !stale {
		t.Fatalf("DepStale after disable = %v/%v, want true/true", stale, known)
	}
	status := dependencyStatusFor(t, h, "feature", "base")
	if status.Present || !status.Stale {
		t.Fatalf("dependency status after disable = %+v, want absent+stale", status)
	}
	if len(changes) != 1 || changes[0].Name != "base" || changes[0].Present || changes[0].Reason != "disabled" {
		t.Fatalf("dependency-changed events after disable = %+v", changes)
	}

	// 重新启用后用同一个刷新 API 拿到新实例。
	if err := h.EnablePlugin(ctx, "base"); err != nil {
		t.Fatalf("EnablePlugin(base): %v", err)
	}
	newAny, _ := h.Get("base")
	inst, ok := captured.ResolveDep("base")
	if !ok || inst.Value != newAny {
		t.Fatalf("ResolveDep(base) after enable = %+v/%v, want %#v", inst, ok, newAny)
	}
	if stale, known := captured.DepStale("base"); !known || !stale {
		t.Fatalf("DepStale after enable = %v/%v, want true/true (new instance)", stale, known)
	}
	if len(changes) != 2 || !changes[1].Present || changes[1].Reason != "enabled" {
		t.Fatalf("dependency-changed events after enable = %+v", changes)
	}
}

// TestReloadDependencyRefusedWhileRequiredDependentLoaded 覆盖 #308 的拒绝侧：
// 必选依赖方仍加载时，依赖的 reload/disable 必须显式拒绝，而不是静默让
// 依赖方继续持有被拆除的实例。
func TestReloadDependencyRefusedWhileRequiredDependentLoaded(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("base", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "base", nil },
		}
	}); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("feature", ScopeAccount, "base"),
			Setup:    func(*Context) (any, error) { return "feature", nil },
		}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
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

	err = h.ReloadPlugin(ctx, "base")
	if err == nil || !strings.Contains(err.Error(), "required by") || !strings.Contains(err.Error(), "feature") {
		t.Fatalf("ReloadPlugin(base) err = %v, want required-by refusal", err)
	}
	if got, ok := h.Get("base"); !ok || got != "base" {
		t.Fatalf("base after refused reload = %#v/%v, want unchanged", got, ok)
	}
	if _, ok := h.Get("feature"); !ok {
		t.Fatal("dependent must stay loaded after a refused reload")
	}
}

// TestDependencyChangedEventOnlyTargetsDeclaredDependents 校验通知只发给声明了
// 该依赖的插件（#308）：无关插件不应被依赖变化事件打扰。
func TestDependencyChangedEventOnlyTargetsDeclaredDependents(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	var changes []DependencyChangedEvent
	bus.Subscribe(TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
		if event, ok := payload.(DependencyChangedEvent); ok {
			changes = append(changes, event)
		}
		return nil
	})
	reg := NewRegistry()
	must := func(f Factory) {
		t.Helper()
		if err := reg.Register(f); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	must(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("base", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "base", nil },
		}
	})
	must(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"base"}
		return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "feature", nil }}
	})
	must(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("other", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "other", nil },
		}
	})
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()

	if err := h.ReloadPlugin(ctx, "base"); err != nil {
		t.Fatalf("ReloadPlugin(base): %v", err)
	}
	if len(changes) != 1 || changes[0].Plugin != "feature" {
		t.Fatalf("dependency-changed events = %+v, want only feature", changes)
	}
}
