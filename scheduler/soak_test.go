package scheduler

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestSchedulerSoakHistoryAndRemovedJobBounds 覆盖调度器长期运行边界：
// historyLimit=5 的热点任务连续执行 100 次、随后 60 个任务各执行 5 次并
// Remove；不变量：每个任务历史最多 5 条、移除任务保留数不超过
// maxRetainedRemovedJobs、总任务数有界，同时累计 Runs 计数不丢。
func TestSchedulerSoakHistoryAndRemovedJobBounds(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := New(
		WithHistoryLimit(5),
		WithClock(func() time.Time { return base }),
	)
	ctx := t.Context()
	if err := s.Every("hot", time.Hour, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Every hot: %v", err)
	}
	const hotRuns = 100
	for i := range hotRuns {
		if err := s.RunNow(ctx, "hot"); err != nil {
			t.Fatalf("RunNow hot %d: %v", i, err)
		}
	}
	history, ok := s.History("hot", 0)
	if !ok || len(history) != 5 {
		t.Fatalf("hot history = (%d, %v), want 5", len(history), ok)
	}
	status, ok := s.Status("hot")
	if !ok || status.Runs != hotRuns || status.Failures != 0 {
		t.Fatalf("hot status = (%+v, %v), want runs=%d failures=0", status, ok, hotRuns)
	}

	const churnCycles = 60
	for i := range churnCycles {
		name := fmt.Sprintf("churn-%03d", i)
		if err := s.Every(name, time.Hour, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Every %s: %v", name, err)
		}
		for j := range 5 {
			if err := s.RunNow(ctx, name); err != nil {
				t.Fatalf("RunNow %s/%d: %v", name, j, err)
			}
		}
		history, ok := s.History(name, 0)
		if !ok || len(history) != 5 {
			t.Fatalf("%s history = (%d, %v), want 5", name, len(history), ok)
		}
		s.Remove(name)
	}
	s.mu.Lock()
	totalJobs := len(s.jobs)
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
	if removed > maxRetainedRemovedJobs {
		t.Fatalf("removed jobs retained = %d, exceed limit %d", removed, maxRetainedRemovedJobs)
	}
	if totalJobs > 1+maxRetainedRemovedJobs {
		t.Fatalf("total jobs = %d, want <= %d", totalJobs, 1+maxRetainedRemovedJobs)
	}
	if maxHistory > 5 || historyTotal > totalJobs*5 {
		t.Fatalf("history bounded: max=%d total=%d jobs=%d", maxHistory, historyTotal, totalJobs)
	}
}
