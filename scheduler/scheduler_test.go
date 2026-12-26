package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// manualTickerSource 是可控 ticker 源，仅用于测试 Start 循环。
type manualTickerSource struct {
	ticks   chan time.Time
	stopped chan struct{}
	once    sync.Once
}

func newManualTickerSource() *manualTickerSource {
	return &manualTickerSource{
		ticks:   make(chan time.Time, 64),
		stopped: make(chan struct{}),
	}
}

func (m *manualTickerSource) source(time.Duration) (<-chan time.Time, func()) {
	return m.ticks, func() {
		m.once.Do(func() { close(m.stopped) })
	}
}

func (m *manualTickerSource) Tick() {
	m.ticks <- time.Time{}
}

func (m *manualTickerSource) Stopped() <-chan struct{} {
	return m.stopped
}

// tickDriver 将手动 ticker 与 runDue 完成屏障绑定，避免测试依赖真实时间。
type tickDriver struct {
	ticker    *manualTickerSource
	processed chan struct{}
}

func newTickDriver() *tickDriver {
	return &tickDriver{
		ticker:    newManualTickerSource(),
		processed: make(chan struct{}, 64),
	}
}

func (d *tickDriver) options() []Option {
	return []Option{
		withTickSource(d.ticker.source),
		withAfterTick(func() {
			d.processed <- struct{}{}
		}),
	}
}

func (d *tickDriver) tick(t *testing.T) {
	t.Helper()
	d.ticker.Tick()
	select {
	case <-d.processed:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduler loop did not process tick (deadlock guard)")
	}
}

func stopScheduler(t *testing.T, s *Scheduler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func waitLoopDeadlock(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not finish (deadlock guard)", what)
	}
}

func TestEveryRunsRepeatedly(t *testing.T) {
	// #729：手动 ticker 驱动调度循环与死锁守卫在 synctest 气泡内确定性验证。
	synctest.Test(t, func(t *testing.T) {
		clock := newFakeClock(at(0, 0, 0))
		driver := newTickDriver()
		var n atomic.Int32
		ran := make(chan struct{}, 8)
		s := New(append([]Option{WithClock(clock.Now)}, driver.options()...)...)
		if err := s.Every("tick", 20*time.Millisecond, func(context.Context) error {
			n.Add(1)
			ran <- struct{}{}
			return nil
		}); err != nil {
			t.Fatalf("Every: %v", err)
		}
		if err := s.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer stopScheduler(t, s)

		for i := range 3 {
			clock.Set(at(0, 0, 0).Add(time.Duration(i+1) * 20 * time.Millisecond))
			driver.tick(t)
			waitLoopDeadlock(t, ran, "job run")
			s.jobsWG.Wait()
		}
		if got := n.Load(); got != 3 {
			t.Fatalf("runs = %d, want 3", got)
		}
		stopScheduler(t, s)
		waitLoopDeadlock(t, driver.ticker.Stopped(), "ticker stop")
		if got := n.Load(); got != 3 {
			t.Fatalf("job kept running after Stop: runs = %d", got)
		}
	})
}

func TestAfterRunsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newFakeClock(at(0, 0, 0))
		driver := newTickDriver()
		var n atomic.Int32
		ran := make(chan struct{}, 2)
		s := New(append([]Option{WithClock(clock.Now)}, driver.options()...)...)
		if err := s.After("once", 10*time.Millisecond, func(context.Context) error {
			n.Add(1)
			ran <- struct{}{}
			return nil
		}); err != nil {
			t.Fatalf("After: %v", err)
		}
		if err := s.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer stopScheduler(t, s)

		clock.Set(at(0, 0, 0).Add(10 * time.Millisecond))
		driver.tick(t)
		waitLoopDeadlock(t, ran, "once job")
		s.jobsWG.Wait()
		st, ok := s.Status("once")
		if !ok || st.Runs != 1 || !st.Removed {
			t.Fatalf("once status = %+v, ok=%v", st, ok)
		}

		clock.Set(at(0, 0, 0).Add(20 * time.Millisecond))
		driver.tick(t)
		s.jobsWG.Wait()
		if n.Load() != 1 {
			t.Fatalf("once job ran %d times", n.Load())
		}
	})
}

func TestShouldRunGatesJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newFakeClock(at(0, 0, 0))
		driver := newTickDriver()
		var n atomic.Int32
		var allowed atomic.Bool
		ran := make(chan struct{}, 2)
		s := New(append([]Option{
			WithClock(clock.Now),
			WithShouldRun(func() bool { return allowed.Load() }),
		}, driver.options()...)...)
		if err := s.Every("gated", 10*time.Millisecond, func(context.Context) error {
			n.Add(1)
			ran <- struct{}{}
			return nil
		}); err != nil {
			t.Fatalf("Every: %v", err)
		}
		if err := s.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer stopScheduler(t, s)

		clock.Set(at(0, 0, 0).Add(10 * time.Millisecond))
		driver.tick(t)
		if n.Load() != 0 {
			t.Fatalf("gated job ran %d times", n.Load())
		}
		allowed.Store(true)
		driver.tick(t)
		waitLoopDeadlock(t, ran, "gated job after gate opened")
		s.jobsWG.Wait()
		if n.Load() != 1 {
			t.Fatalf("gated job runs after open = %d, want 1", n.Load())
		}
	})
}

func TestDuplicateAndInvalidJobs(t *testing.T) {
	s := New()
	fn := func(context.Context) error { return nil }
	if err := s.Every("x", time.Second, fn); err != nil {
		t.Fatalf("Every: %v", err)
	}
	if err := s.Every("x", time.Second, fn); err == nil {
		t.Fatal("duplicate job should fail")
	}
	if err := s.Every("", time.Second, fn); err == nil {
		t.Fatal("empty name should fail")
	}
	if err := s.Every("y", 0, fn); err == nil {
		t.Fatal("zero interval should fail")
	}
	if err := s.Every("z", time.Second, nil); err == nil {
		t.Fatal("nil fn should fail")
	}
}

// 修复 #365：移除/完成的任务按上限回收，s.jobs 与保存的历史数量有界。
func TestSchedulerPrunesRemovedJobs(t *testing.T) {
	const historyLimit = 2
	cycles := maxRetainedRemovedJobs*3 + 5
	s := New(WithHistoryLimit(historyLimit))
	for i := range cycles {
		name := fmt.Sprintf("cycle-%03d", i)
		if err := s.Every(name, time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Every %s: %v", name, err)
		}
		for range historyLimit + 1 {
			if err := s.RunNow(context.Background(), name); err != nil {
				t.Fatalf("RunNow %s: %v", name, err)
			}
		}
		s.Remove(name)
	}
	assertBounded := func(t *testing.T, s *Scheduler, wantMax int) {
		t.Helper()
		s.mu.Lock()
		total := len(s.jobs)
		removed := 0
		historyTotal := 0
		maxHistory := 0
		for _, j := range s.jobs {
			if j.removed {
				removed++
			}
			historyTotal += len(j.history)
			if len(j.history) > maxHistory {
				maxHistory = len(j.history)
			}
		}
		s.mu.Unlock()
		if total > wantMax {
			t.Fatalf("len(jobs) = %d, want <= %d", total, wantMax)
		}
		if removed > wantMax {
			t.Fatalf("removed jobs = %d, want <= %d", removed, wantMax)
		}
		if maxHistory > historyLimit {
			t.Fatalf("max job history = %d, want <= %d", maxHistory, historyLimit)
		}
		if historyTotal > wantMax*historyLimit {
			t.Fatalf("total retained history = %d, want <= %d", historyTotal, wantMax*historyLimit)
		}
	}

	assertBounded(t, s, maxRetainedRemovedJobs)
	latest := fmt.Sprintf("cycle-%03d", cycles-1)
	if st, ok := s.Status(latest); !ok || !st.Removed || !st.Canceled {
		t.Fatalf("latest removed status = %+v, ok=%v", st, ok)
	}
	history, ok := s.History(latest, 0)
	if !ok || len(history) != historyLimit || !history[historyLimit-1].Success {
		t.Fatalf("latest removed history = %+v, ok=%v", history, ok)
	}
	if _, ok := s.Status("cycle-000"); ok {
		t.Fatal("oldest removed job was not reclaimed")
	}
	if got := s.Statuses(); len(got) != 0 {
		t.Fatalf("Statuses returned removed jobs: %+v", got)
	}
	if err := s.RunNow(context.Background(), latest); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("RunNow after remove = %v, want ErrJobNotFound", err)
	}

	prefixTotal := maxRetainedRemovedJobs + 4
	for i := range prefixTotal {
		name := fmt.Sprintf("plugin/%02d", i)
		if err := s.Every(name, time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Every %s: %v", name, err)
		}
	}
	s.RemoveByPrefix("plugin/")
	if got := s.Jobs(); len(got) != 0 {
		t.Fatalf("Jobs after RemoveByPrefix = %v", got)
	}
	if got := s.Statuses(); len(got) != 0 {
		t.Fatalf("Statuses after RemoveByPrefix = %+v", got)
	}
	if err := s.RunNow(context.Background(), "plugin/00"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("RunNow after RemoveByPrefix = %v, want ErrJobNotFound", err)
	}
	for i := range maxRetainedRemovedJobs + 4 {
		name := fmt.Sprintf("after-prefix-%02d", i)
		if err := s.Every(name, time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Every %s: %v", name, err)
		}
		s.Remove(name)
	}
	assertBounded(t, s, maxRetainedRemovedJobs)
	if _, ok := s.Status("plugin/00"); ok {
		t.Fatal("prefix-removed job was not reclaimed")
	}

	clock := newFakeClock(at(0, 0, 0))
	once := New(WithClock(clock.Now), WithHistoryLimit(historyLimit))
	if err := once.After("once", time.Second, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("After: %v", err)
	}
	clock.Set(at(0, 0, 5))
	once.runDue(context.Background())
	once.jobsWG.Wait()
	st, ok := once.Status("once")
	if !ok || st.Canceled || !st.Removed || st.Runs != 1 {
		t.Fatalf("completed one-shot status = %+v, ok=%v", st, ok)
	}
	onceHistory, ok := once.History("once", 0)
	if !ok || len(onceHistory) != 1 || !onceHistory[0].Success {
		t.Fatalf("completed one-shot history = %+v, ok=%v", onceHistory, ok)
	}
	for i := range maxRetainedRemovedJobs + 4 {
		name := fmt.Sprintf("once-cycle-%02d", i)
		if err := once.Every(name, time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Every %s: %v", name, err)
		}
		once.Remove(name)
	}
	assertBounded(t, once, maxRetainedRemovedJobs)
	if _, ok := once.Status("once"); ok {
		t.Fatal("completed one-shot was not reclaimed after exceeding bound")
	}

	t.Run("remove running during finish", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		rs := New(WithHistoryLimit(historyLimit))
		if err := rs.Every("running", time.Hour, func(context.Context) error {
			close(started)
			<-release
			return nil
		}); err != nil {
			t.Fatalf("Every: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- rs.RunNow(context.Background(), "running") }()
		waitLoopDeadlock(t, started, "job start")
		rs.Remove("running")
		for i := range maxRetainedRemovedJobs + 4 {
			name := fmt.Sprintf("while-running-%02d", i)
			if err := rs.Every(name, time.Hour, func(context.Context) error { return nil }); err != nil {
				t.Fatalf("Every %s: %v", name, err)
			}
			rs.Remove(name)
		}
		if st, ok := rs.Status("running"); !ok || !st.Running || !st.Removed {
			t.Fatalf("running removed job status = %+v, ok=%v", st, ok)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("RunNow: %v", err)
		}
		rs.mu.Lock()
		runningEntries := 0
		for _, j := range rs.jobs {
			if j.name == "running" {
				runningEntries++
			}
		}
		total := len(rs.jobs)
		rs.mu.Unlock()
		if runningEntries > 1 {
			t.Fatalf("removed running job re-added: %d entries", runningEntries)
		}
		if total > maxRetainedRemovedJobs {
			t.Fatalf("len(jobs) after running finish = %d, want <= %d", total, maxRetainedRemovedJobs)
		}
		if got := rs.Jobs(); len(got) != 0 {
			t.Fatalf("Jobs after finish = %v", got)
		}
		if err := rs.RunNow(context.Background(), "running"); !errors.Is(err, ErrJobNotFound) {
			t.Fatalf("RunNow after running finish = %v, want ErrJobNotFound", err)
		}
	})
}

func TestRunNow(t *testing.T) {
	var n atomic.Int32
	s := New()
	if err := s.Every("manual", time.Hour, func(context.Context) error {
		n.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("Every: %v", err)
	}
	if err := s.RunNow(context.Background(), "manual"); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	if n.Load() != 1 {
		t.Fatalf("runs = %d", n.Load())
	}
	if err := s.RunNow(context.Background(), "missing"); err == nil {
		t.Fatal("missing job should fail")
	}
}
