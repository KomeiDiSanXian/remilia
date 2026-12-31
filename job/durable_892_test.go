package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// #892 回归测试：durable retention 仅回收终态记录并保留活跃内存条目/顺序与持久状态；
// orphan 重注册必须保持唯一顺序并可回滚；瞬时 List 错误必须重试；每次 Stop 调用
// 都必须等待共享完成屏障。

type listFaultJobStore struct {
	state.Store
	mu       sync.Mutex
	failNext int
	calls    int
	err      error
}

func (s *listFaultJobStore) failLists(n int, err error) {
	s.mu.Lock()
	s.failNext = n
	s.err = err
	s.mu.Unlock()
}

func (s *listFaultJobStore) listCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *listFaultJobStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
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

func jobStoredKeys892(t *testing.T, store state.Store) []string {
	t.Helper()
	items, err := store.List(context.Background(), "jobs", "job/", 0)
	if err != nil {
		t.Fatalf("List persisted jobs: %v", err)
	}
	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}
	return keys
}

// #892 probe 3：瞬时 List 错误不得污染 loaded，下次 Status 必须重试。
func TestJobTransientListErrorRetries892(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
		clk := &testClock{now: now}
		own := newDurableOwnership("node-a", 1, true)
		seed := NewManager(WithClock(clk.Now), WithState(env.store), WithOwnership(own))
		if err := seed.Register(Spec{ID: "persisted"}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s seed Register: %v", env.name, err)
		}
		if err := seed.Run(context.Background(), "persisted"); err != nil {
			t.Fatalf("%s seed Run: %v", env.name, err)
		}

		sentinel := errors.New("job892 transient list failure")
		flaky := &listFaultJobStore{Store: env.store}
		flaky.failLists(1, sentinel)
		var reported []error
		m := NewManager(
			WithClock(clk.Now),
			WithState(flaky),
			WithOwnership(newDurableOwnership("node-a", 1, true)),
			WithOnPersistError(func(err error) { reported = append(reported, err) }),
		)
		if _, ok := m.Status("persisted"); ok {
			t.Fatalf("%s Status succeeded while first List failed", env.name)
		}
		if m.dur.loaded {
			t.Fatalf("%s loaded=true after failed List", env.name)
		}
		if len(reported) == 0 || !errors.Is(reported[0], sentinel) {
			t.Fatalf("%s reported list error = %v, want sentinel", env.name, reported)
		}
		if got := flaky.listCalls(); got != 1 {
			t.Fatalf("%s List calls after failure = %d, want 1", env.name, got)
		}

		st, ok := m.Status("persisted")
		if !ok || st.Runs != 1 || !st.HasRun || !st.LastSuccess || st.State != StateSucceeded {
			t.Fatalf("%s retried Status = %+v ok=%v, want recovered runs=1", env.name, st, ok)
		}
		if !m.dur.loaded {
			t.Fatalf("%s loaded=false after successful retry", env.name)
		}
		afterRetry := flaky.listCalls()
		if afterRetry <= 1 {
			t.Fatalf("%s List calls after retry = %d, want a retried List (>1)", env.name, afterRetry)
		}
		flaky.failLists(1, errors.New("must not be called after successful load"))
		if list := m.List(); len(list) != 1 || list[0].ID != "persisted" {
			t.Fatalf("%s List after load = %+v, want [persisted]", env.name, list)
		}
		if got := flaky.listCalls(); got != afterRetry {
			t.Fatalf("%s List calls after loaded access = %d, want %d", env.name, got, afterRetry)
		}
	})
}

// #892 probe 2：orphan 重注册保持 m.order 唯一；回滚恢复 orphan 占位条目并保持
// 唯一顺序；Start 只注册一次 cron 任务。
func TestJobOrphanReRegistrationUniqueOrderAndRollback892(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
		clk := &testClock{now: now}
		seed := NewManager(WithClock(clk.Now), WithState(env.store), WithOwnership(newDurableOwnership("node-a", 1, true)))
		if err := seed.Register(Spec{ID: "x", Schedule: "* * * * *"}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s seed Register: %v", env.name, err)
		}
		rawBefore, err := env.store.Get(context.Background(), "jobs", jobStateKey("x"))
		if err != nil {
			t.Fatalf("%s Get seed record: %v", env.name, err)
		}

		fault := &jobFaultStore{Store: env.store}
		fake := newFakeScheduler()
		var reported []error
		m := NewManager(
			WithScheduler(fake),
			WithClock(clk.Now),
			WithState(fault),
			WithOwnership(newDurableOwnership("node-a", 1, true)),
			WithOnPersistError(func(err error) { reported = append(reported, err) }),
		)
		if st, ok := m.Status("x"); !ok || st.ID != "x" {
			t.Fatalf("%s orphan Status = %+v ok=%v", env.name, st, ok)
		}
		if len(m.order) != 1 || m.order[0] != "x" || !m.entries["x"].orphan || m.entries["x"].fn != nil {
			t.Fatalf("%s initial orphan state order=%v entry=%+v", env.name, m.order, m.entries["x"])
		}

		sentinel := errors.New("job892 injected orphan persist failure")
		fault.setFail(func(namespace, key, op string) error {
			if op == "cas" && namespace == "jobs" && key == jobStateKey("x") {
				return sentinel
			}
			return nil
		})
		if err := m.Register(Spec{ID: "x", Schedule: "* * * * *"}, func(context.Context) error { return nil }); !errors.Is(err, sentinel) {
			t.Fatalf("%s Register with failing persist = %v, want sentinel", env.name, err)
		}
		if len(reported) == 0 || !errors.Is(reported[0], sentinel) {
			t.Fatalf("%s reported persist errors = %v", env.name, reported)
		}
		if list := m.List(); len(list) != 1 || list[0].ID != "x" {
			t.Fatalf("%s List after failed orphan register = %+v, want one x", env.name, list)
		}
		if len(m.order) != 1 || m.order[0] != "x" {
			t.Fatalf("%s order after failed orphan register = %v, want [x]", env.name, m.order)
		}
		if e := m.entries["x"]; e == nil || !e.orphan || e.fn != nil {
			t.Fatalf("%s orphan not restored after rollback: %+v", env.name, e)
		}
		if raw, err := env.store.Get(context.Background(), "jobs", jobStateKey("x")); err != nil || !bytes.Equal(raw, rawBefore) {
			t.Fatalf("%s persisted record changed after failed orphan register: (%q, %v)", env.name, raw, err)
		}

		fault.setFail(nil)
		if err := m.Register(Spec{ID: "x", Schedule: "* * * * *"}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("%s retried orphan Register: %v", env.name, err)
		}
		if list := m.List(); len(list) != 1 || list[0].ID != "x" {
			t.Fatalf("%s List after orphan register = %+v, want one x", env.name, list)
		}
		if len(m.order) != 1 || m.order[0] != "x" {
			t.Fatalf("%s order after orphan register = %v, want [x]", env.name, m.order)
		}
		if e := m.entries["x"]; e == nil || e.orphan || e.fn == nil {
			t.Fatalf("%s live entry after orphan register = %+v", env.name, e)
		}
		if err := m.Start(); err != nil {
			t.Fatalf("%s Start after orphan register: %v", env.name, err)
		}
		defer func() {
			if err := m.Stop(context.Background()); err != nil {
				t.Errorf("%s Stop: %v", env.name, err)
			}
		}()
		fake.mu.Lock()
		scheduleCount := len(fake.schedules)
		expr := fake.schedules[schedulerName("x")]
		fake.mu.Unlock()
		if scheduleCount != 1 || expr != "* * * * *" {
			t.Fatalf("%s fake schedules = %v, want exactly jobs/x", env.name, fake.schedules)
		}
	})
}

// #892 probe 1：活跃记录即使超过 max_jobs 也保留；终态回收保留内存条目/顺序，
// 清除 persistedRaw，使后续重跑重新创建记录而不是报 stale-owner 冲突。
func TestJobRetentionPreservesActiveAndLiveEntries892(t *testing.T) {
	forEachJobBackend(t, func(t *testing.T, env *jobStoreEnv) {
		now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
		clk := &testClock{now: now}
		own := newDurableOwnership("node-a", 1, true)
		m := NewManager(
			WithClock(clk.Now),
			WithState(env.store),
			WithOwnership(own),
			WithMaxRetainedJobs(1),
		)
		noop := func(context.Context) error { return nil }
		if err := m.Register(Spec{ID: "a"}, noop); err != nil {
			t.Fatalf("%s Register a: %v", env.name, err)
		}
		if err := m.Register(Spec{ID: "b"}, noop); err != nil {
			t.Fatalf("%s Register b: %v", env.name, err)
		}
		if keys := jobStoredKeys892(t, env.store); len(keys) != 2 ||
			keys[0] != "job/a" || keys[1] != "job/b" {
			t.Fatalf("%s active records after retention = %v, want [job/a job/b]", env.name, keys)
		}
		for _, id := range []string{"a", "b"} {
			if err := m.Run(context.Background(), id); err != nil {
				t.Fatalf("%s Run(%s) while active: %v", env.name, id, err)
			}
			if st, ok := m.Status(id); !ok || st.State != StateSucceeded || st.Runs != 1 {
				t.Fatalf("%s status %s = %+v ok=%v", env.name, id, st, ok)
			}
		}
		if got := m.Stats().StaleCommits; got != 0 {
			t.Fatalf("%s stale commits = %d, want 0", env.name, got)
		}

		// Registering c triggers cleanup: a and b are terminal records eligible
		// for eviction, while c is active and must survive. Live entries/order
		// for a/b must stay so they can still be Run again.
		if err := m.Register(Spec{ID: "c"}, noop); err != nil {
			t.Fatalf("%s Register c: %v", env.name, err)
		}
		if keys := jobStoredKeys892(t, env.store); len(keys) != 1 || keys[0] != "job/c" {
			t.Fatalf("%s records after terminal eviction = %v, want [job/c]", env.name, keys)
		}
		list := m.List()
		if len(list) != 3 || list[0].ID != "a" || list[1].ID != "b" || list[2].ID != "c" {
			t.Fatalf("%s List after eviction = %+v, want [a b c]", env.name, list)
		}
		if got := m.Stats().RetentionCleanup; got < 2 {
			t.Fatalf("%s retention cleanup = %d, want >= 2", env.name, got)
		}

		// Rerunning a/b must succeed and recreate their persisted records.
		for _, id := range []string{"a", "b"} {
			if err := m.Run(context.Background(), id); err != nil {
				t.Fatalf("%s rerun %s after retention eviction: %v", env.name, id, err)
			}
			if st, ok := m.Status(id); !ok || st.State != StateSucceeded || st.Runs != 2 {
				t.Fatalf("%s status %s after rerun = %+v ok=%v", env.name, id, st, ok)
			}
		}
		if err := m.Run(context.Background(), "c"); err != nil {
			t.Fatalf("%s Run c: %v", env.name, err)
		}
		if keys := jobStoredKeys892(t, env.store); len(keys) < 1 {
			t.Fatalf("%s no records after reruns", env.name)
		}
		readOnly := NewManager(WithClock(clk.Now), WithState(env.reopen()))
		if st, ok := readOnly.Status("a"); !ok || st.State != StateSucceeded || st.Runs != 2 || !st.LastSuccess {
			t.Fatalf("%s persisted rerun a = %+v ok=%v", env.name, st, ok)
		}
		if got := m.Stats().StaleCommits; got != 0 {
			t.Fatalf("%s final stale commits = %d, want 0", env.name, got)
		}
	})
}

// #892 并发：并发 Register/Run 与 retention 清理不得产生重复条目、丢失活跃任务
// 或因 stale-owner 写入失败。
func TestJobConcurrentRetentionAndRun892(t *testing.T) {
	now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	clk := &testClock{now: now}
	m := NewManager(
		WithClock(clk.Now),
		WithState(state.NewMemory()),
		WithOwnership(newDurableOwnership("node-a", 1, true)),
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
			id := fmt.Sprintf("j%d", i)
			if err := m.Register(Spec{ID: id}, func(context.Context) error { return nil }); err != nil {
				errs <- err
				return
			}
			errs <- m.Run(context.Background(), id)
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
	list := m.List()
	if len(list) != workers {
		t.Fatalf("List len = %d, want %d (%+v)", len(list), workers, list)
	}
	seen := make(map[string]bool, len(list))
	for _, st := range list {
		if seen[st.ID] {
			t.Fatalf("duplicate List entry for %s", st.ID)
		}
		seen[st.ID] = true
		if st.Runs != 1 || st.State != StateSucceeded {
			t.Fatalf("status %s = %+v, want one successful run", st.ID, st)
		}
	}
	if got := m.Stats().StaleCommits; got != 0 {
		t.Fatalf("stale commits = %d, want 0", got)
	}
}

// #892 probe 4：重复/并发 Stop 等待共享完成屏障或自身 ctx 截止；超时/取消错误原样保留。
func TestManagerStopSharedCompletionBarrier892(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager()
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseJob()
		if err := m.Register(Spec{ID: "slow"}, func(context.Context) error {
			close(started)
			<-release
			return nil
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		runDone := make(chan error, 1)
		go func() { runDone <- m.Run(context.Background(), "slow") }()
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("slow job did not start")
		}

		timeoutCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := m.Stop(timeoutCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first Stop = %v, want context.DeadlineExceeded", err)
		}
		if st, ok := m.Status("slow"); !ok || !st.Running {
			t.Fatalf("job not still running after timed-out Stop: %+v ok=%v", st, ok)
		}

		waiters := make([]chan error, 2)
		for i := range waiters {
			waiters[i] = make(chan error, 1)
			go func(ch chan error) { ch <- m.Stop(context.Background()) }(waiters[i])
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
		if err := m.Stop(canceledCtx); !errors.Is(err, context.Canceled) {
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
		if err := <-runDone; err != nil {
			t.Fatalf("Run after Stop completion = %v, want nil", err)
		}
		if err := m.Stop(context.Background()); err != nil {
			t.Fatalf("repeated Stop after completion = %v, want nil", err)
		}
	})
}
