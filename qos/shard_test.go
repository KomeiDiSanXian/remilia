package qos

import (
	"testing"
	"time"
)

func newTestScheduler(t *testing.T, policy ShardPolicy) *ShardScheduler {
	t.Helper()
	s, err := NewShardScheduler(policy)
	if err != nil {
		t.Fatalf("NewShardScheduler: %v", err)
	}
	return s
}

// TestShardSchedulerNoisyNeighbor 验证一个无限积压的 noisy shard 不会让其他
// shard 超过文档上界（sum(weight)=4 次选择，即 4*MaxBatch 条记录）才被调度。
func TestShardSchedulerNoisyNeighbor(t *testing.T) {
	s := newTestScheduler(t, ShardPolicy{DefaultWeight: 1, MaxBatch: 1})
	now := time.Unix(1000, 0).UTC()
	keys := []string{"noisy", "a", "b", "c"}
	s.Observe(keys, now)

	first := make(map[string]int, len(keys))
	counts := make(map[string]int, len(keys))
	for i := range 400 {
		turn, ok := s.Next(now, nil)
		if !ok {
			t.Fatalf("Next #%d: no shard", i)
		}
		if _, seen := first[turn.Key]; !seen {
			first[turn.Key] = i
		}
		counts[turn.Key]++
	}
	for _, key := range keys {
		if first[key] >= len(keys) {
			t.Fatalf("shard %s first scheduled at %d, bound is %d (first=%v)", key, first[key], len(keys)-1, first)
		}
		if counts[key] != 100 {
			t.Fatalf("shard %s scheduled %d times, want 100", key, counts[key])
		}
	}
}

func TestShardSchedulerWeights(t *testing.T) {
	s := newTestScheduler(t, ShardPolicy{
		DefaultWeight: 1,
		Weights:       map[string]int{"t/p/a/chat/noisy": 4},
		MaxBatch:      1,
	})
	now := time.Unix(2000, 0).UTC()
	s.Observe([]string{"t/p/a/chat/noisy", "t/p/a/chat/quiet"}, now)
	counts := map[string]int{}
	for i := range 100 {
		turn, ok := s.Next(now, nil)
		if !ok {
			t.Fatalf("Next #%d: no shard", i)
		}
		counts[turn.Key]++
	}
	if counts["t/p/a/chat/noisy"] != 80 || counts["t/p/a/chat/quiet"] != 20 {
		t.Fatalf("weighted counts = %v, want 80/20", counts)
	}
	// chat ID 也能作为权重键。
	s2 := newTestScheduler(t, ShardPolicy{Weights: map[string]int{"quiet": 3}, MaxBatch: 1})
	s2.Observe([]string{"t/p/a/chat/quiet"}, now)
	if turn, ok := s2.Next(now, nil); !ok || turn.Weight != 3 {
		t.Fatalf("chat-id weight lookup = %+v,%v", turn, ok)
	}
}

func TestShardSchedulerSkipAndRemove(t *testing.T) {
	s := newTestScheduler(t, ShardPolicy{DefaultWeight: 1, MaxBatch: 2})
	now := time.Unix(3000, 0).UTC()
	s.Observe([]string{"a", "b"}, now)
	if turn, ok := s.Next(now, nil); !ok || turn.Batch != 2 {
		t.Fatalf("first turn = %+v, %v", turn, ok)
	}
	// 跳过 a：只剩 b，且 a 不累计 credit。
	for range 10 {
		turn, ok := s.Next(now, func(key string) bool { return key == "a" })
		if !ok || turn.Key != "b" {
			t.Fatalf("skip turn = %+v, %v", turn, ok)
		}
	}
	// 移除 b 后没有可调度 shard；被跳过的 a 仍然存在。
	s.Remove("b")
	if turn, ok := s.Next(now, func(key string) bool { return key == "a" }); ok {
		t.Fatalf("unexpected turn %+v", turn)
	}
	if turn, ok := s.Next(now, nil); !ok || turn.Key != "a" {
		t.Fatalf("a should still be schedulable: %+v, %v", turn, ok)
	}
	if s.Len() != 1 {
		t.Fatalf("Len = %d, want 1", s.Len())
	}
}

func TestShardSchedulerRetainAndIdleTTL(t *testing.T) {
	s := newTestScheduler(t, ShardPolicy{DefaultWeight: 1, MaxBatch: 1, IdleTTL: time.Minute})
	now := time.Unix(4000, 0).UTC()
	s.Observe([]string{"a", "b", "c"}, now)
	s.Retain(map[string]struct{}{"a": {}})
	if s.Len() != 1 {
		t.Fatalf("Len after retain = %d", s.Len())
	}
	// 空 shard 被移除后不会占用轮次。
	for range 5 {
		if turn, ok := s.Next(now, nil); !ok || turn.Key != "a" {
			t.Fatalf("turn = %+v, ok=%v", turn, ok)
		}
	}
	// IdleTTL 到期后自动淘汰。
	if turn, ok := s.Next(now.Add(2*time.Minute), nil); ok {
		t.Fatalf("stale shard should be pruned, got %+v", turn)
	}
	if s.Len() != 0 {
		t.Fatalf("Len = %d, want 0", s.Len())
	}
}

// TestShardSchedulerRetainRemovesAllDeadShards 覆盖 #381：Retain 必须检查
// 快照中的全部 shard，不能在遍历 s.order 时修改切片导致跳过后续死 shard。
func TestShardSchedulerRetainRemovesAllDeadShards(t *testing.T) {
	s := newTestScheduler(t, ShardPolicy{DefaultWeight: 1, MaxBatch: 1})
	now := time.Unix(5000, 0).UTC()
	s.Observe([]string{"a", "b", "c"}, now)
	s.Retain(map[string]struct{}{})
	if s.Len() != 0 {
		t.Fatalf("Len after Retain(empty) = %d, want 0; snapshot=%+v", s.Len(), s.Snapshot())
	}
	if len(s.Snapshot()) != 0 {
		t.Fatalf("Snapshot after Retain(empty) = %+v, want empty", s.Snapshot())
	}
}

// TestShardSchedulerPruneIdleRemovesAllExpired 覆盖 #381：PruneIdle 必须
// 移除所有过期 shard，混合 live/dead 时保持存活 shard 的相对顺序。
func TestShardSchedulerPruneIdleRemovesAllExpired(t *testing.T) {
	s := newTestScheduler(t, ShardPolicy{DefaultWeight: 1, MaxBatch: 1, IdleTTL: time.Minute})
	start := time.Unix(6000, 0).UTC()
	s.Observe([]string{"a", "b", "c"}, start)
	// 交错刷新 b（存活）：b 在 prune 前 50s 仍新鲜，a/c 已超过 60s TTL。
	s.Observe([]string{"b"}, start.Add(60*time.Second))
	pruneAt := start.Add(110 * time.Second)
	s.PruneIdle(pruneAt)
	snap := s.Snapshot()
	if s.Len() != 1 || len(snap) != 1 || snap[0].Key != "b" {
		t.Fatalf("after PruneIdle Len=%d snapshot=%+v, want only b", s.Len(), snap)
	}
	if turn, ok := s.Next(pruneAt, nil); !ok || turn.Key != "b" {
		t.Fatalf("Next after PruneIdle = %+v, %v; want b", turn, ok)
	}
}

func TestShardPolicyValidate(t *testing.T) {
	if err := (ShardPolicy{DefaultWeight: 1, MaxBatch: 1, IdleTTL: time.Second}).Validate(); err != nil {
		t.Fatalf("valid policy: %v", err)
	}
	bad := []ShardPolicy{
		{DefaultWeight: 0, MaxBatch: 1, IdleTTL: time.Second},
		{DefaultWeight: 1, MaxBatch: 0, IdleTTL: time.Second},
		{DefaultWeight: 1, MaxBatch: 1, IdleTTL: 0},
		{DefaultWeight: 1, Weights: map[string]int{"": 1}, MaxBatch: 1, IdleTTL: time.Second},
		{DefaultWeight: 1, Weights: map[string]int{"a": 0}, MaxBatch: 1, IdleTTL: time.Second},
	}
	for i, policy := range bad {
		if err := policy.Validate(); err == nil {
			t.Fatalf("bad policy %d should fail", i)
		}
	}
}
