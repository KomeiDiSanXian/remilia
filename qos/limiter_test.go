package qos

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func testRef(account string) identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "p", Account: account}
}

func TestLimiterTokenBucket(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	l, err := NewLimiter(Config{PerSecond: 2, Burst: 2}, WithClock(clock))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("a")
	for i := range 2 {
		if err := l.Allow(ref); err != nil {
			t.Fatalf("Allow #%d: %v", i, err)
		}
	}
	err = l.Allow(ref)
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("third Allow = %v, want ErrQuotaExceeded", err)
	}
	var quota *QuotaError
	if !errors.As(err, &quota) || quota.Reason != ReasonRate {
		t.Fatalf("quota error = %#v", err)
	}
	if quota.RetryAfter <= 0 || quota.RetryAfter > time.Second {
		t.Fatalf("retry after = %s", quota.RetryAfter)
	}
	now = now.Add(500 * time.Millisecond)
	if err := l.Allow(ref); err != nil {
		t.Fatalf("Allow after refill: %v", err)
	}
	// 另一个账号有独立令牌桶。
	if err := l.Allow(testRef("b")); err != nil {
		t.Fatalf("other account: %v", err)
	}
	stats := l.Stats(ref)
	if stats.Allowed != 3 || stats.Throttled != 1 || stats.ByReason[ReasonRate] != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestLimiterDailyQuotaReset(t *testing.T) {
	now := time.Date(2026, 12, 13, 23, 59, 59, 0, time.UTC)
	clock := func() time.Time { return now }
	l, err := NewLimiter(Config{DailyQuota: 2}, WithClock(clock))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("a")
	for i := range 2 {
		if err := l.Allow(ref); err != nil {
			t.Fatalf("Allow #%d: %v", i, err)
		}
	}
	err = l.Allow(ref)
	var quota *QuotaError
	if !errors.As(err, &quota) || quota.Reason != ReasonDailyQuota {
		t.Fatalf("over daily quota = %#v", err)
	}
	if quota.RetryAfter != time.Second {
		t.Fatalf("retry after = %s, want 1s", quota.RetryAfter)
	}
	now = now.Add(2 * time.Second) // 跨过 UTC 零点
	if err := l.Allow(ref); err != nil {
		t.Fatalf("Allow after reset: %v", err)
	}
	if got := l.Stats(ref).DailyUsed; got != 1 {
		t.Fatalf("daily used = %d, want 1", got)
	}
}

func TestLimiterAcquireWaitsAndCancels(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	waitEntered := make(chan time.Duration, 1)
	l, err := NewLimiter(Config{PerSecond: 1000, Burst: 1},
		WithClock(func() time.Time { return now }),
		withWait(func(ctx context.Context, d time.Duration) error {
			select {
			case waitEntered <- d:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		}))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("a")
	if err := l.Allow(ref); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	// 配额耗尽且时钟固定：Acquire 必须进入等待并响应显式取消，而不是依赖真实超时。
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		info WaitInfo
		err  error
	}
	done := make(chan result, 1)
	go func() {
		info, err := l.Acquire(ctx, ref)
		done <- result{info: info, err: err}
	}()
	select {
	case d := <-waitEntered:
		if d <= 0 || d > time.Second {
			t.Fatalf("wait duration = %s, want (0, 1s]", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Acquire did not enter wait (deadlock guard)")
	}
	cancel()
	select {
	case res := <-done:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("Acquire = %v, want context.Canceled", res.err)
		}
		if !res.info.Wait || res.info.Reason != ReasonRate {
			t.Fatalf("wait info = %+v", res.info)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Acquire did not return after cancel (deadlock guard)")
	}
	// 显式推进时钟补充令牌后，下一次 Acquire 立即成功。
	now = now.Add(time.Millisecond)
	info, err := l.Acquire(context.Background(), ref)
	if err != nil || info.Wait {
		t.Fatalf("Acquire after refill = %+v, %v", info, err)
	}
}

// TestLimiterAcquireCountsFirstRejectionOnce533 回归 #533：一次 Acquire 等待
// 序列的首个拒绝只记录一次 throttled/byReason；后续轮询重试不重复计数。
func TestLimiterAcquireCountsFirstRejectionOnce533(t *testing.T) {
	t.Run("rate_retry_succeeds_without_extra_count", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		waitCalls := 0
		l, err := NewLimiter(Config{PerSecond: 1000, Burst: 1},
			WithClock(func() time.Time { return now }),
			withWait(func(context.Context, time.Duration) error {
				waitCalls++
				if waitCalls == 3 {
					now = now.Add(2 * time.Millisecond)
				}
				return nil
			}))
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		ref := testRef("a")
		if err := l.Allow(ref); err != nil {
			t.Fatalf("Allow: %v", err)
		}
		info, err := l.Acquire(context.Background(), ref)
		if err != nil {
			t.Fatalf("Acquire after retries: %v", err)
		}
		if !info.Wait || info.Reason != ReasonRate || waitCalls != 3 {
			t.Fatalf("Acquire info = %+v, wait calls = %d", info, waitCalls)
		}
		stats := l.Stats(ref)
		if stats.Throttled != 1 || stats.ByReason[ReasonRate] != 1 {
			t.Fatalf("stats = %+v, want throttled=1 rate=1", stats)
		}
		if stats.Allowed != 2 {
			t.Fatalf("allowed = %d, want 2", stats.Allowed)
		}
	})

	t.Run("rate_cancel_counts_once", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		l, err := NewLimiter(Config{PerSecond: 1, Burst: 1},
			WithClock(func() time.Time { return now }),
			withWait(func(context.Context, time.Duration) error { return context.Canceled }))
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		ref := testRef("a")
		if err := l.Allow(ref); err != nil {
			t.Fatalf("Allow: %v", err)
		}
		info, err := l.Acquire(context.Background(), ref)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Acquire = %v, want context.Canceled", err)
		}
		if !info.Wait || info.Reason != ReasonRate {
			t.Fatalf("Acquire info = %+v", info)
		}
		stats := l.Stats(ref)
		if stats.Throttled != 1 || stats.ByReason[ReasonRate] != 1 || stats.Allowed != 1 {
			t.Fatalf("stats = %+v, want throttled=1 rate=1 allowed=1", stats)
		}
	})

	t.Run("daily_quota_cancel_counts_once", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		l, err := NewLimiter(Config{DailyQuota: 1},
			WithClock(func() time.Time { return now }),
			withWait(func(context.Context, time.Duration) error { return context.Canceled }))
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		ref := testRef("a")
		if err := l.Allow(ref); err != nil {
			t.Fatalf("Allow: %v", err)
		}
		_, err = l.Acquire(context.Background(), ref)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Acquire = %v, want context.Canceled", err)
		}
		stats := l.Stats(ref)
		if stats.Throttled != 1 || stats.ByReason[ReasonDailyQuota] != 1 {
			t.Fatalf("stats = %+v, want throttled=1 daily_quota=1", stats)
		}
	})

	t.Run("concurrent_first_rejections_each_count_once", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		entered := make(chan struct{}, 8)
		release := make(chan struct{})
		l, err := NewLimiter(Config{PerSecond: 1, Burst: 1},
			WithClock(func() time.Time { return now }),
			withWait(func(ctx context.Context, _ time.Duration) error {
				entered <- struct{}{}
				select {
				case <-release:
					return context.Canceled
				case <-ctx.Done():
					return ctx.Err()
				}
			}))
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		ref := testRef("a")
		if err := l.Allow(ref); err != nil {
			t.Fatalf("Allow: %v", err)
		}
		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for range workers {
			wg.Go(func() {
				_, err := l.Acquire(context.Background(), ref)
				errs <- err
			})
		}
		for range workers {
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("concurrent Acquire did not enter wait (deadlock guard)")
			}
		}
		close(release)
		wg.Wait()
		close(errs)
		for err := range errs {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Acquire err = %v, want context.Canceled", err)
			}
		}
		stats := l.Stats(ref)
		if stats.Throttled != workers || stats.ByReason[ReasonRate] != workers {
			t.Fatalf("stats = %+v, want throttled=%d rate=%d", stats, workers, workers)
		}
	})
}

func TestLimiterDisabledIsNoop(t *testing.T) {
	l, err := NewLimiter(Config{})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	if l.Enabled() {
		t.Fatal("limiter should be disabled")
	}
	for range 100 {
		if err := l.Allow(testRef("a")); err != nil {
			t.Fatalf("Allow: %v", err)
		}
	}
	info, err := l.Acquire(context.Background(), testRef("a"))
	if err != nil || info.Wait {
		t.Fatalf("Acquire = %+v, %v", info, err)
	}
}
