package redisstream

import (
	"context"
	"testing"
	"time"
)

// TestRedisStreamPendingAuthoritativeAcrossInstances636 回归 #636：新实例
// （本地 appended=0）必须从 Redis 共享状态读取未提交 pending，重启/接管后
// 不为 0；提交后归零且重复提交不产生负值；旧数据缺 pending key 时回退推导。
func TestRedisStreamPendingAuthoritativeAcrossInstances636(t *testing.T) {
	ctx := context.Background()
	s1, client := testSpoolWith(t, Config{DedupTTL: time.Hour})
	if _, err := s1.Append(ctx, delivery("r1")); err != nil {
		t.Fatalf("Append r1: %v", err)
	}
	if _, err := s1.Append(ctx, delivery("r2")); err != nil {
		t.Fatalf("Append r2: %v", err)
	}
	if err := s1.Commit(ctx, "r1"); err != nil {
		t.Fatalf("Commit r1: %v", err)
	}
	s2, err := Open(ctx, Config{Account: s1.Account(), Client: client, DedupTTL: time.Hour})
	if err != nil {
		t.Fatalf("Open second instance: %v", err)
	}
	if s2.appended.Load() != 0 || s2.committed.Load() != 0 {
		t.Fatalf("fresh instance local counters = %d/%d, want 0/0", s2.appended.Load(), s2.committed.Load())
	}
	if got := s2.Stats().Pending; got != 1 {
		t.Fatalf("fresh instance Stats.Pending = %d, want 1 (authoritative)", got)
	}
	if n, err := s2.PendingCount(ctx); err != nil || n != 1 {
		t.Fatalf("fresh instance PendingCount = %d/%v, want 1/nil", n, err)
	}

	// 模拟旧版本/外部预置数据：缺少 pending key 时按 commit/done 推导。
	if err := client.Del(ctx, s1.pendingKey).Err(); err != nil {
		t.Fatalf("Del pending key: %v", err)
	}
	if n, err := s2.PendingCount(ctx); err != nil || n != 1 {
		t.Fatalf("legacy fallback PendingCount = %d/%v, want 1/nil", n, err)
	}

	if err := s2.Commit(ctx, "r2"); err != nil {
		t.Fatalf("second instance Commit r2: %v", err)
	}
	if got := s2.Stats().Pending; got != 0 {
		t.Fatalf("Pending after all committed = %d, want 0", got)
	}
	if err := s2.Commit(ctx, "r2"); err != nil {
		t.Fatalf("duplicate Commit r2: %v", err)
	}
	if n, err := s1.PendingCount(ctx); err != nil || n != 0 {
		t.Fatalf("duplicate commit pending = %d/%v, want 0/nil", n, err)
	}
}
