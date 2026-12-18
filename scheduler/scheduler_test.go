package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestEveryRunsRepeatedly(t *testing.T) {
	var n atomic.Int32
	s := New()
	if err := s.Every("tick", 20*time.Millisecond, func(context.Context) error {
		n.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("Every: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, 500*time.Millisecond, func() bool { return n.Load() >= 3 })
	if err := s.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped := n.Load()
	time.Sleep(60 * time.Millisecond)
	if n.Load() != stopped {
		t.Fatal("job kept running after Stop")
	}
}

func TestAfterRunsOnce(t *testing.T) {
	var n atomic.Int32
	s := New()
	if err := s.After("once", 10*time.Millisecond, func(context.Context) error {
		n.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("After: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, 500*time.Millisecond, func() bool { return n.Load() == 1 })
	time.Sleep(80 * time.Millisecond)
	if n.Load() != 1 {
		t.Fatalf("once job ran %d times", n.Load())
	}
	_ = s.Stop(context.Background())
}

func TestShouldRunGatesJobs(t *testing.T) {
	var n atomic.Int32
	var allowed atomic.Bool
	s := New(WithShouldRun(func() bool { return allowed.Load() }))
	if err := s.Every("gated", 10*time.Millisecond, func(context.Context) error {
		n.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("Every: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatalf("gated job ran %d times", n.Load())
	}
	allowed.Store(true)
	waitFor(t, 500*time.Millisecond, func() bool { return n.Load() > 0 })
	_ = s.Stop(context.Background())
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

// 修复 #365：移除/完成的任务必须按上限回收，避免 s.jobs 与保留历史无限增长。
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

	// RemoveByPrefix 删除的插件任务必须同样被回收，而不是永久保留。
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

	// 一次性 After 正常完成后先保留可观测状态，超过上限后再被回收。
	clock := newFakeClock(at(0, 0, 0))
	once := New(WithClock(clock.Now), WithHistoryLimit(historyLimit))
	if err := once.After("once", time.Second, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("After: %v", err)
	}
	clock.Set(at(0, 0, 5))
	once.runDue(context.Background())
	waitFor(t, 2*time.Second, func() bool {
		st, ok := once.Status("once")
		return ok && st.Removed && !st.Running && st.Runs == 1
	})
	st, ok := once.Status("once")
	if !ok || st.Canceled || !st.Removed {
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
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("job did not start")
		}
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
