package state

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"
)

var (
	// ErrEmptyDedupKey 表示去重键为空。
	ErrEmptyDedupKey = errors.New("state: empty dedup key")
	// ErrInvalidTTL 表示去重 TTL 非正。
	ErrInvalidTTL = errors.New("state: invalid dedup ttl")
)

// ClaimState 是 worker-side dedup claim 的生命周期状态（#886）。
type ClaimState string

const (
	// ClaimStateInProgress 表示某个 worker 已在处理该 receipt，尚未得到终态。
	ClaimStateInProgress ClaimState = "in_progress"
	// ClaimStateDone 表示该 receipt 已成功完成，重复投递可直接提交 spool 而无需重跑 handler。
	ClaimStateDone ClaimState = "done"
	// ClaimStateFailed 表示上一次处理失败，receipt 仍待重放，下一次 claim 可重新执行。
	ClaimStateFailed ClaimState = "failed"
)

// ClaimResult 是 ClaimStatus 的原子结果。
type ClaimResult struct {
	// Acquired 表示调用方获得本次处理权（首次 claim 或此前 failed 的 claim 重试）。
	Acquired bool
	// State 是本次调用后/观察到的 claim 状态。
	State ClaimState
}

// DedupStore 是处理阶段的幂等 claim。
//
// Claim 在 Append 之后调用；true 表示首次处理，false 表示别人已 claim。
type DedupStore interface {
	Claim(ctx context.Context, key string, ttl time.Duration) (bool, error)
	Release(ctx context.Context, key string) error
}

// ClaimStatusStore 是 DedupStore 的可选状态扩展（#886）。
//
// 实现必须保持 Claim/Release 的既有语义，并让 ClaimStatus 原子地区分
// in_progress/done/failed。Runtime 在存储实现该接口时仅在 done 状态提交
// spool；未实现该接口的旧 DedupStore 仍可通过 Claim/Release 工作，但
// Claim=false 会被保守视为 in_progress（不提交 spool）。
type ClaimStatusStore interface {
	DedupStore
	ClaimStatus(ctx context.Context, key string, ttl time.Duration) (ClaimResult, error)
	MarkClaimDone(ctx context.Context, key string, ttl time.Duration) error
	MarkClaimFailed(ctx context.Context, key string, ttl time.Duration) error
}

// ClaimKey 构造带 lease epoch 的 claim 键。
//
// 重放必须使用当前 epoch；不能用死亡实例仍存活的 claim 抑制新 owner。
func ClaimKey(receipt string, epoch uint64) string {
	return receipt + "/" + strconv.FormatUint(epoch, 10)
}

// MemoryDedup 是线程安全的进程内 DedupStore，仅用于单机/M0。
type MemoryDedup struct {
	mu     sync.Mutex
	now    func() time.Time
	seen   map[string]time.Time
	states map[string]ClaimState
	index  expiryIndex
}

// NewMemoryDedup 创建内存 DedupStore。
func NewMemoryDedup() *MemoryDedup {
	return newMemoryDedupWithClock(time.Now)
}

func newMemoryDedupWithClock(now func() time.Time) *MemoryDedup {
	return &MemoryDedup{
		now:    now,
		seen:   make(map[string]time.Time),
		states: make(map[string]ClaimState),
		index:  newExpiryIndex(),
	}
}

func validateClaim(ctx context.Context, key string, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if key == "" {
		return ErrEmptyDedupKey
	}
	if ttl <= 0 {
		return ErrInvalidTTL
	}
	return nil
}

// pruneStatesLocked 清理已随 seen 过期/淘汰的状态记录；调用方必须持有 m.mu。
func (m *MemoryDedup) pruneStatesLocked() {
	if len(m.states) <= len(m.seen) {
		return
	}
	for key := range m.states {
		if _, ok := m.seen[key]; !ok {
			delete(m.states, key)
		}
	}
}

// setClaimLocked 写入记录与过期索引；调用方必须持有 m.mu。
func (m *MemoryDedup) setClaimLocked(key string, expires time.Time, claimState ClaimState) {
	if m.states == nil {
		m.states = make(map[string]ClaimState)
	}
	if _, exists := m.seen[key]; !exists {
		m.index.ensureCapacity(m.seen, key)
		m.pruneStatesLocked()
	}
	m.seen[key] = expires
	m.states[key] = claimState
	m.index.mark(key, expires)
}

// Claim 尝试占用 key；true 表示首次或失败后重试，false 表示已被占用且未过期。
//
// #352：Claim 会回收已过期记录并限制表大小，避免长期运行后 map 无限增长。
func (m *MemoryDedup) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	result, err := m.ClaimStatus(ctx, key, ttl)
	if err != nil {
		return false, err
	}
	return result.Acquired, nil
}

// ClaimStatus 原子地尝试占用 key 并返回 claim 状态（#886）。
//
// 不存在/已过期/此前 failed 时占用为 in_progress 并返回 Acquired=true；
// in_progress/done 返回原状态且 Acquired=false。
func (m *MemoryDedup) ClaimStatus(ctx context.Context, key string, ttl time.Duration) (ClaimResult, error) {
	if err := validateClaim(ctx, key, ttl); err != nil {
		return ClaimResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.index.sweep(m.seen, now)
	m.pruneStatesLocked()
	if expires, ok := m.seen[key]; ok {
		if now.Before(expires) {
			claimState := m.states[key]
			if claimState == "" {
				claimState = ClaimStateInProgress
			}
			if claimState != ClaimStateFailed {
				return ClaimResult{Acquired: false, State: claimState}, nil
			}
			m.setClaimLocked(key, now.Add(ttl), ClaimStateInProgress)
			return ClaimResult{Acquired: true, State: ClaimStateInProgress}, nil
		}
		m.index.remove(m.seen, key)
		delete(m.states, key)
	}
	m.setClaimLocked(key, now.Add(ttl), ClaimStateInProgress)
	return ClaimResult{Acquired: true, State: ClaimStateInProgress}, nil
}

// MarkClaimDone 标记 handler 已成功完成并刷新 dedup 终态 TTL（#886）。
func (m *MemoryDedup) MarkClaimDone(ctx context.Context, key string, ttl time.Duration) error {
	if err := validateClaim(ctx, key, ttl); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.index.sweep(m.seen, now)
	m.pruneStatesLocked()
	m.setClaimLocked(key, now.Add(ttl), ClaimStateDone)
	return nil
}

// MarkClaimFailed 标记 handler 失败使 receipt 保持可重试（#886）。
func (m *MemoryDedup) MarkClaimFailed(ctx context.Context, key string, ttl time.Duration) error {
	if err := validateClaim(ctx, key, ttl); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.index.sweep(m.seen, now)
	m.pruneStatesLocked()
	m.setClaimLocked(key, now.Add(ttl), ClaimStateFailed)
	return nil
}

// Release 释放 key，允许重新 claim。
func (m *MemoryDedup) Release(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.index.remove(m.seen, key)
	delete(m.states, key)
	return nil
}
