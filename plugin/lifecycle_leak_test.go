package plugin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func lifecycleEvent(text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

// TestFailedInPlaceReloadDoesNotLeaveMatchers 覆盖 #358：原地 Reload 钩子失败时
// 必须回滚本次新注册代次的 matcher 与 Bus 订阅，同时保留旧实例的路由/订阅。
func TestFailedInPlaceReloadDoesNotLeaveMatchers(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	eng := engine.New()
	reg := NewRegistry()
	var keepHits, leakedHits, keepBus, leakedBus atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("p", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "keep").ID("p/keep").Handle(func(*engine.Context) error {
					keepHits.Add(1)
					return nil
				})
				pctx.Bus.Subscribe("keep.event", func(context.Context, any) error {
					keepBus.Add(1)
					return nil
				})
				return "p-old", nil
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "leaked").ID("p/leaked").Handle(func(*engine.Context) error {
					leakedHits.Add(1)
					return nil
				})
				pctx.Bus.Subscribe("leaked.event", func(context.Context, any) error {
					leakedBus.Add(1)
					return nil
				})
				return prev, errors.New("reload boom")
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Engine: eng, Bus: bus,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()

	if err := eng.Process(ctx, lifecycleEvent("/keep")); err != nil {
		t.Fatalf("process keep: %v", err)
	}
	if keepHits.Load() != 1 {
		t.Fatalf("keep hits = %d, want 1", keepHits.Load())
	}

	if err := h.ReloadPlugin(ctx, "p"); err == nil || !strings.Contains(err.Error(), "reload boom") {
		t.Fatalf("ReloadPlugin err = %v, want reload boom", err)
	}
	if err := eng.Process(ctx, lifecycleEvent("/leaked")); err != nil {
		t.Fatalf("process leaked: %v", err)
	}
	if leakedHits.Load() != 0 {
		t.Fatalf("failed reload leaked matcher: hits=%d", leakedHits.Load())
	}
	// 旧路由必须保持可用且没有被移除。
	if err := eng.Process(ctx, lifecycleEvent("/keep")); err != nil {
		t.Fatalf("process keep after failed reload: %v", err)
	}
	if keepHits.Load() != 2 {
		t.Fatalf("old matcher lost after failed reload: hits=%d, want 2", keepHits.Load())
	}
	if err := bus.Publish(ctx, "keep.event", nil); err != nil {
		t.Fatalf("publish keep.event: %v", err)
	}
	if err := bus.Publish(ctx, "leaked.event", nil); err != nil {
		t.Fatalf("publish leaked.event: %v", err)
	}
	if keepBus.Load() != 1 {
		t.Fatalf("old bus subscription lost after failed reload: %d, want 1", keepBus.Load())
	}
	if leakedBus.Load() != 0 {
		t.Fatalf("failed reload leaked bus subscription: %d", leakedBus.Load())
	}
	if got, ok := h.Get("p"); !ok || got != "p-old" {
		t.Fatalf("instance after failed reload = %#v/%v, want p-old", got, ok)
	}
}

// TestReloadDoubleActivateFailureLeavesNoInstance 覆盖 #358：Reload 重建与
// 回滚重建的 Activate 都失败后，插件被标记停用且不得残留在 instances 中，
// Get/ResolveGeneration 均不可解析。
func TestReloadDoubleActivateFailureLeavesNoInstance(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var failActivate atomic.Bool
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("p", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "p-instance", nil },
			Activate: func(*Context) error {
				if failActivate.Load() {
					return errors.New("activate boom")
				}
				return nil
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

	failActivate.Store(true)
	err = h.ReloadPlugin(ctx, "p")
	if err == nil || !strings.Contains(err.Error(), "marked disabled") {
		t.Fatalf("ReloadPlugin err = %v, want marked disabled", err)
	}
	if _, ok := h.Get("p"); ok {
		t.Fatal("disabled plugin instance still present in instances")
	}
	if _, ok := h.ResolveGeneration(ScopeAccount, "p"); ok {
		t.Fatal("disabled plugin still resolvable through ResolveGeneration")
	}
	if h.Loaded("p") {
		t.Fatal("Loaded reports true for disabled plugin")
	}
	if !h.Disabled("p") {
		t.Fatal("plugin should be marked disabled")
	}

	// 修复 Activate 后通过 EnablePlugin 重试应成功。
	failActivate.Store(false)
	if err := h.EnablePlugin(ctx, "p"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if _, ok := h.Get("p"); !ok {
		t.Fatal("plugin missing after EnablePlugin")
	}
}

// TestActivateFailureRemovesRegistrationGroups 覆盖 #358：Activate 失败回滚
// 必须移除引擎注册组，重试 Start 不会叠加重复 handler。
func TestActivateFailureRemovesRegistrationGroups(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	eng := engine.New()
	var failActivate atomic.Bool
	failActivate.Store(true)
	var hits atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("p", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "hit").ID("p/hit").Handle(func(*engine.Context) error {
					hits.Add(1)
					return nil
				})
				return "p", nil
			},
			Activate: func(*Context) error {
				if failActivate.Load() {
					return errors.New("activate boom")
				}
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err == nil || !strings.Contains(err.Error(), "activate boom") {
		t.Fatalf("Start err = %v, want activate boom", err)
	}
	if err := eng.Process(ctx, lifecycleEvent("/hit")); err != nil {
		t.Fatalf("process after failed activate: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("registration survived failed Activate: hits=%d", hits.Load())
	}
	if _, ok := h.Get("p"); ok {
		t.Fatal("instance survived failed Activate")
	}

	failActivate.Store(false)
	if err := h.Start(ctx); err != nil {
		t.Fatalf("retry Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if err := eng.Process(ctx, lifecycleEvent("/hit")); err != nil {
		t.Fatalf("process after retry: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("retry produced duplicate handlers: hits=%d, want 1", hits.Load())
	}
}

// TestStopRemovesRegistrationGroups 覆盖 #358：Host.Stop 必须移除引擎注册组
// 与 Host 归属 Bus 订阅；再次 Start 不会重复回调旧 handler。
func TestStopRemovesRegistrationGroups(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	eng := engine.New()
	bus := NewBus()
	var hits, busHits atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("p", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "hit").ID("p/hit").Handle(func(*engine.Context) error {
					hits.Add(1)
					return nil
				})
				pctx.Bus.Subscribe("p.event", func(context.Context, any) error {
					busHits.Add(1)
					return nil
				})
				return "p", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng, Bus: bus,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := eng.Process(ctx, lifecycleEvent("/hit")); err != nil {
		t.Fatalf("process: %v", err)
	}
	if err := bus.Publish(ctx, "p.event", nil); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if hits.Load() != 1 || busHits.Load() != 1 {
		t.Fatalf("initial hits=%d bus=%d, want 1/1", hits.Load(), busHits.Load())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := eng.Process(ctx, lifecycleEvent("/hit")); err != nil {
		t.Fatalf("process after Stop: %v", err)
	}
	if err := bus.Publish(ctx, "p.event", nil); err != nil {
		t.Fatalf("publish after Stop: %v", err)
	}
	if hits.Load() != 1 || busHits.Load() != 1 {
		t.Fatalf("registration survived Stop: hits=%d bus=%d", hits.Load(), busHits.Load())
	}

	if err := h.Start(ctx); err != nil {
		t.Fatalf("restart: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if err := eng.Process(ctx, lifecycleEvent("/hit")); err != nil {
		t.Fatalf("process after restart: %v", err)
	}
	if err := bus.Publish(ctx, "p.event", nil); err != nil {
		t.Fatalf("publish after restart: %v", err)
	}
	if hits.Load() != 2 || busHits.Load() != 2 {
		t.Fatalf("restart duplicated handlers: hits=%d bus=%d, want 2/2", hits.Load(), busHits.Load())
	}
}

// TestLateSetupBusSubscriptionRemovedAfterTimeout 覆盖 #358：超时 Setup 的
// 迟到 goroutine 不能再向插件总线订阅或收到事件；超时前已建立的订阅也要清掉。
func TestLateSetupBusSubscriptionRemovedAfterTimeout(t *testing.T) {
	// #729：超时 Setup 的迟到总线订阅清理在 synctest 气泡内验证（本文件无 leaktest）。
	synctest.Test(t, func(t *testing.T) {
		bus := NewBus()
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		lateDone := make(chan struct{})
		var hits atomic.Int32
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("slow", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctx.Bus.Subscribe("early.event", func(context.Context, any) error {
						hits.Add(1)
						return nil
					})
					<-release
					pctx.Bus.Subscribe("late.event", func(context.Context, any) error {
						hits.Add(1)
						return nil
					})
					close(lateDone)
					return "slow", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Bus: bus,
			SetupTimeout: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() {
			releaseNow()
			_ = h.Stop(context.Background())
		})
		ctx := context.Background()
		if err := h.Start(ctx); err == nil {
			t.Fatal("expected setup timeout")
		}
		releaseNow()
		select {
		case <-lateDone:
		case <-time.After(2 * time.Second):
			t.Fatal("late setup did not finish")
		}
		if err := bus.Publish(ctx, "early.event", nil); err != nil {
			t.Fatalf("publish early.event: %v", err)
		}
		if err := bus.Publish(ctx, "late.event", nil); err != nil {
			t.Fatalf("publish late.event: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("timed-out setup retained bus subscriptions: hits=%d", hits.Load())
		}
	})
}
