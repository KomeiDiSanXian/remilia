package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func at(hour, minute, second int) time.Time {
	return time.Date(2026, 1, 1, hour, minute, second, 0, time.UTC)
}

func TestAddCronRunsOncePerMinute(t *testing.T) {
	clock := newFakeClock(at(0, 0, 30))
	driver := newTickDriver()
	var runs atomic.Int32
	s := New(append([]Option{WithClock(clock.Now)}, driver.options()...)...)
	if err := s.AddCron("minute", "* * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("AddCron: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer stopScheduler(t, s)

	driver.tick(t)
	if runs.Load() != 0 {
		t.Fatalf("cron ran before its first tick: %d", runs.Load())
	}

	clock.Set(at(0, 1, 5))
	driver.tick(t)
	s.jobsWG.Wait()
	if runs.Load() != 1 {
		t.Fatalf("cron runs after first tick = %d, want 1", runs.Load())
	}

	clock.Set(at(0, 1, 50))
	driver.tick(t)
	s.jobsWG.Wait()
	if runs.Load() != 1 {
		t.Fatalf("cron ran more than once in the same minute: %d", runs.Load())
	}

	clock.Set(at(0, 2, 1))
	driver.tick(t)
	s.jobsWG.Wait()

	st, ok := s.Status("minute")
	if !ok {
		t.Fatal("status missing")
	}
	if st.Kind != "cron" || st.Schedule != "* * * * *" {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.Runs != 2 || st.Failures != 0 {
		t.Fatalf("runs=%d failures=%d", st.Runs, st.Failures)
	}
	history, ok := s.History("minute", 0)
	if !ok || len(history) != 2 {
		t.Fatalf("history = %d, ok=%v", len(history), ok)
	}
}

func TestCronGateDoesNotReplayMissedTicks(t *testing.T) {
	clock := newFakeClock(at(0, 0, 30))
	driver := newTickDriver()
	var allowed atomic.Bool
	var runs atomic.Int32
	s := New(append([]Option{
		WithClock(clock.Now),
		WithShouldRun(func() bool { return allowed.Load() }),
	}, driver.options()...)...)
	if err := s.AddCron("gated", "* * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("AddCron: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer stopScheduler(t, s)

	clock.Set(at(0, 5, 30))
	wantNext := at(0, 6, 0)
	driver.tick(t)
	next, ok := s.Next("gated")
	if !ok || !next.Equal(wantNext) {
		t.Fatalf("next = %s, ok=%v; want %s", next, ok, wantNext)
	}
	if runs.Load() != 0 {
		t.Fatalf("gated cron ran %d times", runs.Load())
	}
	st, _ := s.Status("gated")
	if st.Skips == 0 {
		t.Fatal("missed cron tick was not recorded as skipped")
	}

	allowed.Store(true)
	driver.tick(t)
	s.jobsWG.Wait()
	if runs.Load() != 0 {
		t.Fatalf("missed cron tick was replayed after gate opened: %d", runs.Load())
	}

	clock.Set(at(0, 6, 1))
	driver.tick(t)
	s.jobsWG.Wait()
	if runs.Load() != 1 {
		t.Fatalf("cron after next tick = %d, want 1", runs.Load())
	}
}

func TestCronStartDropsExpiredTick(t *testing.T) {
	clock := newFakeClock(at(0, 0, 30))
	driver := newTickDriver()
	var runs atomic.Int32
	s := New(append([]Option{WithClock(clock.Now)}, driver.options()...)...)
	if err := s.AddCron("later", "* * * * *", func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("AddCron: %v", err)
	}
	clock.Set(at(0, 3, 10))
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer stopScheduler(t, s)

	next, ok := s.Next("later")
	if !ok || !next.Equal(at(0, 4, 0)) {
		t.Fatalf("next = %s, ok=%v", next, ok)
	}
	driver.tick(t)
	s.jobsWG.Wait()
	if runs.Load() != 0 {
		t.Fatalf("expired cron tick was replayed: %d", runs.Load())
	}
}

func TestCronOverlapIsSkipped(t *testing.T) {
	clock := newFakeClock(at(0, 0, 30))
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var current, peak atomic.Int32
	s := New(WithClock(clock.Now))
	if err := s.AddCron("slow", "* * * * *", func(context.Context) error {
		n := current.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		started <- struct{}{}
		<-release
		current.Add(-1)
		return nil
	}); err != nil {
		t.Fatalf("AddCron: %v", err)
	}

	clock.Set(at(0, 1, 0))
	s.runDue(context.Background())
	waitLoopDeadlock(t, started, "cron job start")
	for range 3 {
		s.runDue(context.Background())
	}
	st, _ := s.Status("slow")
	if !st.Running || st.Skips != 1 {
		t.Fatalf("running=%v skips=%d", st.Running, st.Skips)
	}
	close(release)
	s.jobsWG.Wait()
	if st, _ := s.Status("slow"); st.Running || st.Runs != 1 {
		t.Fatalf("status after finish = %+v", st)
	}
	if peak.Load() != 1 {
		t.Fatalf("peak concurrency = %d", peak.Load())
	}
	history, _ := s.History("slow", 0)
	if len(history) != 2 || !history[0].Skipped || !history[1].Success {
		t.Fatalf("unexpected history: %+v", history)
	}
}

func TestRunNowRespectsOverlap(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	s := New()
	if err := s.Every("manual", time.Hour, func(context.Context) error {
		started <- struct{}{}
		<-release
		return nil
	}); err != nil {
		t.Fatalf("Every: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.RunNow(context.Background(), "manual") }()
	waitLoopDeadlock(t, started, "job start")
	if err := s.RunNow(context.Background(), "manual"); !errors.Is(err, ErrJobRunning) {
		t.Fatalf("second RunNow = %v, want ErrJobRunning", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first RunNow: %v", err)
	}
	st, _ := s.Status("manual")
	if st.Runs != 1 || st.Skips != 1 {
		t.Fatalf("runs=%d skips=%d", st.Runs, st.Skips)
	}
	history, _ := s.History("manual", 0)
	if len(history) != 2 {
		t.Fatalf("history = %+v", history)
	}
}

func TestSchedulerStatusAndHistory(t *testing.T) {
	sentinel := errors.New("boom")
	clock := newFakeClock(at(0, 0, 0))
	driver := newTickDriver()
	s := New(append([]Option{WithClock(clock.Now)}, driver.options()...)...)
	if err := s.Every("flaky", 10*time.Millisecond, func(context.Context) error {
		return sentinel
	}); err != nil {
		t.Fatalf("Every: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer stopScheduler(t, s)

	for i := 1; i <= 2; i++ {
		clock.Set(at(0, 0, 0).Add(time.Duration(i) * 10 * time.Millisecond))
		driver.tick(t)
		s.jobsWG.Wait()
	}
	st, _ := s.Status("flaky")
	if st.Runs < 2 || st.Failures < 2 || st.LastError != sentinel.Error() || st.LastSuccess {
		t.Fatalf("unexpected status: %+v", st)
	}
	history, ok := s.History("flaky", 0)
	if !ok || len(history) == 0 {
		t.Fatalf("history missing: %v", ok)
	}
	if history[len(history)-1].Error != sentinel.Error() {
		t.Fatalf("last history = %+v", history[len(history)-1])
	}
	all := s.Statuses()
	if len(all) != 1 || all[0].Name != "flaky" {
		t.Fatalf("statuses = %+v", all)
	}
}

func TestSchedulerRecoversPanic(t *testing.T) {
	clock := newFakeClock(at(0, 0, 0))
	driver := newTickDriver()
	s := New(append([]Option{WithClock(clock.Now)}, driver.options()...)...)
	if err := s.Every("panic", 10*time.Millisecond, func(context.Context) error {
		panic("kaboom")
	}); err != nil {
		t.Fatalf("Every: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer stopScheduler(t, s)

	clock.Set(at(0, 0, 0).Add(10 * time.Millisecond))
	driver.tick(t)
	s.jobsWG.Wait()
	st, _ := s.Status("panic")
	if st.Failures < 1 || st.Running {
		t.Fatalf("status after panic = %+v", st)
	}
	if !strings.Contains(st.LastError, "panic") {
		t.Fatalf("last error = %q", st.LastError)
	}
}

func TestSchedulerStatusAfterRemove(t *testing.T) {
	s := New()
	if err := s.Every("removed", time.Hour, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Every: %v", err)
	}
	if err := s.RunNow(context.Background(), "removed"); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	s.Remove("removed")
	st, ok := s.Status("removed")
	if !ok || !st.Removed || !st.Canceled || st.Runs != 1 {
		t.Fatalf("status = %+v, ok=%v", st, ok)
	}
	if _, ok := s.Next("removed"); ok {
		t.Fatal("removed job should not expose next time")
	}
	if err := s.RunNow(context.Background(), "removed"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("RunNow after remove = %v", err)
	}
	history, ok := s.History("removed", 0)
	if !ok || len(history) != 1 {
		t.Fatalf("history = %d, ok=%v", len(history), ok)
	}
	if got := s.Statuses(); len(got) != 0 {
		t.Fatalf("statuses = %+v", got)
	}
}

func TestAfterStatusRetainedAfterCompletion(t *testing.T) {
	clock := newFakeClock(at(0, 0, 0))
	driver := newTickDriver()
	s := New(append([]Option{WithClock(clock.Now)}, driver.options()...)...)
	if err := s.After("once", 10*time.Millisecond, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("After: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer stopScheduler(t, s)

	clock.Set(at(0, 0, 0).Add(10 * time.Millisecond))
	driver.tick(t)
	s.jobsWG.Wait()
	st, ok := s.Status("once")
	if !ok || !st.Removed || st.Runs != 1 {
		t.Fatalf("status after completion = %+v, ok=%v", st, ok)
	}
	if st.Canceled {
		t.Fatalf("completed one-shot marked canceled: %+v", st)
	}
	history, ok := s.History("once", 0)
	if !ok || len(history) != 1 || !history[0].Success {
		t.Fatalf("history = %+v, ok=%v", history, ok)
	}
	s.Remove("once")
	st, _ = s.Status("once")
	if st.Canceled {
		t.Fatalf("removing a completed one-shot marked it canceled: %+v", st)
	}
}

func TestRunNowDoesNotShiftSchedule(t *testing.T) {
	clock := newFakeClock(at(0, 0, 0))
	s := New(WithClock(clock.Now))
	fn := func(context.Context) error { return nil }
	if err := s.Every("hourly", time.Hour, fn); err != nil {
		t.Fatalf("Every: %v", err)
	}
	if err := s.After("once", time.Hour, fn); err != nil {
		t.Fatalf("After: %v", err)
	}
	clock.Set(at(0, 30, 0))
	for _, name := range []string{"hourly", "once"} {
		if err := s.RunNow(context.Background(), name); err != nil {
			t.Fatalf("RunNow %s: %v", name, err)
		}
	}
	for _, name := range []string{"hourly", "once"} {
		next, ok := s.Next(name)
		if !ok || !next.Equal(at(1, 0, 0)) {
			t.Fatalf("%s next = %s, ok=%v", name, next, ok)
		}
	}
	if got := s.Jobs(); len(got) != 2 {
		t.Fatalf("manual run removed a job: %v", got)
	}
}

func TestSchedulerHistoryLimit(t *testing.T) {
	s := New(WithHistoryLimit(2))
	if err := s.Every("limited", time.Hour, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Every: %v", err)
	}
	for range 3 {
		if err := s.RunNow(context.Background(), "limited"); err != nil {
			t.Fatalf("RunNow: %v", err)
		}
	}
	history, ok := s.History("limited", 0)
	if !ok || len(history) != 2 {
		t.Fatalf("history = %d, ok=%v", len(history), ok)
	}
}

func TestAddCronValidationAndDuplicate(t *testing.T) {
	s := New(WithClock(func() time.Time { return at(0, 0, 30) }))
	fn := func(context.Context) error { return nil }
	if err := s.AddCron("bad", "* * * *", fn); err == nil {
		t.Fatal("invalid cron should fail")
	}
	if err := s.AddCron("never", "0 0 31 2 *", fn); err == nil {
		t.Fatal("never-firing cron should fail")
	}
	if err := s.AddCron("", "* * * * *", fn); err == nil {
		t.Fatal("empty name should fail")
	}
	if err := s.AddCron("nil", "* * * * *", nil); err == nil {
		t.Fatal("nil fn should fail")
	}
	if err := s.AddCron("dup", "* * * * *", fn); err != nil {
		t.Fatalf("AddCron: %v", err)
	}
	if err := s.AddCron("dup", "*/2 * * * *", fn); err == nil {
		t.Fatal("duplicate cron should fail")
	}
	if got := s.Names(); len(got) != 1 || got[0] != "dup" {
		t.Fatalf("names = %v", got)
	}
}
