package plugin

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// #532 回归：Host 生命周期（disable/enable、ReloadPlugin、Stop/重启）通过
// RemoveByPrefix 清理插件定时任务；使用 durable scheduler 时，重新 Setup 的
// 同名任务必须重新激活而不是停留在 removed/canceled。
func TestHostDurableSchedulerJobsSurviveDisableReloadAndRestart(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	virtual := clock.NewVirtual(start)
	store := state.NewMemory()
	account := identityForTest()

	var runs atomic.Int32
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("timerplug", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				if pctx.Scheduler == nil {
					return nil, context.Canceled
				}
				if err := pctx.Scheduler.Every("timerplug/tick", time.Minute, func(context.Context) error {
					runs.Add(1)
					return nil
				}); err != nil {
					return nil, err
				}
				return struct{}{}, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register timerplug: %v", err)
	}

	newDurableScheduler := func() *scheduler.Scheduler {
		return scheduler.New(
			scheduler.WithPrimitives(clock.Source{Clock: virtual}),
			scheduler.WithState(store),
		)
	}
	assertActive := func(t *testing.T, s *scheduler.Scheduler, label string) {
		t.Helper()
		st, ok := s.Status("timerplug/tick")
		if !ok || st.Canceled || st.Removed {
			t.Fatalf("%s: timer status = %+v, ok=%v", label, st, ok)
		}
		found := false
		for _, name := range s.Jobs() {
			if name == "timerplug/tick" {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: Jobs = %v, want timerplug/tick", label, s.Jobs())
		}
	}
	advanceAndRun := func(t *testing.T, s *scheduler.Scheduler) {
		t.Helper()
		if err := virtual.Advance(time.Minute); err != nil {
			t.Fatalf("advance: %v", err)
		}
		if err := s.RunDue(ctx); err != nil {
			t.Fatalf("RunDue: %v", err)
		}
	}

	sched1 := newDurableScheduler()
	h1, err := NewHost(HostConfig{
		Scope:      ScopeAccount,
		Account:    &account,
		Registry:   reg,
		State:      store,
		Scheduler:  sched1,
		Primitives: clock.Source{Clock: virtual},
	})
	if err != nil {
		t.Fatalf("NewHost h1: %v", err)
	}
	t.Cleanup(func() { _ = h1.Stop(context.Background()) })
	if err := h1.Start(ctx); err != nil {
		t.Fatalf("h1.Start: %v", err)
	}
	assertActive(t, sched1, "initial")
	advanceAndRun(t, sched1)
	if runs.Load() != 1 {
		t.Fatalf("initial runs = %d, want 1", runs.Load())
	}

	if err := h1.DisablePlugin(ctx, "timerplug"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if len(sched1.Jobs()) != 0 {
		t.Fatalf("Jobs after disable = %v", sched1.Jobs())
	}
	if st, ok := sched1.Status("timerplug/tick"); !ok || !st.Canceled || !st.Removed {
		t.Fatalf("disabled timer status = %+v ok=%v", st, ok)
	}
	advanceAndRun(t, sched1)
	if runs.Load() != 1 {
		t.Fatalf("disabled plugin timer fired: %d", runs.Load())
	}
	if err := h1.EnablePlugin(ctx, "timerplug"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	assertActive(t, sched1, "after enable")
	advanceAndRun(t, sched1)
	if runs.Load() != 2 {
		t.Fatalf("runs after enable = %d, want 2", runs.Load())
	}

	if err := h1.ReloadPlugin(ctx, "timerplug"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	assertActive(t, sched1, "after reload")
	advanceAndRun(t, sched1)
	if runs.Load() != 3 {
		t.Fatalf("runs after reload = %d, want 3", runs.Load())
	}

	if err := h1.Stop(ctx); err != nil {
		t.Fatalf("h1.Stop: %v", err)
	}
	if len(sched1.Jobs()) != 0 {
		t.Fatalf("Jobs after stop = %v", sched1.Jobs())
	}

	sched2 := newDurableScheduler()
	h2, err := NewHost(HostConfig{
		Scope:      ScopeAccount,
		Account:    &account,
		Registry:   reg,
		State:      store,
		Scheduler:  sched2,
		Primitives: clock.Source{Clock: virtual},
	})
	if err != nil {
		t.Fatalf("NewHost h2: %v", err)
	}
	t.Cleanup(func() { _ = h2.Stop(context.Background()) })
	if err := h2.Start(ctx); err != nil {
		t.Fatalf("h2.Start: %v", err)
	}
	assertActive(t, sched2, "after restart")
	advanceAndRun(t, sched2)
	if runs.Load() != 4 {
		t.Fatalf("runs after restart = %d, want 4", runs.Load())
	}
}
