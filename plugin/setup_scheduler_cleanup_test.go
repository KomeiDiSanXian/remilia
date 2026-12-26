package plugin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func schedulerHasJob(sched *scheduler.Scheduler, name string) bool {
	return slices.Contains(sched.Jobs(), name)
}

func assertSchedulerJobAbsent546(t *testing.T, sched *scheduler.Scheduler, name string) {
	t.Helper()
	if schedulerHasJob(sched, name) {
		t.Fatalf("scheduler job %q still active; Jobs = %v", name, sched.Jobs())
	}
	if st, ok := sched.Status(name); ok && !st.Removed && !st.Canceled {
		t.Fatalf("scheduler job %q still active in Status: %+v", name, st)
	}
}

func assertSchedulerJobActive546(t *testing.T, sched *scheduler.Scheduler, name string) {
	t.Helper()
	if !schedulerHasJob(sched, name) {
		t.Fatalf("scheduler job %q not active; Jobs = %v", name, sched.Jobs())
	}
	st, ok := sched.Status(name)
	if !ok || st.Removed || st.Canceled {
		t.Fatalf("scheduler job %q status = %+v ok=%v, want active", name, st, ok)
	}
}

func advanceAndRunDue546(t *testing.T, virtual *clock.Virtual, sched *scheduler.Scheduler, d time.Duration) {
	t.Helper()
	if err := virtual.Advance(d); err != nil {
		t.Fatalf("advance virtual clock: %v", err)
	}
	if err := sched.RunDue(context.Background()); err != nil {
		t.Fatalf("RunDue: %v", err)
	}
}

// #546 回归：失败 Setup 在返回错误前必须移除本次尝试注册的全部调度任务，
// 任务不得触发、Jobs/Status 不得残留活动任务；修复后重试必须成功且无冲突。
func TestFailedSetupRemovesSchedulerJobsAndRetrySucceeds546(t *testing.T) {
	for _, tc := range []struct {
		name         string
		setupTimeout time.Duration
	}{
		{name: "timeout wrapper", setupTimeout: 0},
		{name: "no timeout wrapper", setupTimeout: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			start := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
			virtual := clock.NewVirtual(start)
			sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
			var fail atomic.Bool
			fail.Store(true)
			var runs atomic.Int32
			run := func(context.Context) error {
				runs.Add(1)
				return nil
			}

			reg := NewRegistry()
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("leaker", ScopeAccount),
					Setup: func(pctx *Context) (any, error) {
						if fail.Load() {
							if err := pctx.Scheduler.Every("leaker/job", time.Minute, run); err != nil {
								return nil, err
							}
							if err := pctx.Scheduler.After("leaker/once", time.Minute, run); err != nil {
								return nil, err
							}
							return nil, errors.New("setup boom")
						}
						if err := pctx.Scheduler.Every("leaker/job", time.Minute, run); err != nil {
							return nil, err
						}
						return "leaker-ok", nil
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}

			account := identityForTest()
			h, err := NewHost(HostConfig{
				Scope:        ScopeAccount,
				Account:      &account,
				Registry:     reg,
				Scheduler:    sched,
				SetupTimeout: tc.setupTimeout,
				Primitives:   clock.Source{Clock: virtual},
			})
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			t.Cleanup(func() { _ = h.Stop(context.Background()) })

			if err := h.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "setup boom") {
				t.Fatalf("Prepare err = %v, want setup boom", err)
			}
			assertSchedulerJobAbsent546(t, sched, "leaker/job")
			assertSchedulerJobAbsent546(t, sched, "leaker/once")
			if len(sched.Jobs()) != 0 {
				t.Fatalf("Jobs after failed Setup = %v, want none", sched.Jobs())
			}
			advanceAndRunDue546(t, virtual, sched, time.Minute)
			if runs.Load() != 0 {
				t.Fatalf("failed Setup job fired %d times", runs.Load())
			}

			fail.Store(false)
			if err := h.Prepare(ctx); err != nil {
				t.Fatalf("retry Prepare after Setup fix: %v", err)
			}
			assertSchedulerJobActive546(t, sched, "leaker/job")
			assertSchedulerJobAbsent546(t, sched, "leaker/once")
			advanceAndRunDue546(t, virtual, sched, time.Minute)
			if runs.Load() != 1 {
				t.Fatalf("retry job runs = %d, want 1", runs.Load())
			}
			if err := h.Stop(ctx); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if len(sched.Jobs()) != 0 {
				t.Fatalf("Jobs after Stop = %v, want none", sched.Jobs())
			}
		})
	}
}

// #546 回归：durable scheduler 上失败 Setup 的移除终态必须落盘，重启后不会
// 复活为活动任务；修复后同名重注册与重启恢复仍能正常激活并只触发一次。
func TestFailedSetupDurableSchedulerCleanupAndRetry546(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	virtual := clock.NewVirtual(start)
	store := state.NewMemory()
	var fail atomic.Bool
	fail.Store(true)
	var runs atomic.Int32
	run := func(context.Context) error {
		runs.Add(1)
		return nil
	}
	newRegistry := func() *Registry {
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("leaker", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if err := pctx.Scheduler.Every("leaker/job", time.Minute, run); err != nil {
						return nil, err
					}
					if fail.Load() {
						return nil, errors.New("durable setup boom")
					}
					return "leaker-ok", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		return reg
	}
	newScheduler := func() *scheduler.Scheduler {
		return scheduler.New(
			scheduler.WithPrimitives(clock.Source{Clock: virtual}),
			scheduler.WithState(store),
		)
	}

	sched := newScheduler()
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope:      ScopeAccount,
		Account:    &account,
		Registry:   newRegistry(),
		State:      store,
		Scheduler:  sched,
		Primitives: clock.Source{Clock: virtual},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	if err := h.Start(ctx); err == nil || !strings.Contains(err.Error(), "durable setup boom") {
		t.Fatalf("Start err = %v, want durable setup boom", err)
	}
	assertSchedulerJobAbsent546(t, sched, "leaker/job")
	if len(sched.Jobs()) != 0 {
		t.Fatalf("Jobs after failed durable Setup = %v, want none", sched.Jobs())
	}
	advanceAndRunDue546(t, virtual, sched, time.Minute)
	if runs.Load() != 0 {
		t.Fatalf("failed durable Setup job fired %d times", runs.Load())
	}

	// 新调度器从共享持久状态加载：失败任务的记录只能是 canceled/removed 终态，
	// 不能以活动记录复活并重新挂调度。
	reloaded := newScheduler()
	if st, ok := reloaded.Status("leaker/job"); ok {
		if !st.Removed || !st.Canceled {
			t.Fatalf("persisted job after failed Setup = %+v, want canceled+removed terminal", st)
		}
	}
	if schedulerHasJob(reloaded, "leaker/job") {
		t.Fatalf("persisted failed Setup job active after reload: %v", reloaded.Jobs())
	}
	if err := virtual.Advance(time.Minute); err != nil {
		t.Fatalf("advance virtual clock: %v", err)
	}
	if err := reloaded.RunDue(ctx); err != nil {
		t.Fatalf("reloaded RunDue: %v", err)
	}
	if runs.Load() != 0 {
		t.Fatalf("persisted failed Setup job fired: %d", runs.Load())
	}

	fail.Store(false)
	if err := h.Prepare(ctx); err != nil {
		t.Fatalf("retry Prepare after durable Setup fix: %v", err)
	}
	assertSchedulerJobActive546(t, sched, "leaker/job")
	advanceAndRunDue546(t, virtual, sched, time.Minute)
	if runs.Load() != 1 {
		t.Fatalf("durable retry runs = %d, want 1", runs.Load())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// 新 Host/scheduler 共享同一 state 重启：固定后的插件重新注册同名任务并继续触发。
	sched2 := newScheduler()
	h2, err := NewHost(HostConfig{
		Scope:      ScopeAccount,
		Account:    &account,
		Registry:   newRegistry(),
		State:      store,
		Scheduler:  sched2,
		Primitives: clock.Source{Clock: virtual},
	})
	if err != nil {
		t.Fatalf("NewHost restart: %v", err)
	}
	t.Cleanup(func() { _ = h2.Stop(context.Background()) })
	if err := h2.Start(ctx); err != nil {
		t.Fatalf("restart Start: %v", err)
	}
	assertSchedulerJobActive546(t, sched2, "leaker/job")
	advanceAndRunDue546(t, virtual, sched2, time.Minute)
	if runs.Load() != 2 {
		t.Fatalf("durable restart runs = %d, want 2", runs.Load())
	}
}

// #546 回归：超时 Setup 必须立即清理超时前注册的任务，并清理迟到 goroutine
// 在超时后注册的任务；清理完成前阻止重试，清理后重试成功且无孤儿任务/触发。
func TestTimedOutSetupCleansSchedulerJobsIncludingLateRegistrations546(t *testing.T) {
	// #729：超时 Setup 调度任务清理与迟到注册围栏在 synctest 气泡内验证。
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		start := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
		virtual := clock.NewVirtual(start)
		sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
		var attempts atomic.Int32
		var earlyRuns, lateRuns, freshRuns atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		lateDone := make(chan struct{})
		cleared := make(chan string, 1)

		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("slow", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if attempts.Add(1) == 1 {
						if err := pctx.Scheduler.Every("slow/early", time.Minute, func(context.Context) error {
							earlyRuns.Add(1)
							return nil
						}); err != nil {
							return nil, err
						}
						close(started)
						<-release
						if err := pctx.Scheduler.Every("slow/late", time.Minute, func(context.Context) error {
							lateRuns.Add(1)
							return nil
						}); err != nil {
							return nil, err
						}
						close(lateDone)
						return "slow-late", errors.New("late setup boom")
					}
					if err := pctx.Scheduler.Every("slow/fresh", time.Minute, func(context.Context) error {
						freshRuns.Add(1)
						return nil
					}); err != nil {
						return nil, err
					}
					return "slow-ok", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		hooks, cancels := manualTimeoutHook()
		account := identityForTest()
		h, err := newHostWithHooks(HostConfig{
			Scope:        ScopeAccount,
			Account:      &account,
			Registry:     reg,
			Scheduler:    sched,
			SetupTimeout: 20 * time.Millisecond,
			Primitives:   clock.Source{Clock: virtual},
		}, hooks)
		if err != nil {
			t.Fatalf("newHostWithHooks: %v", err)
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
		h.onLateSetupClear = func(name string) { cleared <- name }

		startErr := make(chan error, 1)
		go func() { startErr <- h.Start(ctx) }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("slow Setup did not start (deadlock guard)")
		}
		select {
		case cancel := <-cancels:
			cancel()
		case <-time.After(2 * time.Second):
			t.Fatal("setup timeout context missing")
		}
		select {
		case err := <-startErr:
			if err == nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("Start err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Start did not return after timeout (deadlock guard)")
		}
		if _, ok := h.Get("slow"); ok {
			t.Fatal("timed-out plugin instance still registered")
		}
		assertSchedulerJobAbsent546(t, sched, "slow/early")
		assertSchedulerJobAbsent546(t, sched, "slow/late")
		if len(sched.Jobs()) != 0 {
			t.Fatalf("Jobs after timed-out Setup = %v, want none", sched.Jobs())
		}
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if earlyRuns.Load() != 0 {
			t.Fatalf("early timeout job fired: %d", earlyRuns.Load())
		}

		if err := h.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "timed-out setup still running") {
			t.Fatalf("Prepare while late Setup running = %v, want timed-out setup error", err)
		}

		releaseNow()
		select {
		case <-lateDone:
		case <-time.After(2 * time.Second):
			t.Fatal("late Setup did not finish (deadlock guard)")
		}
		waitLateSetupCleared(t, h, "slow", cleared)
		assertSchedulerJobAbsent546(t, sched, "slow/early")
		assertSchedulerJobAbsent546(t, sched, "slow/late")
		if len(sched.Jobs()) != 0 {
			t.Fatalf("Jobs after late Setup cleanup = %v, want none", sched.Jobs())
		}
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if lateRuns.Load() != 0 {
			t.Fatalf("late Setup job fired: %d", lateRuns.Load())
		}

		if err := h.Start(ctx); err != nil {
			t.Fatalf("retry Start after late cleanup: %v", err)
		}
		assertSchedulerJobActive546(t, sched, "slow/fresh")
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if freshRuns.Load() != 1 {
			t.Fatalf("fresh job runs = %d, want 1", freshRuns.Load())
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if len(sched.Jobs()) != 0 {
			t.Fatalf("Jobs after Stop = %v, want none", sched.Jobs())
		}
	})
}

// #546 回归：Activate 失败/超时同样清理 Setup 与 Activate 期间注册的调度任务，
// 超时迟到注册在退出后清理，重试成功不残留重复任务。
func TestActivateFailureAndTimeoutSchedulerCleanup546(t *testing.T) {
	t.Run("activate error", func(t *testing.T) {
		ctx := context.Background()
		virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
		sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
		var fail atomic.Bool
		fail.Store(true)
		var runs atomic.Int32
		run := func(context.Context) error {
			runs.Add(1)
			return nil
		}
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("act", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if err := pctx.Scheduler.Every("act/setup", time.Minute, run); err != nil {
						return nil, err
					}
					return "act-instance", nil
				},
				Activate: func(pctx *Context) error {
					if err := pctx.Scheduler.Every("act/activate", time.Minute, run); err != nil {
						return err
					}
					if fail.Load() {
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
			Scope:      ScopeAccount,
			Account:    &account,
			Registry:   reg,
			Scheduler:  sched,
			Primitives: clock.Source{Clock: virtual},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		if err := h.Start(ctx); err == nil || !strings.Contains(err.Error(), "activate boom") {
			t.Fatalf("Start err = %v, want activate boom", err)
		}
		assertSchedulerJobAbsent546(t, sched, "act/setup")
		assertSchedulerJobAbsent546(t, sched, "act/activate")
		if len(sched.Jobs()) != 0 {
			t.Fatalf("Jobs after failed Activate = %v, want none", sched.Jobs())
		}
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if runs.Load() != 0 {
			t.Fatalf("failed Activate job fired: %d", runs.Load())
		}
		fail.Store(false)
		if err := h.Start(ctx); err != nil {
			t.Fatalf("retry Start: %v", err)
		}
		assertSchedulerJobActive546(t, sched, "act/setup")
		assertSchedulerJobActive546(t, sched, "act/activate")
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if runs.Load() != 2 {
			t.Fatalf("retry Activate jobs runs = %d, want 2", runs.Load())
		}
	})

	t.Run("activate timeout late registration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
			sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
			var activateAttempts atomic.Int32
			var setupRuns, lateRuns atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
			lateDone := make(chan struct{})
			cleared := make(chan string, 1)
			reg := NewRegistry()
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("actslow", ScopeAccount),
					Setup: func(pctx *Context) (any, error) {
						if err := pctx.Scheduler.Every("actslow/setup", time.Minute, func(context.Context) error {
							setupRuns.Add(1)
							return nil
						}); err != nil {
							return nil, err
						}
						return "actslow-instance", nil
					},
					Activate: func(pctx *Context) error {
						if activateAttempts.Add(1) > 1 {
							return nil
						}
						close(started)
						<-release
						if err := pctx.Scheduler.Every("actslow/late", time.Minute, func(context.Context) error {
							lateRuns.Add(1)
							return nil
						}); err != nil {
							return err
						}
						close(lateDone)
						return nil
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			hooks, cancels := manualTimeoutHook()
			account := identityForTest()
			h, err := newHostWithHooks(HostConfig{
				Scope:        ScopeAccount,
				Account:      &account,
				Registry:     reg,
				Scheduler:    sched,
				SetupTimeout: 20 * time.Millisecond,
				Primitives:   clock.Source{Clock: virtual},
			}, hooks)
			if err != nil {
				t.Fatalf("newHostWithHooks: %v", err)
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
			h.onLateSetupClear = func(name string) { cleared <- name }

			if err := h.Prepare(ctx); err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			select {
			case <-cancels:
			case <-time.After(2 * time.Second):
				t.Fatal("setup timeout cancel missing")
			}
			assertSchedulerJobActive546(t, sched, "actslow/setup")

			activateErr := make(chan error, 1)
			go func() { activateErr <- h.Activate(ctx) }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("slow Activate did not start (deadlock guard)")
			}
			select {
			case cancel := <-cancels:
				cancel()
			case <-time.After(2 * time.Second):
				t.Fatal("activate timeout context missing")
			}
			select {
			case err := <-activateErr:
				if err == nil || !errors.Is(err, context.Canceled) {
					t.Fatalf("Activate err = %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Activate did not return after timeout (deadlock guard)")
			}
			assertSchedulerJobAbsent546(t, sched, "actslow/setup")
			assertSchedulerJobAbsent546(t, sched, "actslow/late")
			if len(sched.Jobs()) != 0 {
				t.Fatalf("Jobs after timed-out Activate = %v, want none", sched.Jobs())
			}
			advanceAndRunDue546(t, virtual, sched, time.Minute)
			if setupRuns.Load() != 0 {
				t.Fatalf("timed-out Activate Setup job fired: %d", setupRuns.Load())
			}
			if err := h.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "timed-out setup still running") {
				t.Fatalf("Prepare while late Activate running = %v, want timed-out setup error", err)
			}

			releaseNow()
			select {
			case <-lateDone:
			case <-time.After(2 * time.Second):
				t.Fatal("late Activate did not finish (deadlock guard)")
			}
			waitLateSetupCleared(t, h, "actslow", cleared)
			assertSchedulerJobAbsent546(t, sched, "actslow/late")
			if len(sched.Jobs()) != 0 {
				t.Fatalf("Jobs after late Activate cleanup = %v, want none", sched.Jobs())
			}
			advanceAndRunDue546(t, virtual, sched, time.Minute)
			if lateRuns.Load() != 0 {
				t.Fatalf("late Activate job fired: %d", lateRuns.Load())
			}
			if err := h.Start(ctx); err != nil {
				t.Fatalf("retry Start after Activate timeout: %v", err)
			}
			assertSchedulerJobActive546(t, sched, "actslow/setup")
			advanceAndRunDue546(t, virtual, sched, time.Minute)
			if setupRuns.Load() != 1 {
				t.Fatalf("retried Setup job runs = %d, want 1", setupRuns.Load())
			}
		})
	})
}

// #546 回归：reload 回滚只移除失败尝试新增的调度任务，必须保留仍然活跃的
// 旧实例任务；同时覆盖非原地 reload 的 restoreAfterFailedReload/cleanupFailedPrepare
// 单次失败恢复与双失败后 Enable 重试路径。
func TestReloadRollbackSchedulerCleanupPreservesOldJobs546(t *testing.T) {
	t.Run("in-place reload error removes only new jobs", func(t *testing.T) {
		ctx := context.Background()
		virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
		sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
		var oldRuns, leakRuns atomic.Int32
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("p", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if err := pctx.Scheduler.Every("p/old", time.Minute, func(context.Context) error {
						oldRuns.Add(1)
						return nil
					}); err != nil {
						return nil, err
					}
					return "p-old", nil
				},
				Reload: func(prev any, pctx *Context) (any, error) {
					if err := pctx.Scheduler.Every("p/leak", time.Minute, func(context.Context) error {
						leakRuns.Add(1)
						return nil
					}); err != nil {
						return prev, err
					}
					if err := pctx.Scheduler.After("p/leak-once", time.Minute, func(context.Context) error {
						leakRuns.Add(1)
						return nil
					}); err != nil {
						return prev, err
					}
					return prev, errors.New("reload boom")
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope:      ScopeAccount,
			Account:    &account,
			Registry:   reg,
			Scheduler:  sched,
			Primitives: clock.Source{Clock: virtual},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		assertSchedulerJobActive546(t, sched, "p/old")

		for range 2 {
			if err := h.ReloadPlugin(ctx, "p"); err == nil || !strings.Contains(err.Error(), "reload boom") {
				t.Fatalf("ReloadPlugin err = %v, want reload boom", err)
			}
			assertSchedulerJobActive546(t, sched, "p/old")
			assertSchedulerJobAbsent546(t, sched, "p/leak")
			assertSchedulerJobAbsent546(t, sched, "p/leak-once")
			if len(sched.Jobs()) != 1 || sched.Jobs()[0] != "p/old" {
				t.Fatalf("Jobs after failed in-place reload = %v, want [p/old]", sched.Jobs())
			}
		}
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if oldRuns.Load() != 1 || leakRuns.Load() != 0 {
			t.Fatalf("runs after failed reload old=%d leak=%d, want 1/0", oldRuns.Load(), leakRuns.Load())
		}
	})

	t.Run("in-place reload timeout removes late jobs and keeps old", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
			sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
			var reloadAttempts atomic.Int32
			var oldRuns, newRuns, lateRuns atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
			lateDone := make(chan struct{})
			cleared := make(chan string, 1)
			reg := NewRegistry()
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("p", ScopeAccount),
					Setup: func(pctx *Context) (any, error) {
						if err := pctx.Scheduler.Every("p/old", time.Minute, func(context.Context) error {
							oldRuns.Add(1)
							return nil
						}); err != nil {
							return nil, err
						}
						return "p-old", nil
					},
					Reload: func(prev any, pctx *Context) (any, error) {
						if reloadAttempts.Add(1) > 1 {
							return prev, nil
						}
						if err := pctx.Scheduler.Every("p/new", time.Minute, func(context.Context) error {
							newRuns.Add(1)
							return nil
						}); err != nil {
							return prev, err
						}
						close(started)
						<-release
						if err := pctx.Scheduler.Every("p/late", time.Minute, func(context.Context) error {
							lateRuns.Add(1)
							return nil
						}); err != nil {
							return prev, err
						}
						close(lateDone)
						return prev, errors.New("late reload boom")
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			hooks, cancels := manualTimeoutHook()
			account := identityForTest()
			h, err := newHostWithHooks(HostConfig{
				Scope:        ScopeAccount,
				Account:      &account,
				Registry:     reg,
				Scheduler:    sched,
				SetupTimeout: 20 * time.Millisecond,
				Primitives:   clock.Source{Clock: virtual},
			}, hooks)
			if err != nil {
				t.Fatalf("newHostWithHooks: %v", err)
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
			h.onLateSetupClear = func(name string) { cleared <- name }
			if err := h.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			select {
			case <-cancels:
			case <-time.After(2 * time.Second):
				t.Fatal("setup timeout cancel missing")
			}
			assertSchedulerJobActive546(t, sched, "p/old")

			reloadErr := make(chan error, 1)
			go func() { reloadErr <- h.ReloadPlugin(ctx, "p") }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("Reload hook did not start (deadlock guard)")
			}
			select {
			case cancel := <-cancels:
				cancel()
			case <-time.After(2 * time.Second):
				t.Fatal("reload timeout context missing")
			}
			select {
			case err := <-reloadErr:
				if err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "reload") {
					t.Fatalf("ReloadPlugin err = %v, want reload context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("ReloadPlugin did not return after timeout (deadlock guard)")
			}
			assertSchedulerJobActive546(t, sched, "p/old")
			assertSchedulerJobAbsent546(t, sched, "p/new")
			if len(sched.Jobs()) != 1 || sched.Jobs()[0] != "p/old" {
				t.Fatalf("Jobs after timed-out reload = %v, want [p/old]", sched.Jobs())
			}
			if err := h.ReloadPlugin(ctx, "p"); err == nil || !strings.Contains(err.Error(), "timed-out setup still running") {
				t.Fatalf("ReloadPlugin while late Reload running = %v, want timed-out setup error", err)
			}

			releaseNow()
			select {
			case <-lateDone:
			case <-time.After(2 * time.Second):
				t.Fatal("late Reload did not finish (deadlock guard)")
			}
			waitLateSetupCleared(t, h, "p", cleared)
			assertSchedulerJobActive546(t, sched, "p/old")
			assertSchedulerJobAbsent546(t, sched, "p/late")
			if len(sched.Jobs()) != 1 || sched.Jobs()[0] != "p/old" {
				t.Fatalf("Jobs after late Reload cleanup = %v, want [p/old]", sched.Jobs())
			}
			advanceAndRunDue546(t, virtual, sched, time.Minute)
			if oldRuns.Load() != 1 || newRuns.Load() != 0 || lateRuns.Load() != 0 {
				t.Fatalf("runs after reload timeout old=%d new=%d late=%d, want 1/0/0",
					oldRuns.Load(), newRuns.Load(), lateRuns.Load())
			}
			if err := h.ReloadPlugin(ctx, "p"); err != nil {
				t.Fatalf("retry ReloadPlugin after late cleanup: %v", err)
			}
			assertSchedulerJobActive546(t, sched, "p/old")
		})
	})

	t.Run("failed non-in-place reload restore removes failed jobs and keeps restored", func(t *testing.T) {
		ctx := context.Background()
		virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
		sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
		var attempts atomic.Int32
		var initialRuns, restoredRuns, failedRuns atomic.Int32
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("r", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					switch attempts.Add(1) {
					case 1:
						if err := pctx.Scheduler.Every("r/old", time.Minute, func(context.Context) error {
							initialRuns.Add(1)
							return nil
						}); err != nil {
							return nil, err
						}
						return "r-old", nil
					case 2:
						if err := pctx.Scheduler.Every("r/fail", time.Minute, func(context.Context) error {
							failedRuns.Add(1)
							return nil
						}); err != nil {
							return nil, err
						}
						if err := pctx.Scheduler.After("r/extra", time.Minute, func(context.Context) error {
							failedRuns.Add(1)
							return nil
						}); err != nil {
							return nil, err
						}
						return nil, errors.New("first reload setup failed")
					default:
						if err := pctx.Scheduler.Every("r/old", time.Minute, func(context.Context) error {
							restoredRuns.Add(1)
							return nil
						}); err != nil {
							return nil, err
						}
						return "r-restored", nil
					}
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope:      ScopeAccount,
			Account:    &account,
			Registry:   reg,
			Scheduler:  sched,
			Primitives: clock.Source{Clock: virtual},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := h.ReloadPlugin(ctx, "r"); err != nil {
			t.Fatalf("ReloadPlugin transient setup failure should restore: %v", err)
		}
		if got, ok := h.Get("r"); !ok || got != "r-restored" {
			t.Fatalf("instance after restore = (%#v,%v), want r-restored", got, ok)
		}
		assertSchedulerJobActive546(t, sched, "r/old")
		assertSchedulerJobAbsent546(t, sched, "r/fail")
		assertSchedulerJobAbsent546(t, sched, "r/extra")
		if len(sched.Jobs()) != 1 || sched.Jobs()[0] != "r/old" {
			t.Fatalf("Jobs after restore = %v, want [r/old]", sched.Jobs())
		}
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if restoredRuns.Load() != 1 || initialRuns.Load() != 0 || failedRuns.Load() != 0 {
			t.Fatalf("runs after restore restored=%d initial=%d failed=%d, want 1/0/0",
				restoredRuns.Load(), initialRuns.Load(), failedRuns.Load())
		}
	})

	t.Run("double reload failure cleans failed jobs and enable retries cleanly", func(t *testing.T) {
		ctx := context.Background()
		virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
		sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
		var attempts atomic.Int32
		var runs atomic.Int32
		run := func(context.Context) error {
			runs.Add(1)
			return nil
		}
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("r2", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					switch attempts.Add(1) {
					case 1:
						if err := pctx.Scheduler.Every("r2/tick", time.Minute, run); err != nil {
							return nil, err
						}
						return "r2-ok", nil
					case 2:
						if err := pctx.Scheduler.Every("r2/leak", time.Minute, run); err != nil {
							return nil, err
						}
						return nil, errors.New("reload setup failed")
					case 3:
						if err := pctx.Scheduler.Every("r2/leak2", time.Minute, run); err != nil {
							return nil, err
						}
						return nil, errors.New("restore failed")
					default:
						if err := pctx.Scheduler.Every("r2/tick", time.Minute, run); err != nil {
							return nil, err
						}
						return "r2-enabled", nil
					}
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope:      ScopeAccount,
			Account:    &account,
			Registry:   reg,
			Scheduler:  sched,
			Primitives: clock.Source{Clock: virtual},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		assertSchedulerJobActive546(t, sched, "r2/tick")
		if err := h.ReloadPlugin(ctx, "r2"); err == nil || !strings.Contains(err.Error(), "marked disabled") {
			t.Fatalf("ReloadPlugin err = %v, want marked disabled", err)
		}
		if !h.Disabled("r2") {
			t.Fatal("plugin should be marked disabled after double reload failure")
		}
		assertSchedulerJobAbsent546(t, sched, "r2/tick")
		assertSchedulerJobAbsent546(t, sched, "r2/leak")
		assertSchedulerJobAbsent546(t, sched, "r2/leak2")
		if len(sched.Jobs()) != 0 {
			t.Fatalf("Jobs after double reload failure = %v, want none", sched.Jobs())
		}
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if runs.Load() != 0 {
			t.Fatalf("failed reload jobs fired: %d", runs.Load())
		}
		if err := h.EnablePlugin(ctx, "r2"); err != nil {
			t.Fatalf("EnablePlugin after fix: %v", err)
		}
		assertSchedulerJobActive546(t, sched, "r2/tick")
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if runs.Load() != 1 {
			t.Fatalf("enabled job runs = %d, want 1", runs.Load())
		}
	})
}

// #546 回归：失败清理必须限定在插件命名空间前缀内，不能误删同调度器上
// 其它插件/Host 的任务；多 Host 并发 Setup 同一插件名（各自账号 scheduler）
// 也必须互不干扰。
func TestSchedulerCleanupIsolationAcrossPluginsAndHosts546(t *testing.T) {
	t.Run("sibling plugin and prefix boundary preserved", func(t *testing.T) {
		ctx := context.Background()
		virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
		sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
		var siblingRuns, boundaryRuns atomic.Int32
		if err := sched.Every("beta/job", time.Minute, func(context.Context) error {
			siblingRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("pre-register beta/job: %v", err)
		}
		if err := sched.Every("alpha-extra/job", time.Minute, func(context.Context) error {
			boundaryRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("pre-register alpha-extra/job: %v", err)
		}
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("alpha", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if err := pctx.Scheduler.Every("alpha/job", time.Minute, func(context.Context) error {
						return errors.New("must not run")
					}); err != nil {
						return nil, err
					}
					return nil, errors.New("alpha setup boom")
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		account := identityForTest()
		h, err := NewHost(HostConfig{
			Scope:      ScopeAccount,
			Account:    &account,
			Registry:   reg,
			Scheduler:  sched,
			Primitives: clock.Source{Clock: virtual},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		if err := h.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "alpha setup boom") {
			t.Fatalf("Prepare err = %v, want alpha setup boom", err)
		}
		assertSchedulerJobAbsent546(t, sched, "alpha/job")
		assertSchedulerJobActive546(t, sched, "beta/job")
		assertSchedulerJobActive546(t, sched, "alpha-extra/job")
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if siblingRuns.Load() != 1 || boundaryRuns.Load() != 1 {
			t.Fatalf("sibling runs = %d/%d, want 1/1", siblingRuns.Load(), boundaryRuns.Load())
		}
	})

	t.Run("shared scheduler hosts isolate distinct plugin prefixes", func(t *testing.T) {
		ctx := context.Background()
		virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
		sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
		var failRuns, okRuns atomic.Int32
		failing := NewRegistry()
		if err := failing.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("hosta", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if err := pctx.Scheduler.Every("hosta/job", time.Minute, func(context.Context) error {
						failRuns.Add(1)
						return nil
					}); err != nil {
						return nil, err
					}
					return nil, errors.New("hosta setup boom")
				},
			}
		}); err != nil {
			t.Fatalf("Register hosta: %v", err)
		}
		healthy := NewRegistry()
		if err := healthy.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("hostb", ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if err := pctx.Scheduler.Every("hostb/job", time.Minute, func(context.Context) error {
						okRuns.Add(1)
						return nil
					}); err != nil {
						return nil, err
					}
					return "hostb-ok", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register hostb: %v", err)
		}
		accA := identityForTest()
		accA.Account = "a"
		accB := identityForTest()
		accB.Account = "b"
		hA, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &accA, Registry: failing, Scheduler: sched,
			Primitives: clock.Source{Clock: virtual},
		})
		if err != nil {
			t.Fatalf("NewHost A: %v", err)
		}
		t.Cleanup(func() { _ = hA.Stop(context.Background()) })
		hB, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &accB, Registry: healthy, Scheduler: sched,
			Primitives: clock.Source{Clock: virtual},
		})
		if err != nil {
			t.Fatalf("NewHost B: %v", err)
		}
		t.Cleanup(func() { _ = hB.Stop(context.Background()) })

		start := make(chan struct{})
		var wg sync.WaitGroup
		errA := make(chan error, 1)
		errB := make(chan error, 1)
		wg.Go(func() {
			<-start
			errA <- hA.Start(ctx)
		})
		wg.Go(func() {
			<-start
			errB <- hB.Start(ctx)
		})
		close(start)
		wg.Wait()
		if err := <-errA; err == nil || !strings.Contains(err.Error(), "hosta setup boom") {
			t.Fatalf("host A Start err = %v, want hosta setup boom", err)
		}
		if err := <-errB; err != nil {
			t.Fatalf("host B Start: %v", err)
		}
		assertSchedulerJobAbsent546(t, sched, "hosta/job")
		assertSchedulerJobActive546(t, sched, "hostb/job")
		advanceAndRunDue546(t, virtual, sched, time.Minute)
		if failRuns.Load() != 0 || okRuns.Load() != 1 {
			t.Fatalf("shared scheduler runs fail=%d ok=%d, want 0/1", failRuns.Load(), okRuns.Load())
		}
	})

	t.Run("concurrent hosts same plugin name on separate schedulers", func(t *testing.T) {
		ctx := context.Background()
		virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
		schedFail := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
		schedOK := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
		var failRuns, okRuns atomic.Int32
		newRegistry := func(shouldFail bool) *Registry {
			reg := NewRegistry()
			if err := reg.Register(func() *Descriptor {
				return &Descriptor{
					Manifest: testManifest("same", ScopeAccount),
					Setup: func(pctx *Context) (any, error) {
						fn := func(context.Context) error {
							okRuns.Add(1)
							return nil
						}
						if shouldFail {
							fn = func(context.Context) error {
								failRuns.Add(1)
								return nil
							}
						}
						if err := pctx.Scheduler.Every("same/job", time.Minute, fn); err != nil {
							return nil, err
						}
						if shouldFail {
							return nil, errors.New("same setup boom")
						}
						return "same-ok", nil
					},
				}
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			return reg
		}
		accA := identityForTest()
		accA.Account = "a"
		accB := identityForTest()
		accB.Account = "b"
		hA, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &accA, Registry: newRegistry(true),
			Scheduler: schedFail, Primitives: clock.Source{Clock: virtual},
		})
		if err != nil {
			t.Fatalf("NewHost A: %v", err)
		}
		t.Cleanup(func() { _ = hA.Stop(context.Background()) })
		hB, err := NewHost(HostConfig{
			Scope: ScopeAccount, Account: &accB, Registry: newRegistry(false),
			Scheduler: schedOK, Primitives: clock.Source{Clock: virtual},
		})
		if err != nil {
			t.Fatalf("NewHost B: %v", err)
		}
		t.Cleanup(func() { _ = hB.Stop(context.Background()) })

		start := make(chan struct{})
		var wg sync.WaitGroup
		errA := make(chan error, 1)
		errB := make(chan error, 1)
		wg.Go(func() {
			<-start
			errA <- hA.Start(ctx)
		})
		wg.Go(func() {
			<-start
			errB <- hB.Start(ctx)
		})
		close(start)
		wg.Wait()
		if err := <-errA; err == nil || !strings.Contains(err.Error(), "same setup boom") {
			t.Fatalf("host A Start err = %v, want same setup boom", err)
		}
		if err := <-errB; err != nil {
			t.Fatalf("host B Start: %v", err)
		}
		assertSchedulerJobAbsent546(t, schedFail, "same/job")
		if len(schedFail.Jobs()) != 0 {
			t.Fatalf("scheduler A Jobs = %v, want none", schedFail.Jobs())
		}
		assertSchedulerJobActive546(t, schedOK, "same/job")
		if err := virtual.Advance(time.Minute); err != nil {
			t.Fatalf("advance virtual clock: %v", err)
		}
		if err := schedFail.RunDue(ctx); err != nil {
			t.Fatalf("scheduler A RunDue: %v", err)
		}
		if err := schedOK.RunDue(ctx); err != nil {
			t.Fatalf("scheduler B RunDue: %v", err)
		}
		if failRuns.Load() != 0 || okRuns.Load() != 1 {
			t.Fatalf("separate scheduler runs fail=%d ok=%d, want 0/1", failRuns.Load(), okRuns.Load())
		}
	})
}
