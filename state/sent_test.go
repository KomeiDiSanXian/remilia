package state

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func TestMemorySentExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newMemorySentWithClock(func() time.Time { return now })
	ctx := context.Background()
	if seen, _ := s.Seen(ctx, "k"); seen {
		t.Fatal("unexpected seen before mark")
	}
	if err := s.Mark(ctx, "k", time.Minute); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if seen, _ := s.Seen(ctx, "k"); !seen {
		t.Fatal("expected seen after mark")
	}
	now = now.Add(time.Minute + time.Nanosecond)
	if seen, _ := s.Seen(ctx, "k"); seen {
		t.Fatal("expected expiry after ttl")
	}
}

// TestMemorySentEvictsExpiredEntries 覆盖 #352：MemorySent 必须回收过期
// seen 条目（包括只读 Seen 路径），并在持续唯一 key 下保持 map 有界。
func TestMemorySentEvictsExpiredEntries(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	s := newMemorySentWithClock(func() time.Time { return now })

	const expiredCount = 1000
	for i := range expiredCount {
		key := "expired-" + strconv.Itoa(i)
		if err := s.Mark(ctx, key, time.Minute); err != nil {
			t.Fatalf("Mark(%s): %v", key, err)
		}
	}
	if err := s.Mark(ctx, "live", 48*time.Hour); err != nil {
		t.Fatalf("Mark(live): %v", err)
	}
	now = now.Add(24 * time.Hour)

	// 只读查询也应顺带回收所有过期项，而不是只删除被查询的 key。
	if seen, err := s.Seen(ctx, "missing"); err != nil || seen {
		t.Fatalf("Seen(missing) = %v, %v", seen, err)
	}
	s.mu.Lock()
	remaining := len(s.entries)
	_, livePresent := s.entries["live"]
	s.mu.Unlock()
	if remaining != 1 || !livePresent {
		t.Fatalf("entries after Seen sweep = %d (live=%v), want 1 live entry", remaining, livePresent)
	}
	if seen, err := s.Seen(ctx, "live"); err != nil || !seen {
		t.Fatalf("Seen(live) = %v, %v; want true, nil", seen, err)
	}
	if err := s.Mark(ctx, "fresh", time.Hour); err != nil {
		t.Fatalf("Mark(fresh): %v", err)
	}
	if seen, err := s.Seen(ctx, "expired-0"); err != nil || seen {
		t.Fatalf("expired entry still seen: %v, %v", seen, err)
	}

	// 持续唯一 key 负载（不推进时钟）下 map 必须保持有界。
	s2 := newMemorySentWithClock(func() time.Time { return now })
	limit := s2.index.limit
	if limit <= 0 {
		t.Fatal("invalid expiry index limit")
	}
	for i := range limit + 256 {
		key := "unique-" + strconv.Itoa(i)
		if err := s2.Mark(ctx, key, 24*time.Hour); err != nil {
			t.Fatalf("Mark(%s): %v", key, err)
		}
	}
	key := "unique-" + strconv.Itoa(limit+255)
	if seen, err := s2.Seen(ctx, key); err != nil || !seen {
		t.Fatalf("newest key not seen: %v, %v", seen, err)
	}
	s2.mu.Lock()
	bounded := len(s2.entries)
	s2.mu.Unlock()
	if bounded > limit {
		t.Fatalf("sent map size = %d, want <= %d", bounded, limit)
	}
}
