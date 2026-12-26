package job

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

	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

type fakeScheduler struct {
	mu        sync.Mutex
	schedules map[string]string
	fns       map[string]func(context.Context) error
}

func newFakeScheduler() *fakeScheduler {
	return &fakeScheduler{
		schedules: make(map[string]string),
		fns:       make(map[string]func(context.Context) error),
	}
}

func (f *fakeScheduler) AddCron(name, expr string, fn func(context.Context) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.schedules[name]; exists {
		return fmt.Errorf("fake scheduler: duplicate %s", name)
	}
	f.schedules[name] = expr
	f.fns[name] = fn
	return nil
}

func (f *fakeScheduler) Remove(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.schedules, name)
	delete(f.fns, name)
}

func (f *fakeScheduler) Has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.schedules[name]
	return ok
}

func (f *fakeScheduler) Fire(ctx context.Context, name string) error {
	f.mu.Lock()
	fn := f.fns[name]
	f.mu.Unlock()
	if fn == nil {
		return fmt.Errorf("fake scheduler: %s not registered", name)
	}
	return fn(ctx)
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestManagerRetryBackoff(t *testing.T) {
	var attempts atomic.Int32
	var delays []time.Duration
	m := NewManager(WithSleeper(func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	}))
	err := m.Register(Spec{
		ID: "retry",
		Retry: Retry{
			Max:        2,
			Backoff:    10 * time.Millisecond,
			MaxBackoff: 15 * time.Millisecond,
		},
	}, func(context.Context) error {
		if attempts.Add(1) < 3 {
			return errors.New("transient")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := m.Run(context.Background(), "retry"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []time.Duration{10 * time.Millisecond, 15 * time.Millisecond}
	if len(delays) != len(want) {
		t.Fatalf("delays = %v, want %v", delays, want)
	}
	for i := range want {
		if delays[i] != want[i] {
			t.Fatalf("delays[%d] = %v, want %v", i, delays[i], want[i])
		}
	}
	st, _ := m.Status("retry")
	if st.State != StateSucceeded || st.Attempts != 3 || st.Runs != 1 || st.Failures != 0 {
		t.Fatalf("status = %+v", st)
	}
	history, _ := m.History("retry", 0)
	if len(history) != 1 || !history[0].Success || history[0].Attempts != 3 {
		t.Fatalf("history = %+v", history)
	}
}

func TestManagerRetryExhausted(t *testing.T) {
	sentinel := errors.New("always fail")
	m := NewManager(WithSleeper(func(context.Context, time.Duration) error { return nil }))
	if err := m.Register(Spec{
		ID:    "fail",
		Retry: Retry{Max: 2, Backoff: time.Millisecond},
	}, func(context.Context) error { return sentinel }); err != nil {
		t.Fatalf("Register: %v", err)
	}
	err := m.Run(context.Background(), "fail")
	if !errors.Is(err, sentinel) {
		t.Fatalf("Run = %v, want sentinel", err)
	}
	st, _ := m.Status("fail")
	if st.State != StateFailed || st.Attempts != 3 || st.Failures != 1 {
		t.Fatalf("status = %+v", st)
	}
	history, _ := m.History("fail", 0)
	if len(history) != 1 || history[0].Success || !strings.Contains(history[0].Error, "always fail") {
		t.Fatalf("history = %+v", history)
	}
}

func TestManagerCancelDuringBackoff(t *testing.T) {
	// #729：取消与重试退避路径使用 synctest 气泡，屏障驱动且无真实等待。
	synctest.Test(t, func(t *testing.T) {
		sleeperStarted := make(chan struct{}, 1)
		m := NewManager(WithSleeper(func(ctx context.Context, _ time.Duration) error {
			sleeperStarted <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}))
		if err := m.Register(Spec{
			ID:    "cancel",
			Retry: Retry{Max: 5, Backoff: time.Hour},
		}, func(context.Context) error {
			return errors.New("retry me")
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		t.Cleanup(func() { m.Cancel("cancel") })
		done := make(chan error, 1)
		go func() { done <- m.Run(context.Background(), "cancel") }()
		select {
		case <-sleeperStarted:
		case <-time.After(time.Second):
			t.Fatal("backoff sleep did not start")
		}
		if !m.Cancel("cancel") {
			t.Fatal("Cancel = false")
		}
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
		st, _ := m.Status("cancel")
		if st.State != StateCanceled || st.Running {
			t.Fatalf("status = %+v", st)
		}
		if err := m.Run(context.Background(), "cancel"); !errors.Is(err, ErrCanceled) {
			t.Fatalf("Run after cancel = %v", err)
		}
		if m.Cancel("cancel") {
			t.Fatal("second Cancel should be false")
		}
	})
}

// 修复 #382：Cancel 后旧 run 仍在不配合取消地执行时，重新注册同一 ID 不得
// 创建新条目并启动并发执行；必须拒绝直到旧 run 退出。
func TestReRegisterCanceledJobRejectsOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager()
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseJob()

		var current, maxRunning atomic.Int32
		track := func(block bool) Func {
			return func(context.Context) error {
				n := current.Add(1)
				for {
					p := maxRunning.Load()
					if n <= p || maxRunning.CompareAndSwap(p, n) {
						break
					}
				}
				if block {
					close(started)
					<-release
				}
				current.Add(-1)
				return nil
			}
		}

		if err := m.Register(Spec{ID: "reload"}, track(true)); err != nil {
			t.Fatalf("Register: %v", err)
		}
		firstDone := make(chan error, 1)
		go func() { firstDone <- m.Run(context.Background(), "reload") }()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("job did not start")
		}
		if !m.Cancel("reload") {
			t.Fatal("Cancel = false")
		}

		regErr := m.Register(Spec{ID: "reload"}, track(false))
		if regErr == nil {
			// 旧实现接受重注册；立即 Run 复现新条目与原 run 并发执行。
			_ = m.Run(context.Background(), "reload")
		}
		if got := maxRunning.Load(); got != 1 {
			releaseJob()
			<-firstDone
			t.Fatalf("maxRunning = %d, want 1 (re-Register err=%v)", got, regErr)
		}
		if !errors.Is(regErr, ErrOverlap) {
			releaseJob()
			<-firstDone
			t.Fatalf("Register while canceled run active = %v, want ErrOverlap", regErr)
		}
		if err := m.Run(context.Background(), "reload"); !errors.Is(err, ErrCanceled) {
			t.Fatalf("Run while canceled run active = %v, want ErrCanceled", err)
		}
		releaseJob()
		if err := <-firstDone; err != nil {
			t.Fatalf("first Run: %v", err)
		}
		if got := maxRunning.Load(); got != 1 {
			t.Fatalf("maxRunning = %d after old run, want 1", got)
		}

		// 旧 run 真正退出后，同一 ID 可以重新注册并正常执行。
		if err := m.Register(Spec{ID: "reload"}, track(false)); err != nil {
			t.Fatalf("Register after old run exit: %v", err)
		}
		if err := m.Run(context.Background(), "reload"); err != nil {
			t.Fatalf("Run after re-register: %v", err)
		}
		if got := maxRunning.Load(); got != 1 {
			t.Fatalf("maxRunning = %d after re-register run, want 1", got)
		}
		st, ok := m.Status("reload")
		if !ok || st.State != StateSucceeded || st.Runs != 1 || st.Running {
			t.Fatalf("status = %+v, ok=%v", st, ok)
		}
	})
}

func TestManagerChainSuccess(t *testing.T) {
	var order []string
	m := NewManager()
	if err := m.Register(Spec{ID: "a", Chain: []string{"b"}}, func(context.Context) error {
		order = append(order, "a")
		return nil
	}); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := m.Register(Spec{ID: "b", Chain: []string{"c"}}, func(context.Context) error {
		order = append(order, "b")
		return nil
	}); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	if err := m.Register(Spec{ID: "c"}, func(context.Context) error {
		order = append(order, "c")
		return nil
	}); err != nil {
		t.Fatalf("Register c: %v", err)
	}
	if err := m.Run(context.Background(), "a"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := strings.Join(order, ","); got != "a,b,c" {
		t.Fatalf("order = %s", got)
	}
	for _, id := range []string{"a", "b", "c"} {
		st, ok := m.Status(id)
		if !ok || st.State != StateSucceeded || st.Runs != 1 {
			t.Fatalf("%s status = %+v", id, st)
		}
	}
}

func TestManagerChainStopsOnFailure(t *testing.T) {
	sentinel := errors.New("b failed")
	var cCalled atomic.Bool
	m := NewManager()
	if err := m.Register(Spec{ID: "a", Chain: []string{"b", "c"}}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := m.Register(Spec{ID: "b"}, func(context.Context) error { return sentinel }); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	if err := m.Register(Spec{ID: "c"}, func(context.Context) error {
		cCalled.Store(true)
		return nil
	}); err != nil {
		t.Fatalf("Register c: %v", err)
	}
	err := m.Run(context.Background(), "a")
	if !errors.Is(err, sentinel) {
		t.Fatalf("Run = %v, want chain error", err)
	}
	if cCalled.Load() {
		t.Fatal("chain continued after failure")
	}
	a, _ := m.Status("a")
	if a.State != StateFailed || !strings.Contains(a.LastError, "chain b") {
		t.Fatalf("a status = %+v", a)
	}
	b, _ := m.Status("b")
	if b.State != StateFailed {
		t.Fatalf("b status = %+v", b)
	}
	c, _ := m.Status("c")
	if c.State != StatePending || c.Runs != 0 {
		t.Fatalf("c status = %+v", c)
	}
	history, _ := m.History("a", 0)
	if len(history) != 1 || history[0].Success || !strings.Contains(history[0].Error, "chain b") {
		t.Fatalf("a history = %+v", history)
	}
}

func TestManagerNoOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseNow)
		m := NewManager()
		if err := m.Register(Spec{ID: "slow"}, func(context.Context) error {
			started <- struct{}{}
			<-release
			return nil
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- m.Run(context.Background(), "slow") }()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("job did not start")
		}
		err := m.Run(context.Background(), "slow")
		if !errors.Is(err, ErrOverlap) {
			t.Fatalf("second Run = %v, want ErrOverlap", err)
		}
		st, _ := m.Status("slow")
		if !st.Running || st.Skips != 1 {
			t.Fatalf("status = %+v", st)
		}
		history, _ := m.History("slow", 0)
		if len(history) != 1 || !history[0].Skipped {
			t.Fatalf("history = %+v", history)
		}
		releaseNow()
		if err := <-done; err != nil {
			t.Fatalf("first Run: %v", err)
		}
		synctest.Wait()
		st, _ = m.Status("slow")
		if st.Running || st.Runs != 1 {
			t.Fatalf("status after run = %+v, want not running with 1 run", st)
		}
		history, _ = m.History("slow", 0)
		if len(history) != 2 || !history[0].Skipped || !history[1].Success {
			t.Fatalf("history = %+v", history)
		}
	})
}

func TestManagerCancelRemovesSchedule(t *testing.T) {
	fake := newFakeScheduler()
	m := NewManager(WithScheduler(fake))
	if err := m.Register(Spec{ID: "sched", Schedule: "* * * * *"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !fake.Has("jobs/sched") {
		t.Fatal("cron schedule was not registered")
	}
	if !m.Cancel("sched") {
		t.Fatal("Cancel = false")
	}
	if fake.Has("jobs/sched") {
		t.Fatal("cron schedule was not removed")
	}
	if err := m.Run(context.Background(), "sched"); !errors.Is(err, ErrCanceled) {
		t.Fatalf("Run after cancel = %v", err)
	}
	st, _ := m.Status("sched")
	if st.State != StateCanceled {
		t.Fatalf("status = %+v", st)
	}
	if m.Cancel("sched") {
		t.Fatal("second Cancel should be false")
	}
}

func TestManagerStartRegistersCron(t *testing.T) {
	fake := newFakeScheduler()
	var runs atomic.Int32
	m := NewManager(WithScheduler(fake))
	if err := m.Register(Spec{ID: "a", Schedule: "*/5 * * * *"}, func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !fake.Has("jobs/a") {
		t.Fatal("schedule a missing")
	}
	if err := m.Register(Spec{ID: "b", Schedule: "0 0 * * *"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register after Start: %v", err)
	}
	if !fake.Has("jobs/b") {
		t.Fatal("schedule b missing")
	}
	if err := fake.Fire(context.Background(), "jobs/a"); err != nil {
		t.Fatalf("Fire: %v", err)
	}
	if runs.Load() != 1 {
		t.Fatalf("runs = %d", runs.Load())
	}
	st, _ := m.Status("a")
	if st.Runs != 1 || st.State != StateSucceeded {
		t.Fatalf("status = %+v", st)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if fake.Has("jobs/a") || fake.Has("jobs/b") {
		t.Fatal("schedules not removed on Stop")
	}
}

func TestManagerStartRollsBackOnSchedulerError(t *testing.T) {
	fake := newFakeScheduler()
	reject := &rejectScheduler{fakeScheduler: fake, reject: "jobs/b"}
	m := NewManager(WithScheduler(reject))
	if err := m.Register(Spec{ID: "a", Schedule: "* * * * *"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := m.Register(Spec{ID: "b", Schedule: "*/5 * * * *"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	if err := m.Start(); err == nil {
		t.Fatal("Start should fail when the scheduler rejects a job")
	}
	if fake.Has("jobs/a") || fake.Has("jobs/b") {
		t.Fatalf("partial schedules left behind: %v", fake.schedules)
	}
	if !m.Cancel("b") {
		t.Fatal("Cancel b = false")
	}
	if err := m.Start(); err != nil {
		t.Fatalf("Start after cancel: %v", err)
	}
	if !fake.Has("jobs/a") {
		t.Fatal("schedule a missing after retry")
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

type rejectScheduler struct {
	*fakeScheduler
	reject string
}

func (r *rejectScheduler) AddCron(name, expr string, fn func(context.Context) error) error {
	if name == r.reject {
		return fmt.Errorf("rejecting schedule %s", name)
	}
	return r.fakeScheduler.AddCron(name, expr, fn)
}

func TestManagerScheduleRequiresScheduler(t *testing.T) {
	m := NewManager()
	if err := m.Register(Spec{ID: "sched", Schedule: "* * * * *"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := m.Start(); err == nil {
		t.Fatal("Start should fail without a scheduler")
	}
}

func TestManagerHistoryRing(t *testing.T) {
	m := NewManager(WithHistoryLimit(3))
	if err := m.Register(Spec{ID: "ring"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register: %v", err)
	}
	for i := range 5 {
		if err := m.Run(context.Background(), "ring"); err != nil {
			t.Fatalf("Run %d: %v", i, err)
		}
	}
	history, ok := m.History("ring", 0)
	if !ok || len(history) != 3 {
		t.Fatalf("history = %d, ok=%v", len(history), ok)
	}
	if history[0].Run != 3 || history[2].Run != 5 {
		t.Fatalf("history run ids = %d..%d", history[0].Run, history[2].Run)
	}
	lastTwo, _ := m.History("ring", 2)
	if len(lastTwo) != 2 || lastTwo[1].Run != 5 {
		t.Fatalf("lastTwo = %+v", lastTwo)
	}
}

func TestManagerStatusAndList(t *testing.T) {
	m := NewManager()
	if err := m.Register(Spec{ID: "a"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := m.Register(Spec{ID: "b"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	if err := m.Run(context.Background(), "a"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	st, ok := m.Status("a")
	if !ok || st.Runs != 1 || !st.HasRun || !st.LastSuccess || st.State != StateSucceeded {
		t.Fatalf("status a = %+v", st)
	}
	list := m.List()
	if len(list) != 2 || list[0].ID != "a" || list[1].ID != "b" {
		t.Fatalf("list = %+v", list)
	}
	if _, ok := m.Status("missing"); ok {
		t.Fatal("missing status should be false")
	}
	if _, ok := m.History("missing", 0); ok {
		t.Fatal("missing history should be false")
	}
	if err := m.Run(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing Run = %v", err)
	}
}

func TestManagerInvalidSpecs(t *testing.T) {
	m := NewManager()
	fn := func(context.Context) error { return nil }
	cases := []Spec{
		{ID: ""},
		{ID: "with space"},
		{ID: "negative-timeout", Timeout: -time.Second},
		{ID: "negative-retry", Retry: Retry{Max: -1}},
		{ID: "negative-backoff", Retry: Retry{Backoff: -time.Second}},
		{ID: "negative-max", Retry: Retry{MaxBackoff: -time.Second}},
		{ID: "self", Chain: []string{"self"}},
		{ID: "bad-cron", Schedule: "not a cron"},
		{ID: "never", Schedule: "0 0 31 2 *"},
	}
	for _, spec := range cases {
		if err := m.Register(spec, fn); err == nil {
			t.Fatalf("Register(%+v) should fail", spec)
		}
	}
	if err := m.Register(Spec{ID: "nil-fn"}, nil); err == nil {
		t.Fatal("nil fn should fail")
	}
	if err := m.Register(Spec{ID: "dup"}, fn); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := m.Register(Spec{ID: "dup"}, fn); !errors.Is(err, ErrAlreadyRegistered) {
		t.Fatalf("duplicate = %v", err)
	}
}

func TestManagerTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager()
		if err := m.Register(Spec{ID: "timeout", Timeout: 20 * time.Millisecond}, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		runDone := make(chan error, 1)
		go func() { runDone <- m.Run(context.Background(), "timeout") }()
		var err error
		select {
		case err = <-runDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not respect timeout (deadlock guard)")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run = %v, want deadline exceeded", err)
		}
		st, _ := m.Status("timeout")
		if st.State != StateFailed || st.Attempts != 1 {
			t.Fatalf("status = %+v", st)
		}
	})
}

func TestManagerChainCycle(t *testing.T) {
	m := NewManager()
	if err := m.Register(Spec{ID: "a", Chain: []string{"b"}}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := m.Register(Spec{ID: "b", Chain: []string{"a"}}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	err := m.Run(context.Background(), "a")
	if !errors.Is(err, ErrChainCycle) {
		t.Fatalf("Run = %v, want ErrChainCycle", err)
	}
	for _, id := range []string{"a", "b"} {
		st, _ := m.Status(id)
		if st.State != StateFailed {
			t.Fatalf("%s status = %+v", id, st)
		}
	}
}

func TestManagerPanicRecovered(t *testing.T) {
	m := NewManager()
	if err := m.Register(Spec{ID: "panic"}, func(context.Context) error {
		panic("kaboom")
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	err := m.Run(context.Background(), "panic")
	if err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("Run = %v", err)
	}
	st, _ := m.Status("panic")
	if st.State != StateFailed {
		t.Fatalf("status = %+v", st)
	}
}

func TestManagerStopCancelsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager()
		started := make(chan struct{})
		if err := m.Register(Spec{ID: "block"}, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		t.Cleanup(func() { _ = m.Stop(context.Background()) })
		done := make(chan error, 1)
		go func() { done <- m.Run(context.Background(), "block") }()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("job did not start")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := m.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
		if err := m.Run(context.Background(), "block"); !errors.Is(err, ErrStopped) {
			t.Fatalf("Run after Stop = %v", err)
		}
	})
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func TestManagerCronThroughSchedulerHonorsGate(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)}
	var allowed atomic.Bool
	sched := scheduler.New(scheduler.WithClock(clock.Now), scheduler.WithShouldRun(func() bool {
		return allowed.Load()
	}))
	m := NewManager(WithScheduler(sched), WithClock(clock.Now))
	if err := m.Register(Spec{ID: "cron", Schedule: "* * * * *"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := m.Start(); err != nil {
		t.Fatalf("Manager.Start: %v", err)
	}
	if err := sched.Start(); err != nil {
		t.Fatalf("Scheduler.Start: %v", err)
	}
	defer func() {
		_ = sched.Stop(context.Background())
		_ = m.Stop(context.Background())
	}()

	clock.Set(time.Date(2026, 1, 1, 0, 5, 30, 0, time.UTC))
	waitFor(t, 3*time.Second, func() bool {
		next, ok := sched.Next("jobs/cron")
		return ok && next.Equal(time.Date(2026, 1, 1, 0, 6, 0, 0, time.UTC))
	})
	if st, _ := m.Status("cron"); st.Runs != 0 {
		t.Fatalf("cron ran while lease gate was closed: %+v", st)
	}
	allowed.Store(true)
	clock.Set(time.Date(2026, 1, 1, 0, 6, 1, 0, time.UTC))
	waitFor(t, 3*time.Second, func() bool {
		st, _ := m.Status("cron")
		return st.Runs == 1 && st.State == StateSucceeded
	})
}
