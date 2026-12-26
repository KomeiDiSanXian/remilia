package job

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

// TestJobManagerSoakHistoryBoundsAndRetryRecovery 覆盖任务历史与重试恢复：
// historyLimit=4，任务首次执行前 2 次尝试失败后成功，随后再执行 50 次；
// 不变量：历史长度不超过 4、Runs 累计准确、重试不影响历史边界；取消并
// 重新注册 30 个任务后 entries 有界且无重叠错误。
func TestJobManagerSoakHistoryBoundsAndRetryRecovery(t *testing.T) {
	m := NewManager(
		WithHistoryLimit(4),
		WithSleeper(func(context.Context, time.Duration) error { return nil }),
	)
	var calls atomic.Int32
	if err := m.Register(Spec{
		ID:    "flaky",
		Retry: Retry{Max: 2, Backoff: time.Millisecond},
	}, func(context.Context) error {
		if calls.Add(1) <= 2 {
			return errors.New("transient")
		}
		return nil
	}); err != nil {
		t.Fatalf("Register flaky: %v", err)
	}
	const runs = 50
	for i := range runs {
		if err := m.Run(t.Context(), "flaky"); err != nil {
			t.Fatalf("Run flaky %d: %v", i, err)
		}
	}
	history, ok := m.History("flaky", 0)
	if !ok || len(history) != 4 {
		t.Fatalf("flaky history = (%d, %v), want 4", len(history), ok)
	}
	if !history[len(history)-1].Success {
		t.Fatalf("last history record failed: %+v", history[len(history)-1])
	}
	status, ok := m.Status("flaky")
	if !ok || status.Runs != runs || status.Failures != 0 || status.LastSuccess == false {
		t.Fatalf("flaky status = (%+v, %v), want runs=%d failures=0 success", status, ok, runs)
	}

	const churn = 30
	for i := range churn {
		id := fmt.Sprintf("churn-%02d", i)
		spec := Spec{ID: id}
		fn := func(context.Context) error { return nil }
		if err := m.Register(spec, fn); err != nil {
			t.Fatalf("Register %s: %v", id, err)
		}
		if err := m.Run(t.Context(), id); err != nil {
			t.Fatalf("Run %s: %v", id, err)
		}
		if !m.Cancel(id) {
			t.Fatalf("Cancel %s returned false", id)
		}
		if err := m.Register(spec, fn); err != nil {
			t.Fatalf("re-register %s: %v", id, err)
		}
		if err := m.Run(t.Context(), id); err != nil {
			t.Fatalf("Run re-registered %s: %v", id, err)
		}
		history, ok := m.History(id, 0)
		if !ok || len(history) != 1 {
			t.Fatalf("%s history = (%d, %v), want 1 after re-register", id, len(history), ok)
		}
	}
	list := m.List()
	m.mu.Lock()
	entries := len(m.entries)
	m.mu.Unlock()
	if entries != 1+churn || len(list) != 1+churn {
		t.Fatalf("entries=%d list=%d, want %d", entries, len(list), 1+churn)
	}
}

// TestJobManagerSoakOverlapAndHistoryBound 覆盖同一作业并发触发时的重叠
// 跳过与历史上界：任务阻塞期间第二次触发返回 ErrOverlap 且只记录 skip；
// 释放后首个运行成功，历史受 historyLimit=2 限制且执行次数恰好 1。
func TestJobManagerSoakOverlapAndHistoryBound(t *testing.T) {
	// #729：重叠跳过与历史上界在 synctest 气泡内确定性验证。
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(WithHistoryLimit(2))
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseNow)
		var executions atomic.Int32
		if err := m.Register(Spec{ID: "blocking"}, func(context.Context) error {
			executions.Add(1)
			close(started)
			<-release
			return nil
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- m.Run(t.Context(), "blocking") }()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("blocking job did not start")
		}
		if err := m.Run(t.Context(), "blocking"); !errors.Is(err, ErrOverlap) {
			t.Fatalf("overlapping Run = %v, want ErrOverlap", err)
		}
		releaseNow()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("first Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("first Run did not finish")
		}
		if executions.Load() != 1 {
			t.Fatalf("executions = %d, want 1", executions.Load())
		}
		history, ok := m.History("blocking", 0)
		if !ok || len(history) != 2 {
			t.Fatalf("history = (%d, %v), want 2 (skipped + success)", len(history), ok)
		}
		if !history[0].Skipped || !history[1].Success {
			t.Fatalf("history = %+v, want skipped then success", history)
		}
		status, _ := m.Status("blocking")
		if status.Runs != 1 || status.Skips != 1 || status.State != StateSucceeded {
			t.Fatalf("status = %+v, want runs=1 skips=1 succeeded", status)
		}
	})
}
