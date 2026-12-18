package wasm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestWasmOptionsNowUsedByHostFunction 覆盖 #401：Options.Now 必须作为
// host_now 的确定性时间源被调用，而不是被忽略退回 time.Now。
func TestWasmOptionsNowUsedByHostFunction(t *testing.T) {
	ctx := context.Background()
	path := writeFixture(t, fixtureOptions{})
	fixed := time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC)
	var calls atomic.Int32
	p, err := New(ctx, path, testManifest("clocked"), Options{
		Now: func() time.Time {
			calls.Add(1)
			return fixed
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	for i := range 2 {
		if _, err := p.Handle(ctx, testEvent()); err != nil {
			t.Fatalf("Handle %d: %v", i, err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("Options.Now calls = %d, want 2 (one per guest handle)", got)
	}
}

type perEffectFailEmitter struct {
	mu    sync.Mutex
	calls []string
}

func (e *perEffectFailEmitter) Emit(_ context.Context, eff effect.Effect) error {
	text := ""
	if len(eff.Message.Segments) > 0 {
		text = eff.Message.Segments[0].Text
	}
	e.mu.Lock()
	e.calls = append(e.calls, text)
	e.mu.Unlock()
	return errors.New("emit-" + text)
}

func (e *perEffectFailEmitter) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

// TestWasmEmitErrorAggregation 覆盖 #401：一个 guest 响应里的多个效果必须全部
// 尝试提交，并把每个效果的错误带索引聚合返回，不能中途静默截断。
func TestWasmEmitErrorAggregation(t *testing.T) {
	response := `{"schema":1,"effects":[` +
		`{"action":"send","message":{"segments":[{"type":"text","text":"one"}]}},` +
		`{"action":"send","target":"u1","message":{"segments":[{"type":"text","text":"two"}]}}` +
		`]}`
	eng := engine.New()
	startBridgeHost(t, writeFixture(t, fixtureOptions{response: response}), Options{}, eng)
	em := &perEffectFailEmitter{}
	err := eng.Process(engine.WithEmitter(context.Background(), em), testEvent())
	if err == nil {
		t.Fatal("Process should surface aggregated emit errors")
	}
	if !strings.Contains(err.Error(), "effect[0]") || !strings.Contains(err.Error(), "effect[1]") {
		t.Fatalf("Process error = %v, want per-effect indexes", err)
	}
	for _, want := range []string{"emit-one", "emit-two"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Process error = %v, want %q", err, want)
		}
	}
	if calls := em.snapshot(); len(calls) != 2 || calls[0] != "one" || calls[1] != "two" {
		t.Fatalf("emitter calls = %v, want both effects attempted", calls)
	}
	if _, ok := errors.AsType[*engine.HandlerError](err); !ok {
		t.Fatalf("Process error = %T, want *engine.HandlerError", err)
	}
}

// TestWasmHostReloadDisableRemovesOrphanMatchers 覆盖 #401：WASM 插件经 Host
// Reload/Disable/Stop 后不得残留旧 matcher 导致重复触发；旧实例必须关闭。
func TestWasmHostReloadDisableRemovesOrphanMatchers(t *testing.T) {
	ctx := context.Background()
	path := writeFixture(t, fixtureOptions{})
	factory, err := Factory(path, testManifest("echo"), Options{})
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(factory); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeNode,
		Registry: registry,
		Engine:   eng,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	oldInst, ok := host.Get("echo")
	if !ok {
		t.Fatal("plugin instance missing")
	}
	oldPlugin := oldInst.(*Plugin)

	deliver := func() int {
		t.Helper()
		em := &bridgeEmitter{}
		if err := eng.Process(engine.WithEmitter(ctx, em), testEvent()); err != nil {
			t.Fatalf("Process: %v", err)
		}
		return len(em.snapshot())
	}
	if got := deliver(); got != 1 {
		t.Fatalf("initial effects = %d, want 1", got)
	}

	if err := host.ReloadPlugin(ctx, "echo"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if got := deliver(); got != 1 {
		t.Fatalf("effects after reload = %d, want 1 (no orphan matcher)", got)
	}
	if _, err := oldPlugin.Handle(ctx, testEvent()); !errors.Is(err, ErrClosed) {
		t.Fatalf("old instance Handle after reload = %v, want ErrClosed", err)
	}
	if err := host.DisablePlugin(ctx, "echo"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if got := deliver(); got != 0 {
		t.Fatalf("effects after disable = %d, want 0", got)
	}
	if err := host.EnablePlugin(ctx, "echo"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if got := deliver(); got != 1 {
		t.Fatalf("effects after enable = %d, want 1", got)
	}
	if err := host.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := deliver(); got != 0 {
		t.Fatalf("effects after Stop = %d, want 0", got)
	}
}

// TestWasmConcurrentHandleAndClose 覆盖 #401：Handle 与 Close 并发时必须
// 串行化且只返回成功或 ErrClosed，关闭后 MemorySize 为 0。
func TestWasmConcurrentHandleAndClose(t *testing.T) {
	ctx := context.Background()
	path := writeFixture(t, fixtureOptions{})
	p, err := New(ctx, path, testManifest("closing"), Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			<-start
			effects, err := p.Handle(ctx, testEvent())
			if err == nil {
				if len(effects) != 1 {
					errCh <- errors.New("unexpected empty effects")
				}
				return
			}
			if !errors.Is(err, ErrClosed) {
				errCh <- err
			}
		})
	}
	wg.Go(func() {
		<-start
		if err := p.Close(); err != nil {
			errCh <- err
		}
	})
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Handle/Close: %v", err)
	}
	if p.MemorySize() != 0 {
		t.Fatalf("MemorySize after concurrent Close = %d, want 0", p.MemorySize())
	}
	if _, err := p.Handle(ctx, testEvent()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Handle after Close = %v, want ErrClosed", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
