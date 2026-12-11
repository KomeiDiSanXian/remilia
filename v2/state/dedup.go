package state

import (
	"context"
	"errors"
	"sync"
	"time"
)

var (
	// ErrEmptyDedupKey 表示去重键为空。
	ErrEmptyDedupKey = errors.New("state: empty dedup key")
	// ErrInvalidTTL 表示去重 TTL 非正。
	ErrInvalidTTL = errors.New("state: invalid dedup ttl")
)

// DedupStore 是处理阶段的幂等 claim。
//
// Claim 在 Append 之后调用；true 表示首次处理，false 表示别人已 claim。
type DedupStore interface {
	Claim(ctx context.Context, key string, ttl time.Duration) (bool, error)
	Release(ctx context.Context, key string) error
}

// MemoryDedup 是线程安全的进程内 DedupStore，仅用于单机/M0。
type MemoryDedup struct {
	mu   sync.Mutex
	now  func() time.Time
	seen map[string]time.Time
}

// NewMemoryDedup 创建内存 DedupStore。
func NewMemoryDedup() *MemoryDedup {
	return newMemoryDedupWithClock(time.Now)
}

func newMemoryDedupWithClock(now func() time.Time) *MemoryDedup {
	return &MemoryDedup{
		now:  now,
		seen: make(map[string]time.Time),
	}
}

// Claim 尝试占用 key；true 表示首次，false 表示已被占用且未过期。
func (m *MemoryDedup) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if key == "" {
		return false, ErrEmptyDedupKey
	}
	if ttl <= 0 {
		return false, ErrInvalidTTL
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if expires, ok := m.seen[key]; ok && now.Before(expires) {
		return false, nil
	}
	m.seen[key] = now.Add(ttl)
	return true, nil
}

// Release 释放 key，允许重新 claim。
func (m *MemoryDedup) Release(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.seen, key)
	return nil
}
