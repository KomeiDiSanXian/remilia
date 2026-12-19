package qos

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestGuardedSpoolRejectsOverQuota(t *testing.T) {
	inner := spool.NewMemory()
	limiter, err := NewLimiter(Config{PerSecond: 1, Burst: 1})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("a")
	guarded := Guard(inner, limiter, ref)
	if _, ok := guarded.(*GuardedSpool); !ok {
		t.Fatalf("GuardedSpool = %T", guarded)
	}
	ctx := context.Background()
	if _, err := guarded.Append(ctx, transport.Delivery{Receipt: "r1"}); err != nil {
		t.Fatalf("first append: %v", err)
	}
	_, err = guarded.Append(ctx, transport.Delivery{Receipt: "r2"})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("second append = %v, want ErrQuotaExceeded", err)
	}
	if stats := guarded.Stats(); stats.Appended != 1 || stats.Pending != 1 {
		t.Fatalf("spool stats = %+v", stats)
	}
	// Unwrap 保留可选接口（如 spool.Historian）的访问路径。
	if unwrapped, ok := guarded.(interface{ Unwrap() spool.Spool }); !ok || unwrapped.Unwrap() != inner {
		t.Fatalf("Unwrap = %v", guarded)
	}
}

func TestGuardDisabledReturnsInner(t *testing.T) {
	inner := spool.NewMemory()
	if got := Guard(inner, nil, testRef("a")); got != inner {
		t.Fatalf("Guard(nil limiter) = %v", got)
	}
	limiter, err := NewLimiter(Config{})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	if got := Guard(inner, limiter, testRef("a")); got != inner {
		t.Fatalf("Guard(disabled) = %v", got)
	}
}

// TestGuardedSpoolSharedReceiptConsumesQuotaOnce533 回归 #533：app 与 runtime
// 共享同一个 GuardedSpool 时，同一 receipt 的第二次 Append（适配器持久化后
// runtime 再写/平台重投）只走内层去重，不重复扣配额；新 receipt 仍被 reject。
func TestGuardedSpoolSharedReceiptConsumesQuotaOnce533(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	limiter, err := NewLimiter(Config{PerSecond: 1, Burst: 1}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("a")
	inner := spool.NewMemory()
	guarded := Guard(inner, limiter, ref)
	if again := GuardWithMode(guarded, limiter, ref, OverQuotaReject); again != guarded {
		t.Fatalf("GuardWithMode same config = %T, want identical guard", again)
	}
	ctx := context.Background()
	first, err := guarded.Append(ctx, transport.Delivery{Receipt: "r1"})
	if err != nil {
		t.Fatalf("first append: %v", err)
	}
	// runtime 对适配器已持久化的同一 delivery 再次 Append：不能因 token 耗尽
	// 返回 QuotaError，否则已接受事件会停留在 pending。
	duplicate, err := guarded.Append(ctx, transport.Delivery{Receipt: "r1"})
	if err != nil {
		t.Fatalf("duplicate append: %v", err)
	}
	if duplicate != first {
		t.Fatalf("duplicate stored = %+v, want %+v", duplicate, first)
	}
	stats := limiter.Stats(ref)
	if stats.Allowed != 1 || stats.Throttled != 0 {
		t.Fatalf("limiter stats after duplicate = %+v, want allowed=1 throttled=0", stats)
	}
	if _, err := guarded.Append(ctx, transport.Delivery{Receipt: "r2"}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("new receipt append = %v, want ErrQuotaExceeded", err)
	}
	stats = limiter.Stats(ref)
	if stats.Allowed != 1 || stats.Throttled != 1 || stats.ByReason[ReasonRate] != 1 {
		t.Fatalf("limiter stats after reject = %+v, want allowed=1 throttled=1 rate=1", stats)
	}
	if got := inner.Stats(); got.Appended != 1 || got.Deduped != 1 || got.Pending != 1 {
		t.Fatalf("inner stats = %+v, want appended=1 deduped=1 pending=1", got)
	}
	// Commit 清理 accepted 记录；推进时钟后重投同一 receipt 重新占据配额。
	if err := guarded.Commit(ctx, "r1"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := guarded.Append(ctx, transport.Delivery{Receipt: "r1"}); err != nil {
		t.Fatalf("append after commit and refill: %v", err)
	}
	stats = limiter.Stats(ref)
	if stats.Allowed != 2 || stats.Throttled != 1 {
		t.Fatalf("limiter stats after commit retry = %+v, want allowed=2 throttled=1", stats)
	}
}

// TestGuardedSpoolWaitModeBlocksCancelsAndRecovers533 验证 wait 模式在 Append
// 内阻塞等待配额（不提前写入 spool）、ctx 取消返回 context.Canceled，以及
// 配额恢复后继续持久化；整个等待序列只记录一次 throttled。
func TestGuardedSpoolWaitModeBlocksCancelsAndRecovers533(t *testing.T) {
	t.Run("cancel_while_waiting", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		entered := make(chan time.Duration, 1)
		limiter, err := NewLimiter(Config{PerSecond: 1, Burst: 1},
			WithClock(func() time.Time { return now }),
			withWait(func(ctx context.Context, d time.Duration) error {
				entered <- d
				<-ctx.Done()
				return ctx.Err()
			}))
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		ref := testRef("a")
		inner := spool.NewMemory()
		guarded := GuardWithMode(inner, limiter, ref, OverQuotaWait)
		ctx := context.Background()
		if _, err := guarded.Append(ctx, transport.Delivery{Receipt: "r1"}); err != nil {
			t.Fatalf("first append: %v", err)
		}
		waitCtx, cancel := context.WithCancel(context.Background())
		type result struct {
			stored spool.Stored
			err    error
		}
		done := make(chan result, 1)
		go func() {
			stored, err := guarded.Append(waitCtx, transport.Delivery{Receipt: "r2"})
			done <- result{stored, err}
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("wait-mode Append did not enter limiter wait (deadlock guard)")
		}
		if got := inner.Stats().Appended; got != 1 {
			t.Fatalf("inner appended while waiting = %d, want 1", got)
		}
		cancel()
		select {
		case res := <-done:
			if !errors.Is(res.err, context.Canceled) {
				t.Fatalf("wait-mode Append = %v, want context.Canceled", res.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("wait-mode Append did not return after cancel (deadlock guard)")
		}
		if got := inner.Stats(); got.Appended != 1 || got.Pending != 1 {
			t.Fatalf("inner stats after cancel = %+v, want appended=1 pending=1", got)
		}
		stats := limiter.Stats(ref)
		if stats.Throttled != 1 || stats.ByReason[ReasonRate] != 1 || stats.Allowed != 1 {
			t.Fatalf("limiter stats after cancel = %+v, want throttled=1 rate=1 allowed=1", stats)
		}
	})

	t.Run("recovery_and_shared_dedup", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var waits atomic.Int32
		limiter, err := NewLimiter(Config{PerSecond: 1, Burst: 1},
			WithClock(func() time.Time { return now }),
			withWait(func(ctx context.Context, _ time.Duration) error {
				waits.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}))
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		ref := testRef("a")
		inner := spool.NewMemory()
		guarded := GuardWithMode(inner, limiter, ref, OverQuotaWait)
		ctx := context.Background()
		if _, err := guarded.Append(ctx, transport.Delivery{Receipt: "r1"}); err != nil {
			t.Fatalf("first append: %v", err)
		}
		type result struct {
			stored spool.Stored
			err    error
		}
		done := make(chan result, 1)
		go func() {
			stored, err := guarded.Append(ctx, transport.Delivery{Receipt: "r2"})
			done <- result{stored, err}
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("wait-mode Append did not enter limiter wait (deadlock guard)")
		}
		if got := inner.Stats().Appended; got != 1 {
			t.Fatalf("inner appended before quota recovery = %d, want 1", got)
		}
		now = now.Add(time.Second)
		close(release)
		var res result
		select {
		case res = <-done:
			if res.err != nil {
				t.Fatalf("wait-mode Append after recovery = %v", res.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("wait-mode Append did not finish after recovery (deadlock guard)")
		}
		if got := inner.Stats(); got.Appended != 2 || got.Pending != 2 {
			t.Fatalf("inner stats after recovery = %+v, want appended=2 pending=2", got)
		}
		// runtime 再次 Append 同一 receipt：accepted 快路径直接内层去重，
		// 不再进入等待/扣配额。
		duplicate, err := guarded.Append(ctx, transport.Delivery{Receipt: "r2"})
		if err != nil {
			t.Fatalf("duplicate append = %v", err)
		}
		if duplicate != res.stored {
			t.Fatalf("duplicate stored = %+v, want %+v", duplicate, res.stored)
		}
		if got := waits.Load(); got != 1 {
			t.Fatalf("wait calls = %d, want 1", got)
		}
		stats := limiter.Stats(ref)
		if stats.Allowed != 2 || stats.Throttled != 1 || stats.ByReason[ReasonRate] != 1 {
			t.Fatalf("limiter stats = %+v, want allowed=2 throttled=1 rate=1", stats)
		}
		if got := inner.Stats(); got.Appended != 2 || got.Deduped != 1 || got.Pending != 2 {
			t.Fatalf("inner stats = %+v, want appended=2 deduped=1 pending=2", got)
		}
	})
}

// TestGuardedSpoolConcurrentDuplicateAppendConsumesQuotaOnce533 验证并发同
// receipt Append 只消费一次配额；等待者在前一次成功后被 accepted 快路径去重。
func TestGuardedSpoolConcurrentDuplicateAppendConsumesQuotaOnce533(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	limiter, err := NewLimiter(Config{PerSecond: 1, Burst: 1}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("a")
	inner := spool.NewMemory()
	guarded := GuardWithMode(inner, limiter, ref, OverQuotaReject)
	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Go(func() {
			<-start
			_, err := guarded.Append(context.Background(), transport.Delivery{Receipt: "same"})
			if err != nil {
				errs <- fmt.Errorf("worker %d: %w", i, err)
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent duplicate Append: %v", err)
	}
	stats := limiter.Stats(ref)
	if stats.Allowed != 1 || stats.Throttled != 0 {
		t.Fatalf("limiter stats = %+v, want allowed=1 throttled=0", stats)
	}
	if got := inner.Stats(); got.Appended != 1 || got.Deduped != workers-1 {
		t.Fatalf("inner stats = %+v, want appended=1 deduped=%d", got, workers-1)
	}
}
