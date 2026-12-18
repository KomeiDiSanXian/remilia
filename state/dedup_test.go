package state

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestDedupClaimRelease(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	d := newMemoryDedupWithClock(func() time.Time { return now })

	first, err := d.Claim(ctx, "event-1", time.Minute)
	if err != nil || !first {
		t.Fatalf("first claim = %v, %v", first, err)
	}
	second, err := d.Claim(ctx, "event-1", time.Minute)
	if err != nil || second {
		t.Fatalf("second claim = %v, %v; want false, nil", second, err)
	}
	if err := d.Release(ctx, "event-1"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	again, err := d.Claim(ctx, "event-1", time.Minute)
	if err != nil || !again {
		t.Fatalf("claim after release = %v, %v", again, err)
	}
}

func TestDedupExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	d := newMemoryDedupWithClock(func() time.Time { return now })

	if ok, err := d.Claim(ctx, "event-1", time.Minute); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	now = now.Add(2 * time.Minute)
	if ok, err := d.Claim(ctx, "event-1", time.Minute); err != nil || !ok {
		t.Fatalf("claim after expiry = %v, %v", ok, err)
	}
}

func TestClaimKeyIncludesEpoch(t *testing.T) {
	if got, want := ClaimKey("event-1", 7), "event-1/7"; got != want {
		t.Fatalf("ClaimKey = %q, want %q", got, want)
	}
	if ClaimKey("event-1", 7) == ClaimKey("event-1", 8) {
		t.Fatal("claim key must change with epoch")
	}
}

func TestDedupValidation(t *testing.T) {
	d := NewMemoryDedup()
	if _, err := d.Claim(context.Background(), "", time.Minute); !errors.Is(err, ErrEmptyDedupKey) {
		t.Fatalf("empty key = %v, want ErrEmptyDedupKey", err)
	}
	if _, err := d.Claim(context.Background(), "k", 0); !errors.Is(err, ErrInvalidTTL) {
		t.Fatalf("zero ttl = %v, want ErrInvalidTTL", err)
	}
}

// TestMemoryDedupEvictsExpiredClaims 覆盖 #352：MemoryDedup 必须回收已过期
// claim，而不是每个事件都留下永久 map 条目；同时仍保留未过期的 live claim。
func TestMemoryDedupEvictsExpiredClaims(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	d := newMemoryDedupWithClock(func() time.Time { return now })

	// 复现原始泄漏场景：1000 个不同 claim 后推进 24h，再 claim 一个新 key。
	const expiredCount = 1000
	for i := range expiredCount {
		key := "expired-" + strconv.Itoa(i)
		ok, err := d.Claim(ctx, key, time.Minute)
		if err != nil || !ok {
			t.Fatalf("Claim(%s) = %v, %v", key, ok, err)
		}
	}
	// 一个长 TTL 的 live claim 必须保留。
	if ok, err := d.Claim(ctx, "live", 48*time.Hour); err != nil || !ok {
		t.Fatalf("Claim(live) = %v, %v", ok, err)
	}
	now = now.Add(24 * time.Hour)
	if ok, err := d.Claim(ctx, "fresh", time.Hour); err != nil || !ok {
		t.Fatalf("Claim(fresh) = %v, %v", ok, err)
	}
	d.mu.Lock()
	remaining := len(d.seen)
	_, livePresent := d.seen["live"]
	_, freshPresent := d.seen["fresh"]
	d.mu.Unlock()
	if remaining != 2 || !livePresent || !freshPresent {
		t.Fatalf("remaining claims = %d (live=%v fresh=%v), want 2 live claims only", remaining, livePresent, freshPresent)
	}
	if ok, err := d.Claim(ctx, "live", time.Hour); err != nil || ok {
		t.Fatalf("live claim after sweep = %v, %v; want false, nil", ok, err)
	}
	// 过期 claim 可以重新占用。
	if ok, err := d.Claim(ctx, "expired-0", time.Hour); err != nil || !ok {
		t.Fatalf("reclaim expired = %v, %v; want true, nil", ok, err)
	}

	// 持续唯一 key 负载（不推进时钟）下 map 必须保持有界。
	d2 := newMemoryDedupWithClock(func() time.Time { return now })
	limit := d2.index.limit
	if limit <= 0 {
		t.Fatal("invalid expiry index limit")
	}
	for i := range limit + 256 {
		key := "unique-" + strconv.Itoa(i)
		if ok, err := d2.Claim(ctx, key, 24*time.Hour); err != nil || !ok {
			t.Fatalf("Claim(%s) = %v, %v", key, ok, err)
		}
	}
	d2.mu.Lock()
	bounded := len(d2.seen)
	_, newestPresent := d2.seen["unique-"+strconv.Itoa(limit+255)]
	d2.mu.Unlock()
	if bounded > limit {
		t.Fatalf("claims map size = %d, want <= %d", bounded, limit)
	}
	if !newestPresent {
		t.Fatal("newest claim must remain in bounded map")
	}
}
