package scheduler

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// #892 回归测试：durable scheduler retention 必须保留活跃记录并同步内存基线；
// 瞬时 List 错误必须重试；Stop 必须共享完成屏障；jitter cron Next 必须选择最早触发点。

// listFaultSchedulerStore 为 #892 提供确定性的 List 故障注入。
type listFaultSchedulerStore struct {
	state.Store
	mu       sync.Mutex
	failNext int
	calls    int
	err      error
}

func (s *listFaultSchedulerStore) failLists(n int, err error) {
	s.mu.Lock()
	s.failNext = n
	s.err = err
	s.mu.Unlock()
}

func (s *listFaultSchedulerStore) listCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *listFaultSchedulerStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	s.mu.Lock()
	s.calls++
	fail := s.failNext > 0
	var err error
	if fail {
		s.failNext--
		err = s.err
	}
	s.mu.Unlock()
	if fail {
		return nil, err
	}
	return s.Store.List(ctx, namespace, prefix, limit)
}

func schedulerStoredJobKeys892(t *testing.T, store state.Store) []string {
	t.Helper()
	items, err := store.List(context.Background(), "scheduler", "job/", 0)
	if err != nil {
		t.Fatalf("List persisted scheduler jobs: %v", err)
	}
	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}
	sort.Strings(keys)
	return keys
}

// #892 probe 3：瞬时 List 错误不得永久污染 loaded，必须在下次访问重试。
// 错误实现：在 List 之前设置 loaded=true。
func TestSchedulerTransientListErrorRetries892(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		own := newTestOwnership("node-a", 1, true)
		seed := New(WithClock(clk.Now), WithState(env.store), WithOwnership(own))
		if err := seed.Every("persisted", time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s seed Every: %v", env.name, err)
		}
		if err := seed.RunNow(context.Background(), "persisted"); err != nil {
			t.Fatalf("%s seed RunNow: %v", env.name, err)
		}

		sentinel := errors.New("scheduler892 transient list failure")
		flaky := &listFaultSchedulerStore{Store: env.store}
		flaky.failLists(1, sentinel)
		var reported []error
		s := New(
			WithClock(clk.Now),
			WithState(flaky),
			WithOwnership(newTestOwnership("node-a", 1, true)),
			WithPersistError(func(err error) { reported = append(reported, err) }),
		)
		if _, ok := s.Status("persisted"); ok {
			t.Fatalf("%s Status succeeded while first List failed", env.name)
		}
		if s.dur.loaded {
			t.Fatalf("%s loaded=true after failed List", env.name)
		}
		if len(reported) == 0 || !errors.Is(reported[0], sentinel) {
			t.Fatalf("%s reported list error = %v, want sentinel", env.name, reported)
		}
		if got := flaky.listCalls(); got != 1 {
			t.Fatalf("%s List calls after failure = %d, want 1", env.name, got)
		}

		st, ok := s.Status("persisted")
		if !ok || st.Runs != 1 || !st.HasRun || !st.LastSuccess {
			t.Fatalf("%s retried Status = %+v ok=%v, want recovered runs=1", env.name, st, ok)
		}
		if !s.dur.loaded {
			t.Fatalf("%s loaded=false after successful retry", env.name)
		}
		afterRetry := flaky.listCalls()
		if afterRetry <= 1 {
			t.Fatalf("%s List calls after retry = %d, want a retried List (>1)", env.name, afterRetry)
		}
		// Once loaded, later accesses must not List again (and must not re-fail).
		flaky.failLists(1, errors.New("must not be called after successful load"))
		if _, ok := s.Status("persisted"); !ok {
			t.Fatalf("%s Status lost after loaded", env.name)
		}
		if got := flaky.listCalls(); got != afterRetry {
			t.Fatalf("%s List calls after loaded access = %d, want %d", env.name, got, afterRetry)
		}
	})
}

// #892 probe 1：retention 只回收终态（removed/canceled）记录；即使 max_jobs
// 低于活跃任务数，活跃任务也必须保留且 persistedRaw 不得失配；已回收终态记录
// 需与内存状态对账。
func TestSchedulerRetentionPreservesActiveJobsAndReconcilesMemory892(t *testing.T) {
	forEachSchedulerBackend(t, func(t *testing.T, env *durableStoreEnv) {
		clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		own := newTestOwnership("node-a", 1, true)
		s := New(
			WithClock(clk.Now),
			WithState(env.store),
			WithOwnership(own),
			WithMaxRetainedJobs(1),
		)
		noop := func(context.Context) error { return nil }
		if err := s.Every("a", time.Hour, noop); err != nil {
			t.Fatalf("%s Every a: %v", env.name, err)
		}
		if err := s.Every("b", time.Hour, noop); err != nil {
			t.Fatalf("%s Every b: %v", env.name, err)
		}
		// Trigger loadDurableLocked + cleanupRetentionLocked while both jobs are active.
		if _, ok := s.Status("a"); !ok {
			t.Fatalf("%s Status a missing", env.name)
		}
		if keys := schedulerStoredJobKeys892(t, env.store); len(keys) != 2 ||
			keys[0] != "job/a" || keys[1] != "job/b" {
			t.Fatalf("%s active records after retention = %v, want [job/a job/b]", env.name, keys)
		}
		for _, name := range []string{"a", "b"} {
			if err := s.RunNow(context.Background(), name); err != nil {
				t.Fatalf("%s RunNow(%s) after retention: %v", env.name, name, err)
			}
			if st, ok := s.Status(name); !ok || st.Runs != 1 || !st.LastSuccess {
				t.Fatalf("%s status %s = %+v ok=%v", env.name, name, st, ok)
			}
		}
		if got := s.Stats().StaleCommits; got != 0 {
			t.Fatalf("%s stale commits = %d, want 0", env.name, got)
		}

		// Remove a (terminal) then register c: only terminal a is eligible, active
		// b and c survive even though max_jobs=1.
		s.Remove("a")
		if err := s.Every("c", time.Hour, noop); err != nil {
			t.Fatalf("%s Every c: %v", env.name, err)
		}
		keys := schedulerStoredJobKeys892(t, env.store)
		if len(keys) != 2 || keys[0] != "job/b" || keys[1] != "job/c" {
			t.Fatalf("%s records after terminal eviction = %v, want [job/b job/c]", env.name, keys)
		}
		if got := s.Stats().RetentionCleanup; got == 0 {
			t.Fatalf("%s retention cleanup metric = 0", env.name)
		}
		// Evicted terminal job stays observable in memory but its stale persistedRaw
		// must be cleared so re-registering/using the name does not wedge CAS.
		if st, ok := s.Status("a"); !ok || !st.Removed || !st.Canceled {
			t.Fatalf("%s evicted terminal a status = %+v ok=%v", env.name, st, ok)
		}
		if err := s.Every("a", time.Hour, noop); err != nil {
			t.Fatalf("%s re-register a: %v", env.name, err)
		}
		if err := s.RunNow(context.Background(), "a"); err != nil {
			t.Fatalf("%s RunNow re-registered a: %v", env.name, err)
		}
		if err := s.RunNow(context.Background(), "c"); err != nil {
			t.Fatalf("%s RunNow c: %v", env.name, err)
		}
		readOnly := New(WithClock(clk.Now), WithState(env.reopen()))
		if st, ok := readOnly.Status("a"); !ok || st.Removed || st.Canceled || st.Runs != 1 || !st.LastSuccess {
			t.Fatalf("%s persisted reactivated a = %+v ok=%v", env.name, st, ok)
		}
		if st, ok := readOnly.Status("c"); !ok || st.Runs != 1 || !st.LastSuccess {
			t.Fatalf("%s persisted c = %+v ok=%v", env.name, st, ok)
		}
		if got := s.Stats().StaleCommits; got != 0 {
			t.Fatalf("%s final stale commits = %d, want 0", env.name, got)
		}
	})
}

// #892 错误路径：retention Delete 失败时必须保留记录与内存状态，并在后续清理中可重试。
func TestSchedulerRetentionDeleteFailureLeavesRecordAndRetries892(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	base := state.NewMemory()
	fault := &faultSchedulerStore{Store: base}
	own := newTestOwnership("node-a", 1, true)
	var reported []error
	s := New(
		WithClock(clk.Now),
		WithState(fault),
		WithOwnership(own),
		WithMaxRetainedJobs(1),
		WithPersistError(func(err error) { reported = append(reported, err) }),
	)
	noop := func(context.Context) error { return nil }
	if err := s.Every("old", time.Hour, noop); err != nil {
		t.Fatalf("Every old: %v", err)
	}
	s.Remove("old")
	oldRaw, err := base.Get(context.Background(), "scheduler", "job/old")
	if err != nil {
		t.Fatalf("Get old record: %v", err)
	}
	sentinel := errors.New("scheduler892 injected delete failure")
	fault.setFail(func(namespace, key, op string) error {
		if op == "delete" && namespace == "scheduler" && key == "job/old" {
			return sentinel
		}
		return nil
	})
	if err := s.Every("live", time.Hour, noop); err != nil {
		t.Fatalf("Every live: %v", err)
	}
	if len(reported) == 0 || !errors.Is(reported[0], sentinel) {
		t.Fatalf("reported = %v, want injected delete failure", reported)
	}
	if got, err := base.Get(context.Background(), "scheduler", "job/old"); err != nil || !bytes.Equal(got, oldRaw) {
		t.Fatalf("old record after failed delete = (%q, %v), want preserved", got, err)
	}
	if _, ok := s.Status("live"); !ok {
		t.Fatal("live job missing after failed retention delete")
	}
	fault.setFail(nil)
	reported = nil
	if err := s.Every("trigger", time.Hour, noop); err != nil {
		t.Fatalf("Every trigger: %v", err)
	}
	if len(reported) != 0 {
		t.Fatalf("unexpected errors after retry cleanup: %v", reported)
	}
	if _, err := base.Get(context.Background(), "scheduler", "job/old"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("old record after retry cleanup err = %v, want ErrNotFound", err)
	}
	for _, name := range []string{"live", "trigger"} {
		if err := s.RunNow(context.Background(), name); err != nil {
			t.Fatalf("RunNow(%s): %v", name, err)
		}
	}
	if got := s.Stats().RetentionCleanup; got == 0 {
		t.Fatal("retention cleanup metric = 0 after successful retry")
	}
}

// #892 并发：并发 retention（新注册）与活跃任务 RunNow 不得丢更新、报 stale owner
// 或产生重复任务。
func TestSchedulerConcurrentRetentionAndRunNow892(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	own := newTestOwnership("node-a", 1, true)
	s := New(
		WithClock(clk.Now),
		WithState(state.NewMemory()),
		WithOwnership(own),
		WithMaxRetainedJobs(2),
	)
	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			name := "job-" + string(rune('a'+i))
			if err := s.Every(name, time.Hour, func(context.Context) error { return nil }); err != nil {
				errs <- err
				return
			}
			errs <- s.RunNow(context.Background(), name)
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent register/run error: %v", err)
		}
	}
	if jobs := s.Jobs(); len(jobs) != workers {
		t.Fatalf("Jobs len = %d, want %d (%v)", len(jobs), workers, jobs)
	}
	if got := s.Stats().StaleCommits; got != 0 {
		t.Fatalf("stale commits = %d, want 0", got)
	}
	readOnly := New(WithClock(clk.Now), WithState(s.dur.store))
	for i := range workers {
		name := "job-" + string(rune('a'+i))
		if st, ok := readOnly.Status(name); !ok || st.Runs != 1 || !st.LastSuccess {
			t.Fatalf("persisted %s = %+v ok=%v", name, st, ok)
		}
	}
}

// #892 probe 4：每次 Stop 调用都等待共享完成屏障或自身 ctx 截止；首次超时不得
// 让第二次 Stop 提前返回，被取消的调用方返回 ctx 错误时其他调用方仍继续等待完成。
func TestSchedulerStopSharedCompletionBarrier892(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newFakeClock(at(0, 0, 0))
		driver := newTickDriver()
		s := New(append([]Option{WithClock(clk.Now)}, driver.options()...)...)
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseJob()
		if err := s.Every("slow", time.Second, func(context.Context) error {
			close(started)
			<-release
			return nil
		}); err != nil {
			t.Fatalf("Every: %v", err)
		}
		if err := s.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			releaseJob()
			_ = s.Stop(context.Background())
		}()
		clk.Set(at(0, 0, 0).Add(time.Second))
		driver.tick(t)
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("slow job did not start")
		}

		timeoutCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := s.Stop(timeoutCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first Stop = %v, want context.DeadlineExceeded", err)
		}

		waiters := make([]chan error, 2)
		for i := range waiters {
			waiters[i] = make(chan error, 1)
			go func(ch chan error) { ch <- s.Stop(context.Background()) }(waiters[i])
		}
		synctest.Wait()
		for i, ch := range waiters {
			select {
			case err := <-ch:
				t.Fatalf("waiter %d returned before job completed: %v", i, err)
			default:
			}
		}

		canceledCtx, cancelCaller := context.WithCancel(context.Background())
		cancelCaller()
		if err := s.Stop(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Stop = %v, want context.Canceled", err)
		}
		synctest.Wait()
		for i, ch := range waiters {
			select {
			case err := <-ch:
				t.Fatalf("waiter %d returned while job still blocked: %v", i, err)
			default:
			}
		}

		releaseJob()
		for i, ch := range waiters {
			if err := <-ch; err != nil {
				t.Fatalf("waiter %d Stop = %v, want nil", i, err)
			}
		}
		if err := s.Stop(context.Background()); err != nil {
			t.Fatalf("repeated Stop after completion = %v, want nil", err)
		}
	})
}

// #892 jitter 与 scheduler 一致性：scheduler 的 Next 与触发序列使用与 Cron.Next
// 相同的最早 jitter 后触发点（跨基础触发点不跳过更早触发）。
func TestSchedulerJitteredCronConsumesEarliestTriggers892(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	opts := CronOptions{Jitter: 2 * time.Minute, JitterSeed: 2}
	cron, err := ParseCronWithOptions("* * * * *", opts)
	if err != nil {
		t.Fatalf("ParseCronWithOptions: %v", err)
	}
	wantFirst := cron.Next(start)
	baseTwo := time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC)
	if !wantFirst.Equal(baseTwo.Add(cron.jitterOffset(baseTwo))) || wantFirst.Second() != 32 {
		t.Fatalf("cron Next(%s) = %s, want 00:02:32.237...", start, wantFirst)
	}

	clk := newFakeClock(start)
	s := New(WithClock(clk.Now))
	var runs atomic.Int32
	if err := s.AddCronWithOptions("jittered", "* * * * *", CronJobOptions{CronOptions: opts}, func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("AddCronWithOptions: %v", err)
	}
	if next, ok := s.Next("jittered"); !ok || !next.Equal(wantFirst) {
		t.Fatalf("scheduler Next = %s ok=%v, want %s", next, ok, wantFirst)
	}
	clk.Set(wantFirst)
	if err := s.RunDue(context.Background()); err != nil {
		t.Fatalf("RunDue first: %v", err)
	}
	if runs.Load() != 1 {
		t.Fatalf("runs after first trigger = %d, want 1", runs.Load())
	}
	wantSecond := cron.Next(wantFirst)
	baseOne := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	if !wantSecond.Equal(baseOne.Add(cron.jitterOffset(baseOne))) || wantSecond.Second() != 47 {
		t.Fatalf("cron Next(first) = %s, want 00:02:47.695...", wantSecond)
	}
	if next, ok := s.Next("jittered"); !ok || !next.Equal(wantSecond) {
		t.Fatalf("scheduler next after first = %s ok=%v, want %s", next, ok, wantSecond)
	}
	clk.Set(wantSecond)
	if err := s.RunDue(context.Background()); err != nil {
		t.Fatalf("RunDue second: %v", err)
	}
	if runs.Load() != 2 {
		t.Fatalf("runs after second trigger = %d, want 2", runs.Load())
	}
	history, ok := s.History("jittered", 0)
	if !ok || len(history) < 2 {
		t.Fatalf("history = %+v ok=%v", history, ok)
	}
	gotScheduled := make([]time.Time, 0, 2)
	for _, rec := range history {
		if !rec.Skipped {
			gotScheduled = append(gotScheduled, rec.Scheduled)
		}
	}
	if len(gotScheduled) != 2 || !gotScheduled[0].Equal(wantFirst) || !gotScheduled[1].Equal(wantSecond) {
		t.Fatalf("scheduled triggers = %v, want [%s %s]", gotScheduled, wantFirst, wantSecond)
	}
}
