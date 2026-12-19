package integration

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// lazyEmitter lets a plugin Host be constructed before the Runtime and bound
// once the Runtime exists.
type lazyEmitter struct {
	mu     sync.RWMutex
	target effect.Emitter
}

func (l *lazyEmitter) Set(e effect.Emitter) {
	l.mu.Lock()
	l.target = e
	l.mu.Unlock()
}

func (l *lazyEmitter) Emit(ctx context.Context, e effect.Effect) error {
	l.mu.RLock()
	target := l.target
	l.mu.RUnlock()
	if target == nil {
		return runtime.ErrNotActive
	}
	return target.Emit(ctx, e)
}

type hostRuntimeFixture struct {
	host   *plugin.Host
	engine *engine.Engine
	rt     *runtime.Runtime
	src    *mock.Source
	sink   *recordingSink
	spool  *observingSpool
	wal    *wal.WAL
	ctx    context.Context
}

// startHostRuntime wires a real plugin Host to a real Engine running behind a
// real Runtime with WAL spool and file outbox.
func startHostRuntime(t *testing.T, account identity.AccountRef, reg *plugin.Registry, bus *plugin.Bus, st state.Store, cfg map[string]map[string]any) *hostRuntimeFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	eng := engine.New()
	eng.OnCommand(event.KindGroupMessage, "marker").
		ID("integration/marker").
		Handle(func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "marker"})
		})
	lazy := &lazyEmitter{}
	if st == nil {
		st = state.NewMemory()
	}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    st,
		Emitter:  lazy,
		Config:   cfg,
		Bus:      bus,
	})
	if err != nil {
		t.Fatalf("plugin.NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("host.Start: %v", err)
	}

	walDir := t.TempDir()
	w, err := wal.Open(walDir)
	if err != nil {
		_ = h.Stop(ctx)
		t.Fatalf("wal.Open: %v", err)
	}
	obs := newObservingSpool(w)
	src := mock.NewSource(account)
	sink := newRecordingSink(64)
	codec := pipelineCodec{account: account}
	box, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:         filepath.Join(t.TempDir(), "outbox"),
		Workers:     1,
		MaxAttempts: 2,
		RetryDelay:  time.Millisecond,
		Send: func(ctx context.Context, e effect.Effect) error {
			cmd, err := codec.Encode(e)
			if err != nil {
				return err
			}
			_, err = sink.Send(ctx, cmd)
			return err
		},
	})
	if err != nil {
		_ = w.Close()
		_ = h.Stop(ctx)
		t.Fatalf("fileoutbox.Open: %v", err)
	}
	rt, err := runtime.New(runtime.Config{
		Account:      account,
		Sources:      []transport.Source{src},
		Codec:        codec,
		Spool:        obs,
		Outbox:       box,
		CloseOutbox:  true,
		Handler:      eng,
		Dependencies: app.RuntimeDependencyStatuses(h.DependencyStatus),
	})
	if err != nil {
		_ = box.Close(ctx)
		_ = w.Close()
		_ = h.Stop(ctx)
		t.Fatalf("runtime.New: %v", err)
	}
	lazy.Set(rt)
	if err := rt.Start(ctx); err != nil {
		_ = box.Close(ctx)
		_ = w.Close()
		_ = h.Stop(ctx)
		t.Fatalf("rt.Start: %v", err)
	}
	f := &hostRuntimeFixture{host: h, engine: eng, rt: rt, src: src, sink: sink, spool: obs, wal: w, ctx: ctx}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
		_ = w.Close()
		_ = h.Stop(stopCtx)
	})
	return f
}

func manifestFor(name string, deps, optionalDeps []string) plugin.Manifest {
	return plugin.Manifest{
		APIVersion:   "v2",
		Name:         name,
		Version:      "1.0.0",
		Scope:        plugin.ScopeAccount,
		Source:       plugin.SourceBuiltin,
		Isolation:    plugin.IsolationInProc,
		Deps:         deps,
		OptionalDeps: optionalDeps,
	}
}

type gateEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (g *gateEmitter) Emit(_ context.Context, e effect.Effect) error {
	g.mu.Lock()
	g.effects = append(g.effects, e)
	g.mu.Unlock()
	return nil
}

func (g *gateEmitter) reset() {
	g.mu.Lock()
	g.effects = nil
	g.mu.Unlock()
}

func (g *gateEmitter) snapshot() []effect.Effect {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]effect.Effect(nil), g.effects...)
}

func (g *gateEmitter) texts() []string {
	var out []string
	for _, e := range g.snapshot() {
		var b strings.Builder
		b.WriteString(e.Message.Markdown)
		for _, seg := range e.Message.Segments {
			b.WriteString(seg.Text)
		}
		out = append(out, b.String())
	}
	return out
}

// TestPluginHostEngineEffectLifecycleAndReload drives real plugin lifecycle
// operations (disable/enable/failed in-place reload/reload) through a real
// Engine and Runtime-to-file-outbox effect chain.
func TestPluginHostEngineEffectLifecycleAndReload(t *testing.T) {
	ctx := context.Background()
	bus := plugin.NewBus()
	reg := plugin.NewRegistry()
	st := state.NewMemory()

	type p1Instance struct {
		mu      sync.Mutex
		version int
		closed  atomic.Bool
	}
	var (
		teardownCount atomic.Int32
		failReload    atomic.Bool
		instance      = &p1Instance{version: 1}
		reloadCalls   atomic.Int32
	)

	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: manifestFor("p1", nil, nil),
			Setup: func(pctx *plugin.Context) (any, error) {
				if err := pctx.State.Put(ctx, "p1", "state", []byte("ready")); err != nil {
					return nil, err
				}
				pctx.Engine.OnCommand(event.KindGroupMessage, "hello").
					ID("p1/hello").
					Handle(func(c *engine.Context) error {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "p1:" + c.Event().Chat.ID})
					})
				pctx.Bus.Subscribe("p1.ping", func(ctx context.Context, payload any) error {
					text, _ := payload.(string)
					return pctx.Emitter.Emit(ctx, effect.Effect{
						ID:       "bus-" + text,
						DedupKey: "bus-" + text,
						ShardKey: "bus",
						Action:   effect.ActionSend,
						Chat:     event.Chat{ID: "bus-chat"},
						Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "bus:" + text}}},
					})
				})
				return instance, nil
			},
			Activate: func(*plugin.Context) error { return nil },
			Reload: func(prev any, pctx *plugin.Context) (any, error) {
				reloadCalls.Add(1)
				if failReload.Load() {
					pctx.Engine.OnCommand(event.KindGroupMessage, "leak").
						ID("p1/leak").
						Handle(func(c *engine.Context) error {
							return c.Reply(event.Segment{Type: event.SegmentText, Text: "leaked"})
						})
					pctx.Bus.Subscribe("leak.topic", func(context.Context, any) error {
						return pctx.Emitter.Emit(context.Background(), effect.Effect{
							ID: "leak", DedupKey: "leak", ShardKey: "leak",
							Action: effect.ActionSend, Chat: event.Chat{ID: "leak"},
							Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "leak-bus"}}},
						})
					})
					return prev, errors.New("reload boom")
				}
				inst := prev.(*p1Instance)
				inst.mu.Lock()
				inst.version++
				inst.mu.Unlock()
				return prev, nil
			},
			Teardown: func(*plugin.Context) error {
				teardownCount.Add(1)
				instance.closed.Store(true)
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register p1: %v", err)
	}

	f := startHostRuntime(t, testAccount, reg, bus, st, nil)
	var pushSeq atomic.Int64
	push := func(text string) {
		t.Helper()
		receipt := "d-" + strings.ReplaceAll(text, "/", "") + "-" + string(rune('0'+pushSeq.Add(1)))
		if !f.src.Push(deliveryJSON(receipt, "chat-1", text)) {
			t.Fatalf("Push(%s) failed", text)
		}
	}

	// Normal path: command -> Reply -> Runtime.Emit -> file outbox -> sink.
	push("/hello")
	if got := commandPayload(t, recvWithin(t, f.sink.sent, "hello effect")).Text; got != "p1:chat-1" {
		t.Fatalf("hello effect = %q, want p1:chat-1", got)
	}
	// Plugin direct emitter path and state persistence.
	if err := bus.Publish(ctx, "p1.ping", "one"); err != nil {
		t.Fatalf("bus.Publish p1.ping: %v", err)
	}
	if got := commandPayload(t, recvWithin(t, f.sink.sent, "bus effect")).Text; got != "bus:one" {
		t.Fatalf("bus effect = %q, want bus:one", got)
	}
	// 未声明 StateNamespaces 的 native/builtin 插件状态自动隔离在 plugin/<name>/ 前缀下（#650）。
	if raw, err := st.Get(ctx, "plugin/p1/p1", "state"); err != nil || string(raw) != "ready" {
		t.Fatalf("p1 state = %q, %v", raw, err)
	}
	if raw, err := st.Get(ctx, "p1", "state"); !errors.Is(err, state.ErrNotFound) || len(raw) != 0 {
		t.Fatalf("unscoped p1 state = %q, %v; want ErrNotFound", raw, err)
	}

	// Disable removes matchers and bus subscriptions; flush with /marker.
	if err := f.host.DisablePlugin(ctx, "p1"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if f.host.Loaded("p1") || !f.host.Disabled("p1") {
		t.Fatalf("after disable loaded=%v disabled=%v", f.host.Loaded("p1"), f.host.Disabled("p1"))
	}
	if err := bus.Publish(ctx, "p1.ping", "disabled"); err != nil {
		t.Fatalf("bus.Publish while disabled: %v", err)
	}
	push("/hello")
	push("/marker")
	if got := commandPayload(t, recvWithin(t, f.sink.sent, "marker after disable")).Text; got != "marker" {
		t.Fatalf("effect after disabling p1 = %q, want marker (p1 matcher must be removed)", got)
	}

	// Enable re-registers exactly once (no duplicated handlers).
	if err := f.host.EnablePlugin(ctx, "p1"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	push("/hello")
	if got := commandPayload(t, recvWithin(t, f.sink.sent, "hello after enable")).Text; got != "p1:chat-1" {
		t.Fatalf("hello after enable = %q, want p1:chat-1", got)
	}
	if err := bus.Publish(ctx, "p1.ping", "two"); err != nil {
		t.Fatalf("bus.Publish after enable: %v", err)
	}
	if got := commandPayload(t, recvWithin(t, f.sink.sent, "bus after enable")).Text; got != "bus:two" {
		t.Fatalf("bus effect after enable = %q, want bus:two", got)
	}

	// Failed in-place reload must roll back newly registered matcher and bus
	// subscription while preserving the old matcher working.
	failReload.Store(true)
	if err := f.host.ReloadPlugin(ctx, "p1"); err == nil || !strings.Contains(err.Error(), "reload boom") {
		t.Fatalf("failed ReloadPlugin = %v, want reload boom", err)
	}
	if reloadCalls.Load() != 1 {
		t.Fatalf("reload calls = %d, want 1", reloadCalls.Load())
	}
	push("/leak")
	push("/marker")
	if got := commandPayload(t, recvWithin(t, f.sink.sent, "marker after failed reload")).Text; got != "marker" {
		t.Fatalf("effect after failed reload = %q, want marker (leaked matcher must be rolled back)", got)
	}
	if err := bus.Publish(ctx, "leak.topic", nil); err != nil {
		t.Fatalf("publish leak.topic: %v", err)
	}
	push("/hello")
	if got := commandPayload(t, recvWithin(t, f.sink.sent, "old matcher after failed reload")).Text; got != "p1:chat-1" {
		t.Fatalf("old matcher after failed reload = %q, want p1:chat-1", got)
	}

	// Successful in-place reload increments version, preserves instance and
	// does not duplicate matchers.
	failReload.Store(false)
	if err := f.host.ReloadPlugin(ctx, "p1"); err != nil {
		t.Fatalf("ReloadPlugin success: %v", err)
	}
	got, ok := f.host.Get("p1")
	if !ok || got != instance {
		t.Fatalf("instance after in-place reload = %#v/%v, want preserved instance", got, ok)
	}
	instance.mu.Lock()
	version := instance.version
	instance.mu.Unlock()
	if version != 2 || reloadCalls.Load() != 2 {
		t.Fatalf("version=%d reloads=%d, want 2/2", version, reloadCalls.Load())
	}
	push("/hello")
	if got := commandPayload(t, recvWithin(t, f.sink.sent, "hello after reload")).Text; got != "p1:chat-1" {
		t.Fatalf("hello after reload = %q, want p1:chat-1", got)
	}
	push("/marker")
	if got := commandPayload(t, recvWithin(t, f.sink.sent, "marker after reload")).Text; got != "marker" {
		t.Fatalf("marker after reload = %q, want marker (no duplicate/delayed matcher)", got)
	}
	if teardownCount.Load() != 1 {
		// One teardown from DisablePlugin; in-place reload and EnablePlugin must not
		// tear down old instances additionally.
		t.Fatalf("teardown count = %d, want 1", teardownCount.Load())
	}
}

// TestPluginDependencyChangeCleanupThroughEngine verifies dependency-change
// notifications and cleanup of optional same-scope dependencies are visible
// through real Engine commands/effects and Runtime dependency status.
func TestPluginDependencyChangeCleanupThroughEngine(t *testing.T) {
	ctx := context.Background()
	bus := plugin.NewBus()
	reg := plugin.NewRegistry()

	var baseSeq atomic.Int32
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: manifestFor("base", nil, nil),
			Setup: func(*plugin.Context) (any, error) {
				return "base-v" + string(rune('0'+int(baseSeq.Add(1)))), nil
			},
		}
	}); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	var (
		featureCtxMu sync.Mutex
		featureCtx   *plugin.Context
		changes      []plugin.DependencyChangedEvent
		changesMu    sync.Mutex
	)
	if err := reg.Register(func() *plugin.Descriptor {
		m := manifestFor("feature", nil, []string{"base"})
		return &plugin.Descriptor{
			Manifest: m,
			Setup: func(pctx *plugin.Context) (any, error) {
				featureCtxMu.Lock()
				featureCtx = pctx
				featureCtxMu.Unlock()
				pctx.Engine.OnCommand(event.KindGroupMessage, "dep").
					ID("feature/dep").
					Handle(func(c *engine.Context) error {
						inst, ok := pctx.ResolveDep("base")
						text := "missing"
						if ok {
							text = inst.Value.(string)
						}
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "dep:" + text})
					})
				pctx.Bus.Subscribe(plugin.TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
					ev, ok := payload.(plugin.DependencyChangedEvent)
					if !ok || ev.Plugin != "feature" {
						return nil
					}
					changesMu.Lock()
					changes = append(changes, ev)
					changesMu.Unlock()
					return nil
				})
				return "feature", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
	}

	f := startHostRuntime(t, testAccount, reg, bus, nil, nil)
	pushDep := func(receipt, text string) string {
		t.Helper()
		if !f.src.Push(deliveryJSON(receipt, "chat-dep", text)) {
			t.Fatalf("Push(%s) failed", receipt)
		}
		return commandPayload(t, recvWithin(t, f.sink.sent, "dep effect "+receipt)).Text
	}
	if got := pushDep("dep1", "/dep"); got != "dep:base-v1" {
		t.Fatalf("initial /dep = %q, want dep:base-v1", got)
	}

	if err := f.host.DisablePlugin(ctx, "base"); err != nil {
		t.Fatalf("DisablePlugin(base): %v", err)
	}
	if _, ok := f.host.Get("feature"); !ok {
		t.Fatal("optional dependent feature must stay loaded after base disabled")
	}
	if got := pushDep("dep2", "/dep"); got != "dep:missing" {
		t.Fatalf("/dep after disabling base = %q, want dep:missing", got)
	}
	status := f.host.DependencyStatus()
	foundAbsent := false
	for _, st := range status {
		if st.Plugin == "feature" && st.Name == "base" {
			foundAbsent = true
			if st.Present || !st.Stale {
				t.Fatalf("dependency status after disable = %+v, want absent+stale", st)
			}
		}
	}
	if !foundAbsent {
		t.Fatalf("dependency status missing feature/base: %+v", status)
	}
	if !f.rt.Stale() {
		t.Fatal("runtime must expose stale dependency after base disabled")
	}

	if err := f.host.EnablePlugin(ctx, "base"); err != nil {
		t.Fatalf("EnablePlugin(base): %v", err)
	}
	if got := pushDep("dep3", "/dep"); got != "dep:base-v2" {
		t.Fatalf("/dep after re-enabling base = %q, want dep:base-v2", got)
	}
	if err := f.host.ReloadPlugin(ctx, "base"); err != nil {
		t.Fatalf("ReloadPlugin(base): %v", err)
	}
	if got := pushDep("dep4", "/dep"); got != "dep:base-v3" {
		t.Fatalf("/dep after reloading base = %q, want dep:base-v3", got)
	}

	changesMu.Lock()
	gotChanges := append([]plugin.DependencyChangedEvent(nil), changes...)
	changesMu.Unlock()
	if len(gotChanges) != 3 {
		t.Fatalf("dependency changed events = %+v, want 3 (disabled/enabled/reloaded)", gotChanges)
	}
	wantReasons := []string{"disabled", "enabled", "reloaded"}
	for i, ch := range gotChanges {
		if ch.Name != "base" || ch.Reason != wantReasons[i] || ch.Plugin != "feature" {
			t.Fatalf("change[%d] = %+v, want base/%s", i, ch, wantReasons[i])
		}
	}
	featureCtxMu.Lock()
	fc := featureCtx
	featureCtxMu.Unlock()
	if fc == nil {
		t.Fatal("feature context not captured")
	}
	if stale, known := fc.DepStale("base"); !known || !stale {
		t.Fatalf("feature DepStale(base) = %v/%v, want true/true after replacement", stale, known)
	}
}

// TestTwoPluginHostsShareEngineConcurrentOperations runs two account Hosts
// sharing one Engine and one Bus while concurrently reloading/disabling plugins
// and processing events. Final state must have no duplicate handlers or
// cross-host subscription leaks.
func TestTwoPluginHostsShareEngineConcurrentOperations(t *testing.T) {
	ctx := context.Background()
	eng := engine.New()
	em := &gateEmitter{}
	rootBus := plugin.NewBus()
	accountA := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	accountB := identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}

	makeHost := func(account identity.AccountRef, name string) (*plugin.Host, *atomic.Int32) {
		t.Helper()
		reg := plugin.NewRegistry()
		setups := new(atomic.Int32)
		if err := reg.Register(func() *plugin.Descriptor {
			return &plugin.Descriptor{
				Manifest: manifestFor(name, nil, nil),
				Setup: func(pctx *plugin.Context) (any, error) {
					setups.Add(1)
					pctx.Engine.OnCommand(event.KindGroupMessage, name).
						ID(name + "/cmd").
						Handle(func(c *engine.Context) error {
							return c.Reply(event.Segment{Type: event.SegmentText, Text: name})
						})
					pctx.Bus.Subscribe("shared.topic", func(ctx context.Context, payload any) error {
						label, _ := payload.(string)
						return pctx.Emitter.Emit(ctx, effect.Effect{
							ID:       name + "-" + label,
							DedupKey: name + "-" + label,
							ShardKey: name,
							Action:   effect.ActionSend,
							Chat:     event.Chat{ID: "bus"},
							Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: name + ":" + label}}},
						})
					})
					return name + "-instance", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register %s: %v", name, err)
		}
		h, err := plugin.NewHost(plugin.HostConfig{
			Scope:    plugin.ScopeAccount,
			Account:  &account,
			Registry: reg,
			Engine:   eng,
			State:    state.NewMemory(),
			Emitter:  em,
			Bus:      rootBus,
		})
		if err != nil {
			t.Fatalf("NewHost %s: %v", name, err)
		}
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start %s: %v", name, err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		return h, setups
	}

	hostA, setupsA := makeHost(accountA, "pa")
	hostB, setupsB := makeHost(accountB, "pb")

	ev := func(name string) event.Event {
		return event.Event{
			ID: "ev-" + name, DedupKey: "d-" + name, Kind: event.KindGroupMessage, Seq: 1,
			Tenant: "t", Platform: "p", Account: "a",
			Chat:     event.Chat{ID: "chat"},
			Sender:   event.User{ID: "u"},
			Segments: []event.Segment{{Type: event.SegmentText, Text: "/" + name}},
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	const workers = 4
	const rounds = 25
	for range workers {
		wg.Go(func() {
			<-start
			for range rounds {
				_ = eng.Process(engine.WithEmitter(ctx, em), ev("pa"))
				_ = eng.Process(engine.WithEmitter(ctx, em), ev("pb"))
				_ = rootBus.Publish(ctx, "shared.topic", "x")
			}
		})
	}
	wg.Go(func() {
		<-start
		for range rounds {
			_ = hostA.ReloadPlugin(ctx, "pa")
		}
	})
	wg.Go(func() {
		<-start
		for range rounds {
			_ = hostB.DisablePlugin(ctx, "pb")
			_ = hostB.EnablePlugin(ctx, "pb")
		}
	})
	close(start)
	wg.Wait()

	if err := hostB.EnablePlugin(ctx, "pb"); err != nil {
		t.Fatalf("final EnablePlugin(pb): %v", err)
	}
	if setupsA.Load() == 0 || setupsB.Load() == 0 {
		t.Fatalf("setups A=%d B=%d, want >0", setupsA.Load(), setupsB.Load())
	}

	// After all concurrent operations settle, each command must execute exactly
	// once and shared bus subscriptions must deliver once per host.
	em.reset()
	if err := eng.Process(engine.WithEmitter(ctx, em), ev("pa")); err != nil {
		t.Fatalf("Process /pa: %v", err)
	}
	if err := eng.Process(engine.WithEmitter(ctx, em), ev("pb")); err != nil {
		t.Fatalf("Process /pb: %v", err)
	}
	if err := rootBus.Publish(ctx, "shared.topic", "final"); err != nil {
		t.Fatalf("Publish shared.topic: %v", err)
	}
	texts := em.texts()
	counts := make(map[string]int)
	for _, text := range texts {
		counts[text]++
	}
	for _, want := range []string{"pa", "pb", "pa:final", "pb:final"} {
		if counts[want] != 1 {
			t.Fatalf("effect %q count = %d (all=%v), want exactly 1", want, counts[want], counts)
		}
	}
	if len(texts) != 4 {
		t.Fatalf("final effects = %v, want exactly 4", texts)
	}
}
