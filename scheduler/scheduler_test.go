package scheduler

import (
	"context"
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
