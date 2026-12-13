package qos

import (
	"context"
	"errors"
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
	for i := 0; i < 2; i++ {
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
	for i := 0; i < 2; i++ {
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
	l, err := NewLimiter(Config{PerSecond: 1000, Burst: 1}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("a")
	if err := l.Allow(ref); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	// 令牌补充由真实时间驱动（clock 固定时不会前进）：Acquire 会一直等到 ctx
	// 超时；这里验证取消路径。
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	info, err := l.Acquire(ctx, ref)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire = %v, want deadline exceeded", err)
	}
	if !info.Wait || info.Reason != ReasonRate {
		t.Fatalf("wait info = %+v", info)
	}
	// 推进时钟后 Acquire 立即成功。
	now = now.Add(time.Millisecond)
	info, err = l.Acquire(context.Background(), ref)
	if err != nil || info.Wait {
		t.Fatalf("Acquire after refill = %+v, %v", info, err)
	}
}

func TestLimiterDisabledIsNoop(t *testing.T) {
	l, err := NewLimiter(Config{})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	if l.Enabled() {
		t.Fatal("limiter should be disabled")
	}
	for i := 0; i < 100; i++ {
		if err := l.Allow(testRef("a")); err != nil {
			t.Fatalf("Allow: %v", err)
		}
	}
	info, err := l.Acquire(context.Background(), testRef("a"))
	if err != nil || info.Wait {
		t.Fatalf("Acquire = %+v, %v", info, err)
	}
}
