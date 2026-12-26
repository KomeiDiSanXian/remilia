package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// waitLateSetupCleared 在测试钩子通知 Host 已清理迟到 Setup 后返回，避免依赖轮询。
func waitLateSetupCleared(t *testing.T, h *Host, name string, cleared <-chan string) {
	t.Helper()
	select {
	case got := <-cleared:
		if got != name {
			t.Fatalf("late setup cleared for %q, want %q", got, name)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("late setup for %q was not cleared", name)
	}
}

// TestActivateTimeoutFencesLateSideEffectsAndBlocksRetry 覆盖 #401：
// Activate 超时后必须清理已注册 matcher/订阅、fence 迟到注册，并在迟到
// goroutine 退出前阻止重新 Prepare；退出后恢复可用。
func TestActivateTimeoutFencesLateSideEffectsAndBlocksRetry(t *testing.T) {
	// #729：超时围栏与迟到副作用清理在 synctest 气泡内使用虚拟时钟验证。
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng := engine.New()
		bus := NewBus()
		reg := NewRegistry()

		var hits, busHits atomic.Int32
		var attempts atomic.Int32
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		started := make(chan struct{})
		lateDone := make(chan struct{})
		cleared := make(chan string, 1)

		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("slow-act", ScopeAccount),
				Setup:    func(*Context) (any, error) { return &reloadTestPlugin{}, nil },
				Activate: func(pctx *Context) error {
					if attempts.Add(1) > 1 {
						return nil
					}
					pctx.Engine.OnCommand(event.KindGroupMessage, "early-act").ID("slow-act/early").Handle(func(*engine.Context) error {
						hits.Add(1)
						return nil
					})
					pctx.Bus.Subscribe("act.early", func(context.Context, any) error {
						busHits.Add(1)
						return nil
					})
					close(started)
					<-release
					pctx.Engine.OnCommand(event.KindGroupMessage, "late-act").ID("slow-act/late").Handle(func(*engine.Context) error {
						hits.Add(1)
						return nil
					})
					pctx.Bus.Subscribe("act.late", func(context.Context, any) error {
						busHits.Add(1)
						return nil
					})
					close(lateDone)
					return nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng, Bus: bus,
			SetupTimeout: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() {
			releaseNow()
			_ = h.Stop(context.Background())
		})
		h.onLateSetupClear = func(name string) { cleared <- name }

		startErr := make(chan error, 1)
		go func() { startErr <- h.Start(ctx) }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("Activate did not start")
		}
		err = <-startErr
		if err == nil || !strings.Contains(err.Error(), "activate") || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Start err = %v, want activate deadline exceeded", err)
		}
		if _, ok := h.Get("slow-act"); ok {
			t.Fatal("timed-out plugin instance still registered")
		}
		if err := eng.Process(ctx, lifecycleEvent("/early-act")); err != nil {
			t.Fatalf("process early command: %v", err)
		}
		if err := bus.Publish(ctx, "act.early", nil); err != nil {
			t.Fatalf("publish early event: %v", err)
		}
		if hits.Load() != 0 || busHits.Load() != 0 {
			t.Fatalf("early Activate side effects leaked: hits=%d bus=%d", hits.Load(), busHits.Load())
		}
		if err := h.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "timed-out setup still running") {
			t.Fatalf("Prepare while late Activate running = %v, want timed-out setup error", err)
		}

		releaseNow()
		select {
		case <-lateDone:
		case <-time.After(2 * time.Second):
			t.Fatal("late Activate did not finish")
		}
		waitLateSetupCleared(t, h, "slow-act", cleared)

		if err := eng.Process(ctx, lifecycleEvent("/late-act")); err != nil {
			t.Fatalf("process late command: %v", err)
		}
		if err := bus.Publish(ctx, "act.late", nil); err != nil {
			t.Fatalf("publish late event: %v", err)
		}
		if hits.Load() != 0 || busHits.Load() != 0 {
			t.Fatalf("late Activate side effects survived timeout: hits=%d bus=%d", hits.Load(), busHits.Load())
		}
		// 迟到 goroutine 退出后可以重新启动。
		if err := h.Start(ctx); err != nil {
			t.Fatalf("restart after late Activate: %v", err)
		}
		if h.Generation() == 0 {
			t.Fatal("restart did not allocate a generation")
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// TestReloadTimeoutRollsBackRegistrationsAndClosesTimedOutInstance 覆盖 #401：
// Reload 超时必须回滚新代次 matcher/订阅、保留旧实例，并关闭超时后返回的新实例；
// 迟到 goroutine 退出前阻止其他生命周期操作，退出后恢复重载。
func TestReloadTimeoutRollsBackRegistrationsAndClosesTimedOutInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng := engine.New()
		bus := NewBus()
		reg := NewRegistry()

		oldInstance := &reloadTestPlugin{}
		var newInstance *reloadTestPlugin
		var calls atomic.Int32
		var keepHits, leakedHits, keepBus, leakedBus atomic.Int32
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		started := make(chan struct{})
		lateDone := make(chan struct{})
		cleared := make(chan string, 1)

		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("flaky", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctx.Engine.OnCommand(event.KindGroupMessage, "keep-reload").ID("flaky/keep").Handle(func(*engine.Context) error {
						keepHits.Add(1)
						return nil
					})
					pctx.Bus.Subscribe("keep.event", func(context.Context, any) error {
						keepBus.Add(1)
						return nil
					})
					return oldInstance, nil
				},
				Reload: func(prev any, pctx *Context) (any, error) {
					if calls.Add(1) > 1 {
						return prev, nil
					}
					pctx.Engine.OnCommand(event.KindGroupMessage, "leak-reload").ID("flaky/leak-early").Handle(func(*engine.Context) error {
						leakedHits.Add(1)
						return nil
					})
					pctx.Bus.Subscribe("leak.early", func(context.Context, any) error {
						leakedBus.Add(1)
						return nil
					})
					close(started)
					<-release
					pctx.Engine.OnCommand(event.KindGroupMessage, "late-reload").ID("flaky/leak-late").Handle(func(*engine.Context) error {
						leakedHits.Add(1)
						return nil
					})
					pctx.Bus.Subscribe("leak.late", func(context.Context, any) error {
						leakedBus.Add(1)
						return nil
					})
					newInstance = &reloadTestPlugin{}
					close(lateDone)
					return newInstance, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng, Bus: bus,
			SetupTimeout: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() {
			releaseNow()
			_ = h.Stop(context.Background())
		})
		h.onLateSetupClear = func(name string) { cleared <- name }
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}

		reloadErr := make(chan error, 1)
		go func() { reloadErr <- h.ReloadPlugin(ctx, "flaky") }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("Reload hook did not start")
		}
		err = <-reloadErr
		if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "reload") {
			t.Fatalf("ReloadPlugin err = %v, want reload deadline exceeded", err)
		}
		if got, ok := h.Get("flaky"); !ok || got != oldInstance {
			t.Fatalf("instance after timed-out reload = (%#v,%v), want old instance", got, ok)
		}
		if err := eng.Process(ctx, lifecycleEvent("/keep-reload")); err != nil {
			t.Fatalf("process old command: %v", err)
		}
		if err := eng.Process(ctx, lifecycleEvent("/leak-reload")); err != nil {
			t.Fatalf("process leaked command: %v", err)
		}
		if err := bus.Publish(ctx, "keep.event", nil); err != nil {
			t.Fatalf("publish old event: %v", err)
		}
		if err := bus.Publish(ctx, "leak.early", nil); err != nil {
			t.Fatalf("publish leaked event: %v", err)
		}
		if keepHits.Load() != 1 || keepBus.Load() != 1 {
			t.Fatalf("old instance lost after timeout: hits=%d bus=%d", keepHits.Load(), keepBus.Load())
		}
		if leakedHits.Load() != 0 || leakedBus.Load() != 0 {
			t.Fatalf("timed-out reload side effects survived: hits=%d bus=%d", leakedHits.Load(), leakedBus.Load())
		}
		if err := h.ReloadPlugin(ctx, "flaky"); err == nil || !strings.Contains(err.Error(), "timed-out setup still running") {
			t.Fatalf("second ReloadPlugin while late reload running = %v, want timed-out error", err)
		}
		if err := h.DisablePlugin(ctx, "flaky"); err == nil || !strings.Contains(err.Error(), "timed-out setup still running") {
			t.Fatalf("DisablePlugin while late reload running = %v, want timed-out error", err)
		}

		releaseNow()
		select {
		case <-lateDone:
		case <-time.After(2 * time.Second):
			t.Fatal("late Reload hook did not finish")
		}
		waitLateSetupCleared(t, h, "flaky", cleared)
		if newInstance == nil || !newInstance.closed.Load() {
			t.Fatal("timed-out Reload returned a new instance that was not closed")
		}
		if oldInstance.closed.Load() {
			t.Fatal("old instance must remain open after timed-out in-place reload")
		}
		if err := eng.Process(ctx, lifecycleEvent("/late-reload")); err != nil {
			t.Fatalf("process late leaked command: %v", err)
		}
		if err := bus.Publish(ctx, "leak.late", nil); err != nil {
			t.Fatalf("publish late leaked event: %v", err)
		}
		if leakedHits.Load() != 0 || leakedBus.Load() != 0 {
			t.Fatalf("late Reload side effects survived timeout: hits=%d bus=%d", leakedHits.Load(), leakedBus.Load())
		}
		if err := h.ReloadPlugin(ctx, "flaky"); err != nil {
			t.Fatalf("ReloadPlugin after late cleanup: %v", err)
		}
		if got, _ := h.Get("flaky"); got != oldInstance {
			t.Fatalf("instance after recovery reload = %#v, want old", got)
		}
	})
}

// TestSetupTimeoutClosesLateInstanceAndAllowsRestart 覆盖 #401：超时 Setup
// 迟到返回的实例必须被关闭，迟到 matcher 被丢弃，清理后可重新 Start。
func TestSetupTimeoutClosesLateInstanceAndAllowsRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng := engine.New()
		reg := NewRegistry()
		var attempts atomic.Int32
		var hits atomic.Int32
		var lateInstance *reloadTestPlugin
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		started := make(chan struct{})
		lateDone := make(chan struct{})
		cleared := make(chan string, 1)

		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("slow-setup", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if attempts.Add(1) > 1 {
						pctx.Engine.OnCommand(event.KindGroupMessage, "fresh-cmd").ID("slow-setup/fresh").Handle(func(*engine.Context) error {
							hits.Add(1)
							return nil
						})
						return &reloadTestPlugin{}, nil
					}
					close(started)
					<-release
					pctx.Engine.OnCommand(event.KindGroupMessage, "late-setup").ID("slow-setup/late").Handle(func(*engine.Context) error {
						hits.Add(1)
						return nil
					})
					lateInstance = &reloadTestPlugin{}
					close(lateDone)
					return lateInstance, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng,
			SetupTimeout: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() {
			releaseNow()
			_ = h.Stop(context.Background())
		})
		h.onLateSetupClear = func(name string) { cleared <- name }

		startErr := make(chan error, 1)
		go func() { startErr <- h.Start(ctx) }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("Setup did not start")
		}
		if err := <-startErr; err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Start err = %v, want deadline exceeded", err)
		}
		releaseNow()
		select {
		case <-lateDone:
		case <-time.After(2 * time.Second):
			t.Fatal("late Setup did not finish")
		}
		waitLateSetupCleared(t, h, "slow-setup", cleared)
		if lateInstance == nil || !lateInstance.closed.Load() {
			t.Fatal("timed-out Setup late instance was not closed")
		}
		if err := eng.Process(ctx, lifecycleEvent("/late-setup")); err != nil {
			t.Fatalf("process late setup command: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("late setup matcher survived: hits=%d", hits.Load())
		}
		if err := h.Start(ctx); err != nil {
			t.Fatalf("restart after timeout: %v", err)
		}
		if err := eng.Process(ctx, lifecycleEvent("/fresh-cmd")); err != nil {
			t.Fatalf("process fresh command: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("fresh matcher hits = %d, want 1", hits.Load())
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// TestPrepareFactoryNilRollsBack 覆盖 #401：工厂返回 nil 时必须回滚已 Setup
// 的插件并清理注册。
func TestPrepareFactoryNilRollsBack(t *testing.T) {
	ctx := context.Background()
	t.Run("factory returns nil", func(t *testing.T) {
		eng := engine.New()
		reg := NewRegistry()
		var torndown atomic.Int32
		var hits atomic.Int32
		var nilNext atomic.Bool
		nilNext.Store(true)
		var secondCalls atomic.Int32
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("first", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctx.Engine.OnCommand(event.KindGroupMessage, "first-cmd").ID("first/cmd").Handle(func(*engine.Context) error {
						hits.Add(1)
						return nil
					})
					return "first", nil
				},
				Teardown: func(*Context) error {
					torndown.Add(1)
					return nil
				},
			}
		}); err != nil {
			t.Fatalf("Register first: %v", err)
		}
		if err := reg.Register(func() *Descriptor {
			m := testManifest("second", ScopeAccount, "first")
			if secondCalls.Add(1) > 1 && nilNext.Load() {
				return nil
			}
			return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "second", nil }}
		}); err != nil {
			t.Fatalf("Register second: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(ctx); err == nil || !strings.Contains(err.Error(), "returned nil") {
			t.Fatalf("Start err = %v, want factory returned nil", err)
		}
		if torndown.Load() != 1 {
			t.Fatalf("started plugin teardown = %d, want 1", torndown.Load())
		}
		if h.Generation() != 0 {
			t.Fatalf("generation after failed prepare = %d, want 0", h.Generation())
		}
		if err := eng.Process(ctx, lifecycleEvent("/first-cmd")); err != nil {
			t.Fatalf("process rolled-back command: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("rolled-back matcher survived: hits=%d", hits.Load())
		}
		nilNext.Store(false)
		if err := h.Start(ctx); err != nil {
			t.Fatalf("retry Start: %v", err)
		}
		if err := eng.Process(ctx, lifecycleEvent("/first-cmd")); err != nil {
			t.Fatalf("process retried command: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("retry matcher hits = %d, want 1", hits.Load())
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

type closeErrInstance struct {
	closed atomic.Bool
	err    error
}

func (c *closeErrInstance) Close() error {
	c.closed.Store(true)
	return c.err
}

// TestTeardownAndDeactivateErrorsDuringRollbackAndStop 覆盖 #401：回滚与 Stop
// 期间 teardown/deactivate/close 报错必须聚合返回，同时完成实例、matcher 与
// 订阅清理，且 Host 仍可重新启动。
func TestTeardownAndDeactivateErrorsDuringRollbackAndStop(t *testing.T) {
	ctx := context.Background()
	eng := engine.New()
	bus := NewBus()
	reg := NewRegistry()
	var hits, busHits atomic.Int32
	var failTeardown atomic.Bool
	failTeardown.Store(true)
	var failDeactivate atomic.Bool
	failDeactivate.Store(true)
	var activeClose *closeErrInstance

	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("a", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "a-cmd").ID("a/cmd").Handle(func(*engine.Context) error {
					hits.Add(1)
					return nil
				})
				pctx.Bus.Subscribe("a.event", func(context.Context, any) error {
					busHits.Add(1)
					return nil
				})
				return "a", nil
			},
			Teardown: func(*Context) error {
				if failTeardown.Load() {
					return errors.New("teardown a boom")
				}
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("b", ScopeAccount, "a"),
			Setup: func(pctx *Context) (any, error) {
				activeClose = &closeErrInstance{}
				if failTeardown.Load() {
					activeClose.err = errors.New("close boom")
				}
				pctx.Engine.OnCommand(event.KindGroupMessage, "b-cmd").ID("b/cmd").Handle(func(*engine.Context) error {
					hits.Add(1)
					return nil
				})
				return activeClose, nil
			},
			Activate: func(*Context) error { return nil },
			Deactivate: func(*Context) error {
				if failDeactivate.Load() {
					return errors.New("deactivate b boom")
				}
				return nil
			},
			Teardown: func(*Context) error {
				if failTeardown.Load() {
					return errors.New("teardown b boom")
				}
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	err = h.Stop(ctx)
	if err == nil {
		t.Fatal("Stop should report teardown/deactivate/close errors")
	}
	for _, want := range []string{"deactivate", "teardown a boom", "teardown b boom", "close boom"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Stop err = %v, want %q", err, want)
		}
	}
	if !activeClose.closed.Load() {
		t.Fatal("instance Close not called despite teardown errors")
	}
	if _, ok := h.Get("a"); ok {
		t.Fatal("plugin a survived Stop with errors")
	}
	if _, ok := h.Get("b"); ok {
		t.Fatal("plugin b survived Stop with errors")
	}
	if h.Generation() != 0 {
		t.Fatalf("generation after Stop = %d, want 0", h.Generation())
	}
	if err := eng.Process(ctx, lifecycleEvent("/a-cmd")); err != nil {
		t.Fatalf("process a after Stop: %v", err)
	}
	if err := eng.Process(ctx, lifecycleEvent("/b-cmd")); err != nil {
		t.Fatalf("process b after Stop: %v", err)
	}
	if err := bus.Publish(ctx, "a.event", nil); err != nil {
		t.Fatalf("publish after Stop: %v", err)
	}
	if hits.Load() != 0 || busHits.Load() != 0 {
		t.Fatalf("cleanup incomplete after Stop errors: hits=%d bus=%d", hits.Load(), busHits.Load())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("idempotent Stop: %v", err)
	}
	failTeardown.Store(false)
	failDeactivate.Store(false)
	if err := h.Start(ctx); err != nil {
		t.Fatalf("restart after Stop errors: %v", err)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("final Stop: %v", err)
	}
}

// TestReloadUnknownDisabledAndUnprepared 覆盖 #401：未 Prepare、未知插件、
// 已停用插件的 reload/disable/enable 返回明确错误。
func TestReloadUnknownDisabledAndUnprepared(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("a", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "a", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.ReloadPlugin(ctx, "a"); err == nil || !strings.Contains(err.Error(), "not prepared") {
		t.Fatalf("Reload unprepared = %v, want not prepared", err)
	}
	if err := h.DisablePlugin(ctx, "a"); err == nil || !strings.Contains(err.Error(), "not prepared") {
		t.Fatalf("Disable unprepared = %v, want not prepared", err)
	}
	if err := h.EnablePlugin(ctx, "a"); err == nil || !strings.Contains(err.Error(), "not prepared") {
		t.Fatalf("Enable unprepared = %v, want not prepared", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if err := h.ReloadPlugin(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "not loaded") {
		t.Fatalf("Reload unknown = %v, want not loaded", err)
	}
	if err := h.DisablePlugin(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "not loaded") {
		t.Fatalf("Disable unknown = %v, want not loaded", err)
	}
	if err := h.EnablePlugin(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "not loaded") {
		t.Fatalf("Enable unknown = %v, want not loaded", err)
	}
	if err := h.DisablePlugin(ctx, "a"); err != nil {
		t.Fatalf("Disable a: %v", err)
	}
	if err := h.ReloadPlugin(ctx, "a"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("Reload disabled = %v, want disabled", err)
	}
	if err := h.DisablePlugin(ctx, "a"); err != nil {
		t.Fatalf("Disable already disabled = %v, want idempotent nil", err)
	}
}

// TestInPlaceReloadNewInstanceEmitsDependencyChangedAndAdvancesRevision 覆盖 #401：
// 原地 Reload 返回新实例时，依赖方收到 DependencyChanged/刷新解析，revision
// 变化使 DependencyStatus/DepStale 报告过期。
func TestInPlaceReloadNewInstanceEmitsDependencyChangedAndAdvancesRevision(t *testing.T) {
	ctx := context.Background()
	bus := NewBus()
	var changes []DependencyChangedEvent
	var mu sync.Mutex
	bus.Subscribe(TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
		if ev, ok := payload.(DependencyChangedEvent); ok {
			mu.Lock()
			changes = append(changes, ev)
			mu.Unlock()
		}
		return nil
	})
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("base", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "old", nil },
			Reload:   func(any, *Context) (any, error) { return "new", nil },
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

	status := dependencyStatusFor(t, h, "feature", "base")
	if !status.Present || status.Stale {
		t.Fatalf("status before reload = %+v, want present+fresh", status)
	}
	if err := h.ReloadPlugin(ctx, "base"); err != nil {
		t.Fatalf("ReloadPlugin(base): %v", err)
	}
	if got, _ := h.Get("base"); got != "new" {
		t.Fatalf("base instance = %#v, want new", got)
	}
	if stale, known := captured.DepStale("base"); !known || !stale {
		t.Fatalf("DepStale after in-place reload = %v/%v, want true/true", stale, known)
	}
	inst, ok := captured.ResolveDep("base")
	if !ok || inst.Value != "new" {
		t.Fatalf("ResolveDep after reload = %+v/%v, want new", inst, ok)
	}
	status = dependencyStatusFor(t, h, "feature", "base")
	if !status.Present || !status.Stale {
		t.Fatalf("status after reload = %+v, want present+stale", status)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(changes) != 1 || changes[0].Plugin != "feature" || changes[0].Name != "base" ||
		!changes[0].Present || changes[0].Reason != "reloaded" {
		t.Fatalf("dependency changed events = %+v, want feature/base present reloaded", changes)
	}
}

// TestRequiredDependencyCycleRejectedBeforeSetup 覆盖 #401：必选依赖环必须在
// 任何 Setup 之前被拒绝并回滚 Host 状态。
func TestRequiredDependencyCycleRejectedBeforeSetup(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var setups atomic.Int32
	for _, spec := range []struct {
		name string
		dep  string
	}{{"a", "b"}, {"b", "a"}} {
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest(spec.name, ScopeAccount, spec.dep),
				Setup: func(*Context) (any, error) {
					setups.Add(1)
					return spec.name, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register %s: %v", spec.name, err)
		}
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err == nil || !strings.Contains(err.Error(), "dependency cycle") {
		t.Fatalf("Start err = %v, want dependency cycle", err)
	}
	if setups.Load() != 0 {
		t.Fatalf("Setups ran before cycle rejection: %d", setups.Load())
	}
	if h.Generation() != 0 {
		t.Fatalf("generation after cycle failure = %d, want 0", h.Generation())
	}
}

// TestDependencyStatusAfterStopReportsStaleAndRestartClears 覆盖 #401：
// Stop 后最近一次依赖注入必须报告 present=false/stale=true；新一次 Prepare
// 会重置依赖记录，不把上个 incarnation 的记录带入新代次。
func TestDependencyStatusAfterStopReportsStaleAndRestartClears(t *testing.T) {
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
		m := testManifest("feature", ScopeAccount, "base")
		return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "feature", nil }}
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
	statuses := h.DependencyStatus()
	if len(statuses) != 1 || !statuses[0].Present || statuses[0].Stale {
		t.Fatalf("status after Start = %+v, want one present/fresh", statuses)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	statuses = h.DependencyStatus()
	if len(statuses) != 1 {
		t.Fatalf("status after Stop = %+v, want retained record", statuses)
	}
	st := statuses[0]
	if st.Present || !st.Stale || st.Known {
		t.Fatalf("status after Stop = %+v, want absent+stale+unknown", st)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("restart: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	statuses = h.DependencyStatus()
	if len(statuses) != 1 || !statuses[0].Present || statuses[0].Stale {
		t.Fatalf("status after restart = %+v, want fresh single record", statuses)
	}
}

// TestInvalidCrossScopeResolverGenerationIsUnknown 覆盖 #401：Resolver 返回
// 无效（0）generation 时不得被误报为已知且未过期。
func TestInvalidCrossScopeResolverGenerationIsUnknown(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		m := testManifest("nodebase", ScopeNode)
		return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "node", nil }}
	}); err != nil {
		t.Fatalf("Register nodebase: %v", err)
	}
	var captured *Context
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.Deps = []string{"nodebase"}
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
	resolver := GenerationResolverFunc(func(scope Scope, name string) (ServiceInstance, bool) {
		if scope != ScopeNode || name != "nodebase" {
			return ServiceInstance{}, false
		}
		return ServiceInstance{Value: "node", Scope: scope, Name: name, Generation: 0}, true
	})
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg, Resolver: resolver,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if captured == nil {
		t.Fatal("feature Setup did not capture context")
	}
	if got := captured.Generations["nodebase"]; got != 0 {
		t.Fatalf("injected generation = %d, want 0", got)
	}
	if stale, known := captured.DepStale("nodebase"); stale || known {
		t.Fatalf("DepStale invalid generation = stale=%v known=%v, want false/false", stale, known)
	}
	inst, ok := captured.ResolveDep("nodebase")
	if !ok || inst.Value != "node" || inst.Generation != 0 {
		t.Fatalf("ResolveDep = %+v/%v, want node with zero generation", inst, ok)
	}
	statuses := h.DependencyStatus()
	if len(statuses) != 1 {
		t.Fatalf("DependencyStatus = %+v, want one entry", statuses)
	}
	st := statuses[0]
	if st.Known || st.Stale || !st.Present {
		t.Fatalf("DependencyStatus invalid generation = %+v, want present+unknown+not stale", st)
	}
}

func TestConcurrentHostLifecycleNoOrphanMatchers(t *testing.T) {
	ctx := context.Background()
	eng := engine.New()
	bus := NewBus()
	reg := NewRegistry()
	var hitsA, hitsB, busA, busB atomic.Int32
	var setupSeq atomic.Int32
	for _, name := range []string{"a", "b"} {
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest(name, ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					seq := setupSeq.Add(1)
					pctx.Engine.OnCommand(event.KindGroupMessage, name+"-hit").ID(fmt.Sprintf("%s/cmd/%d", name, seq)).Handle(func(*engine.Context) error {
						if name == "a" {
							hitsA.Add(1)
						} else {
							hitsB.Add(1)
						}
						return nil
					})
					pctx.Bus.Subscribe(name+".event", func(context.Context, any) error {
						if name == "a" {
							busA.Add(1)
						} else {
							busB.Add(1)
						}
						return nil
					})
					return name, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register %s: %v", name, err)
		}
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	const workers = 8
	const iterations = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iterations)
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := range iterations {
				var err error
				switch (w + i) % 7 {
				case 0:
					err = h.ReloadPlugin(ctx, "a")
				case 1:
					err = h.DisablePlugin(ctx, "a")
				case 2:
					err = h.EnablePlugin(ctx, "a")
				case 3:
					err = h.ReloadPlugin(ctx, "b")
				case 4:
					err = h.DisablePlugin(ctx, "b")
				case 5:
					err = h.EnablePlugin(ctx, "b")
				default:
					err = h.Stop(ctx)
				}
				if err != nil {
					errCh <- err
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		msg := err.Error()
		if !strings.Contains(msg, "disabled") &&
			!strings.Contains(msg, "not loaded") &&
			!strings.Contains(msg, "not prepared") &&
			!strings.Contains(msg, "already prepared") &&
			!strings.Contains(msg, "required by") &&
			!strings.Contains(msg, "timed-out setup") {
			t.Fatalf("unexpected concurrent lifecycle error: %v", err)
		}
	}

	if err := h.Stop(ctx); err != nil {
		t.Fatalf("final Stop: %v", err)
	}
	for _, text := range []string{"/a-hit", "/b-hit"} {
		if err := eng.Process(ctx, lifecycleEvent(text)); err != nil {
			t.Fatalf("process %s after concurrent ops: %v", text, err)
		}
	}
	if err := bus.Publish(ctx, "a.event", nil); err != nil {
		t.Fatalf("publish a.event: %v", err)
	}
	if err := bus.Publish(ctx, "b.event", nil); err != nil {
		t.Fatalf("publish b.event: %v", err)
	}
	if hitsA.Load() != 0 || hitsB.Load() != 0 || busA.Load() != 0 || busB.Load() != 0 {
		t.Fatalf("orphan handlers after Stop: hits=%d/%d bus=%d/%d", hitsA.Load(), hitsB.Load(), busA.Load(), busB.Load())
	}

	if err := h.Start(ctx); err != nil {
		t.Fatalf("clean restart: %v", err)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("stop clean restart: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start for single-handler check: %v", err)
	}
	// 并发生命周期里可能留下显式禁用状态；启用后验证 restart 恰好安装一份 handler。
	if err := h.EnablePlugin(ctx, "a"); err != nil {
		t.Fatalf("EnablePlugin a before handler check: %v", err)
	}
	if err := h.EnablePlugin(ctx, "b"); err != nil {
		t.Fatalf("EnablePlugin b before handler check: %v", err)
	}
	if err := eng.Process(ctx, lifecycleEvent("/a-hit")); err != nil {
		t.Fatalf("process a-hit: %v", err)
	}
	if err := eng.Process(ctx, lifecycleEvent("/b-hit")); err != nil {
		t.Fatalf("process b-hit: %v", err)
	}
	if err := bus.Publish(ctx, "a.event", nil); err != nil {
		t.Fatalf("publish a.event: %v", err)
	}
	if err := bus.Publish(ctx, "b.event", nil); err != nil {
		t.Fatalf("publish b.event: %v", err)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 || busA.Load() != 1 || busB.Load() != 1 {
		t.Fatalf("duplicate/missing handlers after restart: hits=%d/%d bus=%d/%d", hitsA.Load(), hitsB.Load(), busA.Load(), busB.Load())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("final Stop: %v", err)
	}
}

func TestTwoHostsSharingEngineIsolateGroupsAndLifecycle(t *testing.T) {
	ctx := context.Background()
	eng := engine.New()
	bus := NewBus()
	regA := NewRegistry()
	regB := NewRegistry()
	var hitsA, hitsB, busA, busB atomic.Int32
	register := func(reg *Registry) {
		t.Helper()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("shared", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctx.Engine.OnCommand(event.KindGroupMessage, "shared-hit").ID("shared/hit-" + pctx.Account.Account).Handle(func(*engine.Context) error {
						if pctx.Account.Account == "a" {
							hitsA.Add(1)
						} else {
							hitsB.Add(1)
						}
						return nil
					})
					pctx.Bus.Subscribe("shared.event", func(context.Context, any) error {
						if pctx.Account.Account == "a" {
							busA.Add(1)
						} else {
							busB.Add(1)
						}
						return nil
					})
					return "shared-" + pctx.Account.Account, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register shared: %v", err)
		}
	}
	register(regA)
	register(regB)
	accA := identityForTest()
	accA.Account = "a"
	accB := identityForTest()
	accB.Account = "b"
	hA, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &accA, Registry: regA, Engine: eng, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost A: %v", err)
	}
	hB, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &accB, Registry: regB, Engine: eng, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost B: %v", err)
	}
	startA := make(chan error, 1)
	startB := make(chan error, 1)
	go func() { startA <- hA.Start(ctx) }()
	go func() { startB <- hB.Start(ctx) }()
	if err := <-startA; err != nil {
		t.Fatalf("Start A: %v", err)
	}
	if err := <-startB; err != nil {
		t.Fatalf("Start B: %v", err)
	}
	defer func() {
		_ = hA.Stop(ctx)
		_ = hB.Stop(ctx)
	}()

	process := func() {
		t.Helper()
		if err := eng.Process(ctx, lifecycleEvent("/shared-hit")); err != nil {
			t.Fatalf("process shared-hit: %v", err)
		}
		if err := bus.Publish(ctx, "shared.event", nil); err != nil {
			t.Fatalf("publish shared.event: %v", err)
		}
	}
	process()
	if hitsA.Load() != 1 || hitsB.Load() != 1 || busA.Load() != 1 || busB.Load() != 1 {
		t.Fatalf("initial shared handlers = hits %d/%d bus %d/%d, want 1 each",
			hitsA.Load(), hitsB.Load(), busA.Load(), busB.Load())
	}
	if err := hA.DisablePlugin(ctx, "shared"); err != nil {
		t.Fatalf("DisablePlugin A: %v", err)
	}
	process()
	if hitsA.Load() != 1 || hitsB.Load() != 2 || busA.Load() != 1 || busB.Load() != 2 {
		t.Fatalf("disable A affected B: hits %d/%d bus %d/%d",
			hitsA.Load(), hitsB.Load(), busA.Load(), busB.Load())
	}
	if err := hA.EnablePlugin(ctx, "shared"); err != nil {
		t.Fatalf("EnablePlugin A: %v", err)
	}
	process()
	if hitsA.Load() != 2 || hitsB.Load() != 3 || busA.Load() != 2 || busB.Load() != 3 {
		t.Fatalf("enable A handlers = hits %d/%d bus %d/%d",
			hitsA.Load(), hitsB.Load(), busA.Load(), busB.Load())
	}
	if err := hA.Stop(ctx); err != nil {
		t.Fatalf("Stop A: %v", err)
	}
	process()
	if hitsA.Load() != 2 || hitsB.Load() != 4 || busA.Load() != 2 || busB.Load() != 4 {
		t.Fatalf("stop A affected B: hits %d/%d bus %d/%d",
			hitsA.Load(), hitsB.Load(), busA.Load(), busB.Load())
	}

	// 并发生命周期操作不得互相污染分组。
	if err := hA.Start(ctx); err != nil {
		t.Fatalf("restart A: %v", err)
	}
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	for _, host := range []*Host{hA, hB} {
		for range 4 {
			wg.Add(1)
			go func(host *Host) {
				defer wg.Done()
				<-barrier
				_ = host.ReloadPlugin(ctx, "shared")
				_ = host.DisablePlugin(ctx, "shared")
				_ = host.EnablePlugin(ctx, "shared")
			}(host)
		}
	}
	close(barrier)
	wg.Wait()
	if err := hA.Stop(ctx); err != nil {
		t.Fatalf("Stop A final: %v", err)
	}
	if err := hB.Stop(ctx); err != nil {
		t.Fatalf("Stop B final: %v", err)
	}
	hitsA.Store(0)
	hitsB.Store(0)
	busA.Store(0)
	busB.Store(0)
	process()
	if hitsA.Load() != 0 || hitsB.Load() != 0 || busA.Load() != 0 || busB.Load() != 0 {
		t.Fatalf("handlers survived final stops: hits %d/%d bus %d/%d",
			hitsA.Load(), hitsB.Load(), busA.Load(), busB.Load())
	}
}

// TestTwoHostsExplicitGroupCleanupIsolation531 覆盖 #531：共享 Engine 上两个
// Host 注册同名插件并显式 .Group(公共标签) 时，公开标签不能成为注册键；
// Disable/Reload/Stop 只能清理自己的命名空间，不能影响另一个 Host。
func TestTwoHostsExplicitGroupCleanupIsolation531(t *testing.T) {
	ctx := context.Background()
	eng := engine.New()
	var hitsA, hitsB atomic.Int32
	register := func(reg *Registry) {
		t.Helper()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("explicit", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					account := pctx.Account.Account
					id := "explicit/hit-" + account
					pctx.Engine.OnCommand(event.KindGroupMessage, "hit").
						ID(id).
						Group("explicit").
						Handle(func(c *engine.Context) error {
							if c.MatcherGroup() != "explicit" {
								t.Errorf("MatcherGroup = %q, want explicit", c.MatcherGroup())
							}
							if account == "a" {
								hitsA.Add(1)
							} else {
								hitsB.Add(1)
							}
							return nil
						})
					return "explicit-" + account, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register explicit: %v", err)
		}
	}
	regA := NewRegistry()
	regB := NewRegistry()
	register(regA)
	register(regB)
	accA := identityForTest()
	accA.Account = "a"
	accB := identityForTest()
	accB.Account = "b"
	hA, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &accA, Registry: regA, Engine: eng})
	if err != nil {
		t.Fatalf("NewHost A: %v", err)
	}
	hB, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &accB, Registry: regB, Engine: eng})
	if err != nil {
		t.Fatalf("NewHost B: %v", err)
	}
	if err := hA.Start(ctx); err != nil {
		t.Fatalf("Start A: %v", err)
	}
	if err := hB.Start(ctx); err != nil {
		t.Fatalf("Start B: %v", err)
	}
	t.Cleanup(func() {
		_ = hA.Stop(context.Background())
		_ = hB.Stop(context.Background())
	})

	process := func() {
		t.Helper()
		if err := eng.Process(ctx, lifecycleEvent("/hit")); err != nil {
			t.Fatalf("process /hit: %v", err)
		}
	}
	process()
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("initial hits = %d/%d, want 1/1", hitsA.Load(), hitsB.Load())
	}
	// 公开标签不是注册键：按公开组名清理不得影响任一 Host 的 matcher。
	if removed := eng.RemoveGroup("explicit"); removed != 0 {
		t.Fatalf("RemoveGroup(public label) = %d, want 0", removed)
	}
	process()
	if hitsA.Load() != 2 || hitsB.Load() != 2 {
		t.Fatalf("hits after public cleanup = %d/%d, want 2/2", hitsA.Load(), hitsB.Load())
	}
	if err := hA.DisablePlugin(ctx, "explicit"); err != nil {
		t.Fatalf("DisablePlugin A: %v", err)
	}
	// 重复停用必须幂等，且不得触碰 B。
	if err := hA.DisablePlugin(ctx, "explicit"); err != nil {
		t.Fatalf("DisablePlugin A second: %v", err)
	}
	process()
	if hitsA.Load() != 2 || hitsB.Load() != 3 {
		t.Fatalf("after disable A = %d/%d, want 2/3", hitsA.Load(), hitsB.Load())
	}
	if err := hA.EnablePlugin(ctx, "explicit"); err != nil {
		t.Fatalf("EnablePlugin A: %v", err)
	}
	process()
	if hitsA.Load() != 3 || hitsB.Load() != 4 {
		t.Fatalf("after enable A = %d/%d, want 3/4", hitsA.Load(), hitsB.Load())
	}
	if err := hA.ReloadPlugin(ctx, "explicit"); err != nil {
		t.Fatalf("ReloadPlugin A: %v", err)
	}
	process()
	if hitsA.Load() != 4 || hitsB.Load() != 5 {
		t.Fatalf("after reload A = %d/%d, want 4/5", hitsA.Load(), hitsB.Load())
	}
	if err := hA.Stop(ctx); err != nil {
		t.Fatalf("Stop A: %v", err)
	}
	process()
	if hitsA.Load() != 4 || hitsB.Load() != 6 {
		t.Fatalf("after stop A = %d/%d, want 4/6", hitsA.Load(), hitsB.Load())
	}
	if err := hB.Stop(ctx); err != nil {
		t.Fatalf("Stop B: %v", err)
	}
	process()
	if hitsA.Load() != 4 || hitsB.Load() != 6 {
		t.Fatalf("after stop B = %d/%d, want 4/6", hitsA.Load(), hitsB.Load())
	}
}

func TestSharedEngineTimeoutFenceDoesNotBlockOtherHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng := engine.New()
		regSlow := NewRegistry()
		regFast := NewRegistry()
		var slowHits, fastHits atomic.Int32
		var slowAttempts atomic.Int32
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		started := make(chan struct{})
		lateDone := make(chan struct{})
		cleared := make(chan string, 1)

		if err := regSlow.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("slow", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if slowAttempts.Add(1) > 1 {
						pctx.Engine.OnCommand(event.KindGroupMessage, "slow-ok").ID("slow/ok").Handle(func(*engine.Context) error {
							slowHits.Add(1)
							return nil
						})
						return "slow-ok", nil
					}
					close(started)
					<-release
					pctx.Engine.OnCommand(event.KindGroupMessage, "slow-late").ID("slow/late").Handle(func(*engine.Context) error {
						slowHits.Add(1)
						return nil
					})
					close(lateDone)
					return "slow-late", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register slow: %v", err)
		}
		if err := regFast.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("fast", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					pctx.Engine.OnCommand(event.KindGroupMessage, "fast-cmd").ID("fast/cmd").Handle(func(*engine.Context) error {
						fastHits.Add(1)
						return nil
					})
					return "fast", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register fast: %v", err)
		}
		accSlow := identityForTest()
		accSlow.Account = "slow"
		hSlow, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &accSlow, Registry: regSlow, Engine: eng,
			SetupTimeout: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewHost slow: %v", err)
		}
		hSlow.onLateSetupClear = func(name string) { cleared <- name }
		accFast := identityForTest()
		accFast.Account = "fast"
		hFast, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &accFast, Registry: regFast, Engine: eng,
		})
		if err != nil {
			t.Fatalf("NewHost fast: %v", err)
		}
		t.Cleanup(func() {
			releaseNow()
			_ = hFast.Stop(context.Background())
			_ = hSlow.Stop(context.Background())
		})

		slowErr := make(chan error, 1)
		go func() { slowErr <- hSlow.Start(ctx) }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("slow Setup did not start")
		}
		if err := <-slowErr; err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("slow Start err = %v, want timeout", err)
		}

		// slow 的 setup goroutine 仍阻塞并持有超时清理标记；另一个 Host 必须可正常启动/处理事件。
		if err := hFast.Start(ctx); err != nil {
			t.Fatalf("fast Start while slow late setup running: %v", err)
		}
		if err := eng.Process(ctx, lifecycleEvent("/fast-cmd")); err != nil {
			t.Fatalf("process fast-cmd: %v", err)
		}
		if fastHits.Load() != 1 {
			t.Fatalf("fast hits = %d, want 1", fastHits.Load())
		}

		releaseNow()
		select {
		case <-lateDone:
		case <-time.After(2 * time.Second):
			t.Fatal("slow late Setup did not finish")
		}
		waitLateSetupCleared(t, hSlow, "slow", cleared)
		if err := eng.Process(ctx, lifecycleEvent("/slow-late")); err != nil {
			t.Fatalf("process slow-late: %v", err)
		}
		if slowHits.Load() != 0 {
			t.Fatalf("slow late matcher survived: hits=%d", slowHits.Load())
		}
		if err := eng.Process(ctx, lifecycleEvent("/fast-cmd")); err != nil {
			t.Fatalf("process fast-cmd after slow cleanup: %v", err)
		}
		if fastHits.Load() != 2 {
			t.Fatalf("fast hits after slow timeout = %d, want 2", fastHits.Load())
		}
		if err := hSlow.Start(ctx); err != nil {
			t.Fatalf("slow restart: %v", err)
		}
		if err := eng.Process(ctx, lifecycleEvent("/slow-ok")); err != nil {
			t.Fatalf("process slow-ok: %v", err)
		}
		if slowHits.Load() != 1 {
			t.Fatalf("slow ok hits = %d, want 1", slowHits.Load())
		}
	})
}
