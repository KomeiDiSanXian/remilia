package scheduler

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func rawSchedulerJob(t *testing.T, store state.Store, namespace, name string) []byte {
	t.Helper()
	raw, err := store.Get(context.Background(), namespace, schedulerJobKey(name))
	if err != nil {
		t.Fatalf("Get persisted job %s: %v", name, err)
	}
	return raw
}

// #689：计划后、执行前取消不得记录 runs/failures/history，不得推进 next/移除一次性任务；
// 取消解除后任务仍处于 pending 并可正常执行一次。
func TestSchedulerPreRunCancellationPreservesPending689(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(start)
		own := newTestOwnership("node-a", 1, true)
		ns := "precancel689"
		s := New(
			WithClock(clk.Now),
			WithState(env.store),
			WithNamespace(ns),
			WithOwnership(own),
			WithHistoryLimit(5),
		)
		var onceRuns, everyRuns atomic.Int32
		if err := s.After("once", time.Hour, func(context.Context) error {
			onceRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s After: %v", env.name, err)
		}
		if err := s.Every("every", time.Hour, func(context.Context) error {
			everyRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s Every: %v", env.name, err)
		}
		dueAt := start.Add(time.Hour)
		clk.Set(dueAt)
		onceRaw := append([]byte(nil), rawSchedulerJob(t, env.reopen(), ns, "once")...)
		everyRaw := append([]byte(nil), rawSchedulerJob(t, env.reopen(), ns, "every")...)

		s.mu.Lock()
		due := s.planDueLocked(dueAt)
		s.mu.Unlock()
		if len(due) != 2 {
			t.Fatalf("%s planned due tasks = %d, want 2", env.name, len(due))
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		for _, task := range due {
			errs := s.runDueTaskSync(ctx, task, dueAt)
			joined := errors.Join(errs...)
			if !errors.Is(joined, context.Canceled) {
				t.Fatalf("%s runDueTaskSync canceled err = %v, want context.Canceled", env.name, joined)
			}
		}
		if onceRuns.Load() != 0 || everyRuns.Load() != 0 {
			t.Fatalf("%s handler ran under canceled ctx: once=%d every=%d", env.name, onceRuns.Load(), everyRuns.Load())
		}
		for _, name := range []string{"once", "every"} {
			st, ok := s.Status(name)
			if !ok {
				t.Fatalf("%s missing status %s", env.name, name)
			}
			if st.Running || st.Removed || st.Runs != 0 || st.Failures != 0 || st.HasRun || st.Skips != 0 {
				t.Fatalf("%s %s mutated by canceled pre-run: %+v", env.name, name, st)
			}
			if !st.Next.Equal(dueAt) {
				t.Fatalf("%s %s next after canceled pre-run = %s, want %s", env.name, name, st.Next, dueAt)
			}
			if hist, ok := s.History(name, 0); !ok || len(hist) != 0 {
				t.Fatalf("%s %s history after canceled pre-run = %+v ok=%v", env.name, name, hist, ok)
			}
		}
		reopened := env.reopen()
		for _, tc := range []struct {
			name string
			raw  []byte
		}{{"once", onceRaw}, {"every", everyRaw}} {
			if got := rawSchedulerJob(t, reopened, ns, tc.name); !bytes.Equal(got, tc.raw) {
				t.Fatalf("%s %s persisted record changed by canceled pre-run", env.name, tc.name)
			}
		}
		readOnly := New(WithClock(clk.Now), WithState(reopened), WithNamespace(ns), WithOwnership(own))
		for _, name := range []string{"once", "every"} {
			st, ok := readOnly.Status(name)
			if !ok || st.Running || st.Removed || st.Runs != 0 || !st.Next.Equal(dueAt) {
				t.Fatalf("%s reopened %s after canceled pre-run = %+v ok=%v", env.name, name, st, ok)
			}
		}

		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("%s RunDue retry: %v", env.name, err)
		}
		if onceRuns.Load() != 1 || everyRuns.Load() != 1 {
			t.Fatalf("%s retry runs once=%d every=%d, want 1/1", env.name, onceRuns.Load(), everyRuns.Load())
		}
		onceSt, _ := s.Status("once")
		if !onceSt.Removed || onceSt.Runs != 1 || onceSt.Failures != 0 {
			t.Fatalf("%s once after retry = %+v", env.name, onceSt)
		}
		everySt, _ := s.Status("every")
		if everySt.Removed || everySt.Runs != 1 || !everySt.Next.Equal(dueAt.Add(time.Hour)) {
			t.Fatalf("%s every after retry = %+v", env.name, everySt)
		}
		persisted := New(WithClock(clk.Now), WithState(env.reopen()), WithNamespace(ns), WithOwnership(own))
		if st, ok := persisted.Status("once"); !ok || !st.Removed || st.Runs != 1 {
			t.Fatalf("%s persisted once after retry = %+v ok=%v", env.name, st, ok)
		}
		if st, ok := persisted.Status("every"); !ok || st.Removed || st.Runs != 1 || !st.Next.Equal(dueAt.Add(time.Hour)) {
			t.Fatalf("%s persisted every after retry = %+v ok=%v", env.name, st, ok)
		}

		// 异步路径 runDueTask 同样不得把未运行的触发记录为失败或移除一次性任务。
		asyncNS := "precancelAsync689"
		sa := New(WithClock(clk.Now), WithState(env.store), WithNamespace(asyncNS), WithOwnership(own))
		clk.Set(start)
		var asyncRuns atomic.Int32
		if err := sa.After("async-once", time.Hour, func(context.Context) error {
			asyncRuns.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("%s async After: %v", env.name, err)
		}
		clk.Set(dueAt)
		sa.mu.Lock()
		asyncDue := sa.planDueLocked(dueAt)
		sa.mu.Unlock()
		if len(asyncDue) != 1 {
			t.Fatalf("%s async planned due = %d, want 1", env.name, len(asyncDue))
		}
		sa.runDueTask(ctx, asyncDue[0], dueAt)
		if asyncRuns.Load() != 0 {
			t.Fatalf("%s async handler ran under canceled ctx", env.name)
		}
		if st, _ := sa.Status("async-once"); st.Running || st.Removed || st.Runs != 0 || st.Failures != 0 || !st.Next.Equal(dueAt) {
			t.Fatalf("%s async once after canceled runDueTask = %+v", env.name, st)
		}
		if err := sa.RunDue(context.Background()); err != nil {
			t.Fatalf("%s async RunDue retry: %v", env.name, err)
		}
		if asyncRuns.Load() != 1 {
			t.Fatalf("%s async retry runs = %d, want 1", env.name, asyncRuns.Load())
		}
	})
}

// #689：claim CAS 失败必须保留 pending 安排，不执行 handler、不推进/移除/持久化状态。
func TestSchedulerClaimFailurePreservesPending689(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(start)
		own := newTestOwnership("node-a", 1, true)
		fault := &faultSchedulerStore{Store: env.store}
		ns := "claimfail689"
		s := New(
			WithClock(clk.Now),
			WithState(fault),
			WithNamespace(ns),
			WithOwnership(own),
			WithHistoryLimit(5),
		)
		var onceRuns, everyRuns atomic.Int32
		if err := s.After("once", time.Hour, func(context.Context) error { onceRuns.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		if err := s.Every("every", time.Hour, func(context.Context) error { everyRuns.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		dueAt := start.Add(time.Hour)
		clk.Set(dueAt)
		onceRaw := append([]byte(nil), rawSchedulerJob(t, env.reopen(), ns, "once")...)
		everyRaw := append([]byte(nil), rawSchedulerJob(t, env.reopen(), ns, "every")...)

		claimErr := errors.New("injected claim CAS failure")
		fault.setFail(func(namespace, key, op string) error {
			if op == "cas" && namespace == ns && strings.HasPrefix(key, "claim/") {
				return claimErr
			}
			return nil
		})
		err := s.RunDue(context.Background())
		if !errors.Is(err, claimErr) {
			t.Fatalf("%s RunDue claim failure err = %v, want injected claim error", env.name, err)
		}
		if onceRuns.Load() != 0 || everyRuns.Load() != 0 {
			t.Fatalf("%s handler ran after claim failure: once=%d every=%d", env.name, onceRuns.Load(), everyRuns.Load())
		}
		for _, name := range []string{"once", "every"} {
			st, _ := s.Status(name)
			if st.Running || st.Removed || st.Runs != 0 || st.Failures != 0 || st.HasRun || !st.Next.Equal(dueAt) {
				t.Fatalf("%s %s after claim failure = %+v", env.name, name, st)
			}
			if hist, _ := s.History(name, 0); len(hist) != 0 {
				t.Fatalf("%s %s history after claim failure = %+v", env.name, name, hist)
			}
		}
		for _, tc := range []struct {
			name string
			raw  []byte
		}{{"once", onceRaw}, {"every", everyRaw}} {
			if got := rawSchedulerJob(t, env.reopen(), ns, tc.name); !bytes.Equal(got, tc.raw) {
				t.Fatalf("%s %s persisted record changed by claim failure", env.name, tc.name)
			}
		}
		fault.setFail(nil)
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("%s RunDue after claim fault clear: %v", env.name, err)
		}
		if onceRuns.Load() != 1 || everyRuns.Load() != 1 {
			t.Fatalf("%s runs after claim fault clear once=%d every=%d, want 1/1", env.name, onceRuns.Load(), everyRuns.Load())
		}
		if st, _ := s.Status("once"); !st.Removed || st.Runs != 1 {
			t.Fatalf("%s once after recovery = %+v", env.name, st)
		}
		if st, _ := s.Status("every"); st.Removed || st.Runs != 1 || !st.Next.Equal(dueAt.Add(time.Hour)) {
			t.Fatalf("%s every after recovery = %+v", env.name, st)
		}
	})
}

// hookSchedulerStore 允许测试在 claim CAS 成功后立即变更所有权。
type hookSchedulerStore struct {
	state.Store
	mu   sync.Mutex
	hook func(op, namespace, key string)
}

func (s *hookSchedulerStore) setHook(fn func(op, namespace, key string)) {
	s.mu.Lock()
	s.hook = fn
	s.mu.Unlock()
}

func (s *hookSchedulerStore) fire(op, namespace, key string) {
	s.mu.Lock()
	fn := s.hook
	s.mu.Unlock()
	if fn != nil {
		fn(op, namespace, key)
	}
}

func (s *hookSchedulerStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	ok, err := s.Store.CAS(ctx, namespace, key, old, new)
	if ok && err == nil {
		s.fire("cas", namespace, key)
	}
	return ok, err
}

func (s *hookSchedulerStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	err := s.Store.Put(ctx, namespace, key, value, opts...)
	if err == nil {
		s.fire("put", namespace, key)
	}
	return err
}

// #689：计划后失去所有权（执行前）以及 claim 成功后立即失去所有权，都不得执行 handler
// 或推进/移除任务；新 owner/epoch 接管后仍可执行一次。
func TestSchedulerOwnershipLossBeforeRunPreservesPending689(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(start)
		own := newTestOwnership("node-a", 1, true)
		ns := "ownloss689"
		s := New(WithClock(clk.Now), WithState(env.store), WithNamespace(ns), WithOwnership(own), WithHistoryLimit(5))
		var runs atomic.Int32
		if err := s.After("once", time.Hour, func(context.Context) error { runs.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		dueAt := start.Add(time.Hour)
		clk.Set(dueAt)
		rawBefore := append([]byte(nil), rawSchedulerJob(t, env.reopen(), ns, "once")...)
		s.mu.Lock()
		due := s.planDueLocked(dueAt)
		s.mu.Unlock()
		if len(due) != 1 {
			t.Fatalf("%s planned due = %d, want 1", env.name, len(due))
		}
		own.Set("node-b", 2, false)
		errs := s.runDueTaskSync(context.Background(), due[0], dueAt)
		if len(errs) != 0 {
			t.Fatalf("%s pre-run ownership loss errs = %v, want none", env.name, errs)
		}
		if runs.Load() != 0 {
			t.Fatalf("%s handler ran after ownership loss", env.name)
		}
		if st, _ := s.Status("once"); st.Running || st.Removed || st.Runs != 0 || st.Failures != 0 || !st.Next.Equal(dueAt) {
			t.Fatalf("%s once after pre-run ownership loss = %+v", env.name, st)
		}
		if got := rawSchedulerJob(t, env.reopen(), ns, "once"); !bytes.Equal(got, rawBefore) {
			t.Fatalf("%s persisted record changed by pre-run ownership loss", env.name)
		}
		if s.Stats().LeaderSkips == 0 {
			t.Fatalf("%s leader skip metric = 0 after ownership loss", env.name)
		}
		// 新 owner/epoch 接管后仍可正常执行一次。
		own.Set("node-b", 2, true)
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("%s new owner RunDue: %v", env.name, err)
		}
		if runs.Load() != 1 {
			t.Fatalf("%s new owner runs = %d, want 1", env.name, runs.Load())
		}
		if st, _ := s.Status("once"); !st.Removed || st.Runs != 1 {
			t.Fatalf("%s once after new owner run = %+v", env.name, st)
		}

		// claim 成功与 fn 之间失去所有权：不得执行 handler，且新 epoch 可回收触发点。
		clk.Set(start)
		hook := &hookSchedulerStore{Store: env.store}
		own2 := newTestOwnership("node-a", 1, true)
		ns2 := "ownlossClaim689"
		s2 := New(WithClock(clk.Now), WithState(hook), WithNamespace(ns2), WithOwnership(own2), WithHistoryLimit(5))
		var runs2 atomic.Int32
		if err := s2.After("once2", time.Hour, func(context.Context) error { runs2.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		clk.Set(dueAt)
		hook.setHook(func(op, namespace, key string) {
			if op == "cas" && namespace == ns2 && strings.HasPrefix(key, "claim/") {
				own2.Set("node-b", 2, false)
			}
		})
		err := s2.RunDue(context.Background())
		if err != nil {
			t.Fatalf("%s RunDue ownership loss after claim: %v", env.name, err)
		}
		if runs2.Load() != 0 {
			t.Fatalf("%s handler ran after ownership lost following claim", env.name)
		}
		if st, _ := s2.Status("once2"); st.Running || st.Removed || st.Runs != 0 || st.Failures != 0 || !st.Next.Equal(dueAt) {
			t.Fatalf("%s once2 after ownership loss following claim = %+v", env.name, st)
		}
		hook.setHook(nil)
		own2.Set("node-b", 2, true)
		if err := s2.RunDue(context.Background()); err != nil {
			t.Fatalf("%s new owner RunDue after claim loss: %v", env.name, err)
		}
		if runs2.Load() != 1 {
			t.Fatalf("%s new owner runs after claim loss = %d, want 1", env.name, runs2.Load())
		}
		if st, _ := s2.Status("once2"); !st.Removed || st.Runs != 1 {
			t.Fatalf("%s once2 after new owner recovery = %+v", env.name, st)
		}
	})
}

// #689：RunNow 持久化失败不得推进 next/移除一次性任务，也不得留下未落盘的内存计数。
func TestSchedulerRunNowPersistFailureLeavesSchedule689(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(start)
		own := newTestOwnership("node-a", 1, true)
		fault := &faultSchedulerStore{Store: env.store}
		ns := "runnow689"
		s := New(
			WithClock(clk.Now),
			WithState(fault),
			WithNamespace(ns),
			WithOwnership(own),
			WithHistoryLimit(5),
		)
		fn := func(context.Context) error { return nil }
		if err := s.Every("every", time.Hour, fn); err != nil {
			t.Fatal(err)
		}
		if err := s.After("once", time.Hour, fn); err != nil {
			t.Fatal(err)
		}
		if err := s.AddCron("minute", "* * * * *", fn); err != nil {
			t.Fatal(err)
		}
		wantNext := map[string]time.Time{
			"every":  start.Add(time.Hour),
			"once":   start.Add(time.Hour),
			"minute": start.Truncate(time.Minute).Add(time.Minute),
		}
		beforeRaw := map[string][]byte{}
		for name := range wantNext {
			beforeRaw[name] = append([]byte(nil), rawSchedulerJob(t, env.reopen(), ns, name)...)
		}
		persistErr := errors.New("injected RunNow persist failure")
		fault.setFail(func(namespace, key, op string) error {
			if op == "cas" && namespace == ns {
				switch key {
				case schedulerJobKey("every"), schedulerJobKey("once"), schedulerJobKey("minute"):
					return persistErr
				}
			}
			return nil
		})
		for _, name := range []string{"every", "once", "minute"} {
			err := s.RunNow(context.Background(), name)
			if !errors.Is(err, persistErr) {
				t.Fatalf("%s RunNow %s err = %v, want injected persist error", env.name, name, err)
			}
			st, ok := s.Status(name)
			if !ok || st.Running || st.Removed || st.Runs != 0 || st.Failures != 0 || st.HasRun {
				t.Fatalf("%s %s status after RunNow persist failure = %+v ok=%v", env.name, name, st, ok)
			}
			if !st.Next.Equal(wantNext[name]) {
				t.Fatalf("%s %s next after RunNow persist failure = %s, want %s", env.name, name, st.Next, wantNext[name])
			}
			if hist, _ := s.History(name, 0); len(hist) != 0 {
				t.Fatalf("%s %s history after RunNow persist failure = %+v", env.name, name, hist)
			}
			if got := rawSchedulerJob(t, env.reopen(), ns, name); !bytes.Equal(got, beforeRaw[name]) {
				t.Fatalf("%s %s persisted record changed by failed RunNow", env.name, name)
			}
		}
		fault.setFail(nil)
		for _, name := range []string{"every", "once", "minute"} {
			if err := s.RunNow(context.Background(), name); err != nil {
				t.Fatalf("%s RunNow %s after fault clear: %v", env.name, name, err)
			}
			st, _ := s.Status(name)
			if st.Running || st.Removed || st.Runs != 1 || !st.Next.Equal(wantNext[name]) {
				t.Fatalf("%s %s after RunNow recovery = %+v, want next %s", env.name, name, st, wantNext[name])
			}
			if hist, _ := s.History(name, 0); len(hist) != 1 || !hist[0].Success {
				t.Fatalf("%s %s history after RunNow recovery = %+v", env.name, name, hist)
			}
		}
	})
}

// #689：recordOccurrence 持久化失败回滚执行统计并保留 due pending；故障清除后可重试。
func TestSchedulerDuePersistenceFailureRetriesPending689(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(start)
		own := newTestOwnership("node-a", 1, true)
		fault := &faultSchedulerStore{Store: env.store}
		ns := "duepersist689"
		s := New(
			WithClock(clk.Now),
			WithState(fault),
			WithNamespace(ns),
			WithOwnership(own),
			WithHistoryLimit(5),
		)
		var runs atomic.Int32
		if err := s.After("once", time.Hour, func(context.Context) error {
			runs.Add(1)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		dueAt := start.Add(time.Hour)
		clk.Set(dueAt)
		beforeRaw := append([]byte(nil), rawSchedulerJob(t, env.reopen(), ns, "once")...)
		persistErr := errors.New("injected due persist failure")
		fault.setFail(func(namespace, key, op string) error {
			if op == "cas" && namespace == ns && key == schedulerJobKey("once") {
				return persistErr
			}
			return nil
		})
		err := s.RunDue(context.Background())
		if !errors.Is(err, persistErr) {
			t.Fatalf("%s RunDue persist failure err = %v, want injected error", env.name, err)
		}
		if runs.Load() != 1 {
			t.Fatalf("%s handler runs on failed commit = %d, want 1 (invoked)", env.name, runs.Load())
		}
		if st, _ := s.Status("once"); st.Running || st.Removed || st.Runs != 0 || st.Failures != 0 || st.HasRun || !st.Next.Equal(dueAt) {
			t.Fatalf("%s once after persist failure = %+v", env.name, st)
		}
		if hist, _ := s.History("once", 0); len(hist) != 0 {
			t.Fatalf("%s history after persist failure = %+v", env.name, hist)
		}
		if got := rawSchedulerJob(t, env.reopen(), ns, "once"); !bytes.Equal(got, beforeRaw) {
			t.Fatalf("%s persisted record changed by failed due commit", env.name)
		}
		readOnly := New(WithClock(clk.Now), WithState(env.reopen()), WithNamespace(ns), WithOwnership(own))
		if st, ok := readOnly.Status("once"); !ok || st.Removed || st.Runs != 0 || !st.Next.Equal(dueAt) {
			t.Fatalf("%s reopened once after persist failure = %+v ok=%v", env.name, st, ok)
		}
		fault.setFail(nil)
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("%s RunDue retry after persist fault clear: %v", env.name, err)
		}
		if runs.Load() != 2 {
			t.Fatalf("%s handler runs after retry = %d, want 2 (at-least-once)", env.name, runs.Load())
		}
		if st, _ := s.Status("once"); !st.Removed || st.Runs != 1 || st.Failures != 0 {
			t.Fatalf("%s once after retry = %+v", env.name, st)
		}
		persisted := New(WithClock(clk.Now), WithState(env.reopen()), WithNamespace(ns), WithOwnership(own))
		if st, ok := persisted.Status("once"); !ok || !st.Removed || st.Runs != 1 {
			t.Fatalf("%s persisted once after retry = %+v ok=%v", env.name, st, ok)
		}
	})
}

// #689/#704：recordOccurrence 成功但 finalize/advance/remove 持久化失败时回滚内存计划状态、
// 保留已提交 claim 与 finalizePending 标记并报告错误；故障清除后重试只补做 finalize
// 推进/移除，不重跑 handler、不重复记录历史。
func TestSchedulerFinalizePersistFailureKeepsPending689(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		clk := newFakeClock(start)
		own := newTestOwnership("node-a", 1, true)
		fault := &faultSchedulerStore{Store: env.store}
		ns := "finalize689"
		s := New(
			WithClock(clk.Now),
			WithState(fault),
			WithNamespace(ns),
			WithOwnership(own),
			WithHistoryLimit(5),
		)
		var onceRuns, everyRuns atomic.Int32
		if err := s.After("once", time.Hour, func(context.Context) error { onceRuns.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		if err := s.Every("every", time.Hour, func(context.Context) error { everyRuns.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		dueAt := start.Add(time.Hour)
		clk.Set(dueAt)
		finalizeErr := errors.New("injected finalize persist failure")
		var mu sync.Mutex
		casCounts := map[string]int{}
		fault.setFail(func(namespace, key, op string) error {
			if op != "cas" || namespace != ns || (key != schedulerJobKey("once") && key != schedulerJobKey("every")) {
				return nil
			}
			mu.Lock()
			casCounts[key]++
			n := casCounts[key]
			mu.Unlock()
			if n == 2 { // 第 1 次为 recordOccurrence 提交，第 2 次为 finalize 推进/移除提交
				return finalizeErr
			}
			return nil
		})
		err := s.RunDue(context.Background())
		if !errors.Is(err, finalizeErr) {
			t.Fatalf("%s RunDue finalize failure err = %v, want injected error", env.name, err)
		}
		if onceRuns.Load() != 1 || everyRuns.Load() != 1 {
			t.Fatalf("%s handler runs on finalize failure once=%d every=%d, want 1/1", env.name, onceRuns.Load(), everyRuns.Load())
		}
		if st, _ := s.Status("once"); st.Running || st.Removed || st.Runs != 1 || st.Failures != 0 || !st.Next.Equal(dueAt) {
			t.Fatalf("%s once after finalize failure = %+v", env.name, st)
		}
		if st, _ := s.Status("every"); st.Running || st.Removed || st.Runs != 1 || !st.Next.Equal(dueAt) {
			t.Fatalf("%s every after finalize failure = %+v", env.name, st)
		}
		readOnly := New(WithClock(clk.Now), WithState(env.reopen()), WithNamespace(ns), WithOwnership(own))
		if st, ok := readOnly.Status("once"); !ok || st.Removed || st.Runs != 1 || !st.Next.Equal(dueAt) {
			t.Fatalf("%s persisted once after finalize failure = %+v ok=%v", env.name, st, ok)
		}
		if st, ok := readOnly.Status("every"); !ok || st.Removed || st.Runs != 1 || !st.Next.Equal(dueAt) {
			t.Fatalf("%s persisted every after finalize failure = %+v ok=%v", env.name, st, ok)
		}
		fault.setFail(nil)
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("%s RunDue retry after finalize fault clear: %v", env.name, err)
		}
		// #704：已提交触发点的 claim 未释放，finalize 重试只推进/移除，不重复执行 handler。
		if onceRuns.Load() != 1 || everyRuns.Load() != 1 {
			t.Fatalf("%s handler runs after finalize retry once=%d every=%d, want 1/1 (no duplicate)", env.name, onceRuns.Load(), everyRuns.Load())
		}
		if st, _ := s.Status("once"); !st.Removed || st.Runs != 1 || st.Failures != 0 {
			t.Fatalf("%s once after finalize retry = %+v", env.name, st)
		}
		if st, _ := s.Status("every"); st.Removed || st.Runs != 1 || !st.Next.Equal(dueAt.Add(time.Hour)) {
			t.Fatalf("%s every after finalize retry = %+v", env.name, st)
		}
		persisted := New(WithClock(clk.Now), WithState(env.reopen()), WithNamespace(ns), WithOwnership(own))
		if st, k := persisted.Status("once"); !k || !st.Removed || st.Runs != 1 {
			t.Fatalf("%s persisted once after finalize retry = %+v ok=%v", env.name, st, k)
		}
		if st, k := persisted.Status("every"); !k || st.Removed || !st.Next.Equal(dueAt.Add(time.Hour)) || st.Runs != 1 {
			t.Fatalf("%s persisted every after finalize retry = %+v ok=%v", env.name, st, k)
		}
		for _, name := range []string{"once", "every"} {
			hist, _ := persisted.History(name, 0)
			if len(hist) != 1 || !hist[0].Scheduled.Equal(dueAt) {
				t.Fatalf("%s persisted %s history after finalize retry = %+v, want one record for %s", env.name, name, hist, dueAt)
			}
		}
	})
}
