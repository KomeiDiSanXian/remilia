package integration

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// #546 集成回归：真实 Engine + Scheduler + Host 下，失败 Setup 同时注册的
// matcher 与定时任务必须一起回滚，不得触发或响应事件；修复后重试安装成功，
// 新 matcher 与任务恰好生效一次，Stop 后清除任务。
func TestPluginFailedSetupSchedulerCleanupAndRetryIntegration546(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	virtual := clock.NewVirtual(start)
	sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
	eng := engine.New()
	em := &gateEmitter{}
	var fail atomic.Bool
	fail.Store(true)
	var jobRuns, cmdHits atomic.Int32

	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: manifestFor("leaker", nil, nil),
			Setup: func(pctx *plugin.Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "hit").
					ID("leaker/hit").
					Handle(func(c *engine.Context) error {
						cmdHits.Add(1)
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "hit"})
					})
				if err := pctx.Scheduler.Every("leaker/job", time.Minute, func(context.Context) error {
					jobRuns.Add(1)
					return nil
				}); err != nil {
					return nil, err
				}
				if fail.Load() {
					return nil, errors.New("integration setup boom")
				}
				return "leaker-ok", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:      plugin.ScopeAccount,
		Account:    &account,
		Registry:   reg,
		Engine:     eng,
		State:      state.NewMemory(),
		Emitter:    em,
		Scheduler:  sched,
		Primitives: clock.Source{Clock: virtual},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	ev := event.Event{
		ID: "ev-546", DedupKey: "d-546", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "chat"},
		Sender:   event.User{ID: "u"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/hit"}},
	}
	runDue := func() {
		t.Helper()
		if err := virtual.Advance(time.Minute); err != nil {
			t.Fatalf("advance virtual clock: %v", err)
		}
		if err := sched.RunDue(ctx); err != nil {
			t.Fatalf("RunDue: %v", err)
		}
	}

	if err := h.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "integration setup boom") {
		t.Fatalf("Prepare err = %v, want integration setup boom", err)
	}
	if len(sched.Jobs()) != 0 {
		t.Fatalf("Jobs after failed Setup = %v, want none", sched.Jobs())
	}
	if st, ok := sched.Status("leaker/job"); ok && !st.Removed && !st.Canceled {
		t.Fatalf("leaked job active after failed Setup: %+v", st)
	}
	if _, ok := h.Get("leaker"); ok {
		t.Fatal("failed plugin instance present")
	}
	if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
		t.Fatalf("process after failed Setup: %v", err)
	}
	runDue()
	if cmdHits.Load() != 0 || jobRuns.Load() != 0 || len(em.snapshot()) != 0 {
		t.Fatalf("failed Setup side effects leaked: cmd=%d job=%d effects=%d",
			cmdHits.Load(), jobRuns.Load(), len(em.snapshot()))
	}

	fail.Store(false)
	if err := h.Prepare(ctx); err != nil {
		t.Fatalf("retry Prepare: %v", err)
	}
	if leaker, ok := sched.Status("leaker/job"); !ok || leaker.Removed || leaker.Canceled {
		t.Fatalf("retry job status = %+v ok=%v, want active", leaker, ok)
	}
	if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
		t.Fatalf("process after retry: %v", err)
	}
	runDue()
	if cmdHits.Load() != 1 || jobRuns.Load() != 1 {
		t.Fatalf("retry side effects cmd=%d job=%d, want 1/1", cmdHits.Load(), jobRuns.Load())
	}
	if got := em.texts(); len(got) != 1 || got[0] != "hit" {
		t.Fatalf("retry effects = %v, want [hit]", got)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(sched.Jobs()) != 0 {
		t.Fatalf("Jobs after Stop = %v, want none", sched.Jobs())
	}
}
