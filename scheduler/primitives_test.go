package scheduler

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
)

func TestSchedulerVirtualTimeRunDueIsDeterministic(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := clock.NewVirtual(start)
	var order []string
	src := clock.Deterministic(11)
	src.Clock = v
	s := New(WithPrimitives(src))
	if err := s.Every("every", 3*time.Second, func(context.Context) error {
		order = append(order, "every@"+v.Now().Format("15:04:05"))
		return nil
	}); err != nil {
		t.Fatalf("Every: %v", err)
	}
	if err := s.After("once", 5*time.Second, func(context.Context) error {
		order = append(order, "once@"+v.Now().Format("15:04:05"))
		return nil
	}); err != nil {
		t.Fatalf("After: %v", err)
	}
	next, ok := s.NextDue()
	if !ok || !next.Equal(start.Add(3*time.Second)) {
		t.Fatalf("NextDue = %v, %v", next, ok)
	}
	// 3s: Every fires; 5s: After fires; 6s: Every fires twice.
	for _, step := range []struct {
		at   time.Duration
		want int
	}{
		{3 * time.Second, 1},
		{5 * time.Second, 2},
		{6 * time.Second, 3},
	} {
		if err := v.AdvanceTo(start.Add(step.at)); err != nil {
			t.Fatalf("AdvanceTo(%v): %v", step.at, err)
		}
		if err := s.RunDue(context.Background()); err != nil {
			t.Fatalf("RunDue(%v): %v", step.at, err)
		}
		if len(order) != step.want {
			t.Fatalf("after %v order = %v, want len %d", step.at, order, step.want)
		}
	}
	want := []string{"every@00:00:03", "once@00:00:05", "every@00:00:06"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
	if next, ok := s.Next("every"); !ok || !next.Equal(start.Add(9*time.Second)) {
		t.Fatalf("every next = %v, %v", next, ok)
	}
	if _, ok := s.Next("once"); ok {
		t.Fatal("completed one-shot still reports Next")
	}
}

func TestSchedulerRunDueReportsErrorsAndRespectsCancellation(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := clock.NewVirtual(start)
	sentinel := errors.New("boom")
	var failedName string
	s := New(WithTimeSource(v), WithOnError(func(name string, err error) {
		failedName = name
		if !errors.Is(err, sentinel) {
			t.Errorf("OnError = %v, want sentinel", err)
		}
	}))
	if err := s.After("bad", time.Second, func(context.Context) error { return sentinel }); err != nil {
		t.Fatalf("After: %v", err)
	}
	if err := v.Advance(time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	err := s.RunDue(context.Background())
	if !errors.Is(err, sentinel) || failedName != "bad" {
		t.Fatalf("RunDue err = %v failedName=%q", err, failedName)
	}
	if err := s.After("canceled", time.Second, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("After: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.RunDue(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RunDue err = %v", err)
	}
}

func TestSchedulerVirtualTickerDrivesJobsAndStopCleansUp(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := clock.NewVirtual(start)
	s := New(WithTimeSource(v))
	ran := make(chan struct{})
	var once sync.Once
	if err := s.After("delayed", 5*time.Second, func(context.Context) error {
		once.Do(func() { close(ran) })
		return nil
	}); err != nil {
		t.Fatalf("After: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := v.Advance(5 * time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("virtual ticker did not run due job (deadlock guard)")
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- s.Stop(context.Background()) }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop hung (deadlock guard)")
	}
	if pending := v.Pending(); pending != 0 {
		t.Fatalf("virtual timer pending after Stop = %d", pending)
	}
}
