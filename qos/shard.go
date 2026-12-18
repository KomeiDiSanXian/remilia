package qos

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
)

// ShardPolicy 是 outbox shard 公平调度策略。
//
// 语义与 Config 的对应字段一致；单独抽出是为了让 effect/redisoutbox 不依赖
// 入口配额字段。
type ShardPolicy struct {
	DefaultWeight int
	Weights       map[string]int
	MaxBatch      int
	IdleTTL       time.Duration
}

// Normalize 返回填充默认值后的副本。
func (p ShardPolicy) Normalize() ShardPolicy {
	if p.DefaultWeight <= 0 {
		p.DefaultWeight = DefaultWeight
	}
	if p.MaxBatch <= 0 {
		p.MaxBatch = DefaultMaxBatch
	}
	if p.IdleTTL <= 0 {
		p.IdleTTL = DefaultShardIdleTTL
	}
	if len(p.Weights) > 0 {
		weights := make(map[string]int, len(p.Weights))
		maps.Copy(weights, p.Weights)
		p.Weights = weights
	}
	return p
}

// Validate 校验策略。
func (p ShardPolicy) Validate() error {
	if p.DefaultWeight <= 0 || p.DefaultWeight > 1000 {
		return fmt.Errorf("qos: shard default weight must be between 1 and 1000, got %d", p.DefaultWeight)
	}
	for key, weight := range p.Weights {
		if strings.TrimSpace(key) == "" {
			return errors.New("qos: shard weight key must not be empty")
		}
		if weight <= 0 || weight > 1000 {
			return fmt.Errorf("qos: shard weight %q must be between 1 and 1000, got %d", key, weight)
		}
	}
	if p.MaxBatch <= 0 {
		return fmt.Errorf("qos: shard max batch must be > 0, got %d", p.MaxBatch)
	}
	if p.IdleTTL <= 0 {
		return fmt.Errorf("qos: shard idle ttl must be > 0, got %s", p.IdleTTL)
	}
	return nil
}

// Weight 返回 shard 的权重。
//
// 先查完整 shard key（tenant/platform/account/chat/<chatID>），再查最后一段
// chat ID；都没有时返回 DefaultWeight。这样运维可以直接写 chat ID。
func (p ShardPolicy) Weight(key string) int {
	if weight, ok := p.Weights[key]; ok {
		return weight
	}
	if i := strings.LastIndexByte(key, '/'); i >= 0 && i+1 < len(key) {
		if weight, ok := p.Weights[key[i+1:]]; ok {
			return weight
		}
	}
	if p.DefaultWeight > 0 {
		return p.DefaultWeight
	}
	return DefaultWeight
}

// ShardTurn 是一次可执行的 shard 调度结果。
type ShardTurn struct {
	Key string `json:"key"`
	// Batch 是本轮最多处理的效果数。
	Batch int `json:"batch"`
	// Weight 是调度时使用的权重。
	Weight int `json:"weight"`
}

// ShardScheduler 是跨 shard 的平滑加权轮询（smooth weighted round-robin）。
//
// 公平性：
//   - 在可调度集合稳定、权重为 w_i 时，任意连续 sum(w_i) 次 Next 中每个 shard
//     恰好被选中 w_i 次（SWRR 的经典性质）；
//   - 因此一个就绪 shard 的等待上界是 sum(w_i) 次选择，每次选择最多处理
//     MaxBatch 条效果，即等待上界为 sum(w_i)*MaxBatch 条效果；
//   - 被 skip（in-flight/退避）的 shard 不累计 credit，不会在恢复后获得突发
//     补偿；空 shard 通过 Remove/Retain 移出集合，不占用轮次。
//
// 调度器不感知队列深度：调用方只 Observe 当前 active 的 shard，空 shard 由
// outbox 的 emptyShardScript 从 active 集合移除，并在 Retain/Remove 时同步。
type ShardScheduler struct {
	policy ShardPolicy

	mu     sync.Mutex
	order  []string
	shards map[string]*shardState
}

type shardState struct {
	key     string
	weight  int
	current int
	// lastSeen 是最近一次 Observe 的时间；超过 IdleTTL 会被 PruneIdle 淘汰。
	lastSeen time.Time
	// lastUsed 是最近一次被调度的实际时间。
	lastUsed time.Time
}

// NewShardScheduler 创建调度器；策略先 Normalize 再 Validate。
func NewShardScheduler(policy ShardPolicy) (*ShardScheduler, error) {
	policy = policy.Normalize()
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	return &ShardScheduler{
		policy: policy,
		shards: make(map[string]*shardState),
	}, nil
}

// Policy 返回规范化后的策略。
func (s *ShardScheduler) Policy() ShardPolicy { return s.policy }

// Observe 注册/刷新一批 active shard。
func (s *ShardScheduler) Observe(keys []string, now time.Time) {
	if len(keys) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range keys {
		if key == "" {
			continue
		}
		if st := s.shards[key]; st != nil {
			st.lastSeen = now
			continue
		}
		w := s.policy.Weight(key)
		s.shards[key] = &shardState{key: key, weight: w, lastSeen: now}
		s.order = append(s.order, key)
	}
}

// Next 返回下一个应调度的 shard。
//
// skip 在当前 set 中过滤不可调度的 shard（in-flight、退避未到期等）；nil 表示
// 全部可调度。没有可调度 shard 时返回 ok=false，且不改变任何 credit。
func (s *ShardScheduler) Next(now time.Time, skip func(string) bool) (ShardTurn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneIdleLocked(now)
	eligible := make([]*shardState, 0, len(s.order))
	total := 0
	for _, key := range s.order {
		st := s.shards[key]
		if st == nil {
			continue
		}
		if skip != nil && skip(key) {
			continue
		}
		eligible = append(eligible, st)
		total += st.weight
	}
	if len(eligible) == 0 {
		return ShardTurn{}, false
	}
	// 只给本轮真正可调度的 shard 加 credit；否则退避中的 shard 会攒下
	// 大量 credit，恢复后连续占用 worker。
	for _, st := range eligible {
		st.current += st.weight
	}
	var best *shardState
	for _, st := range eligible {
		if best == nil || st.current > best.current {
			best = st
		}
	}
	best.current -= total
	best.lastUsed = now
	return ShardTurn{Key: best.key, Batch: s.policy.MaxBatch, Weight: best.weight}, true
}

// Remove 把一个 shard 移出调度集合（例如 outbox 确认队列已空）。
func (s *ShardScheduler) Remove(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(key)
}

// Retain 只保留 live 中的 shard；用于一次完整 active 扫描结束后清理已消失项。
//
// #381：先按快照重建 kept slice 并一次性赋值，不能在 range s.order 时经 removeLocked
// 修改底层切片，否则 range 仍按旧长度/旧内容遍历，部分死 shard 会被跳过。
func (s *ShardScheduler) Retain(live map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]string, 0, len(s.order))
	for _, key := range s.order {
		if _, ok := live[key]; ok {
			if _, exists := s.shards[key]; exists {
				kept = append(kept, key)
			}
			continue
		}
		delete(s.shards, key)
	}
	s.order = kept
}

// PruneIdle 淘汰超过 IdleTTL 没有被 Observe 的 shard。
func (s *ShardScheduler) PruneIdle(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneIdleLocked(now)
}

func (s *ShardScheduler) pruneIdleLocked(now time.Time) {
	if s.policy.IdleTTL <= 0 {
		return
	}
	// #381：用新 slice 收集存活 shard 后一次性赋值，避免边 range 边 removeLocked。
	kept := make([]string, 0, len(s.order))
	for _, key := range s.order {
		st := s.shards[key]
		if st == nil {
			continue
		}
		if now.Sub(st.lastSeen) > s.policy.IdleTTL {
			delete(s.shards, key)
			continue
		}
		kept = append(kept, key)
	}
	s.order = kept
}

func (s *ShardScheduler) removeLocked(key string) {
	if _, ok := s.shards[key]; !ok {
		return
	}
	delete(s.shards, key)
	for i, existing := range s.order {
		if existing == key {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// Len 返回当前调度集合大小。
func (s *ShardScheduler) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.shards)
}

// ShardSnapshot 是可观测的 shard 调度状态。
type ShardSnapshot struct {
	Key      string    `json:"key"`
	Weight   int       `json:"weight"`
	Credit   int       `json:"credit"`
	LastSeen time.Time `json:"last_seen"`
	LastUsed time.Time `json:"last_used"`
}

// Snapshot 返回调度集合快照（按注册顺序）。
func (s *ShardScheduler) Snapshot() []ShardSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ShardSnapshot, 0, len(s.order))
	for _, key := range s.order {
		st := s.shards[key]
		if st == nil {
			continue
		}
		out = append(out, ShardSnapshot{
			Key:      st.key,
			Weight:   st.weight,
			Credit:   st.current,
			LastSeen: st.lastSeen,
			LastUsed: st.lastUsed,
		})
	}
	return out
}
