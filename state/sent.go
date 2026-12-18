package state

import (
	"context"
	"sync"
	"time"
)

// MemorySent 是进程内 SentStore；重启后丢失，只用于 standalone/最佳努力去重。
type MemorySent struct {
	mu      sync.Mutex
	entries map[string]time.Time
	now     func() time.Time
	index   expiryIndex
}

// NewMemorySent 创建内存 SentStore。
func NewMemorySent() *MemorySent {
	return newMemorySentWithClock(time.Now)
}

func newMemorySentWithClock(now func() time.Time) *MemorySent {
	return &MemorySent{
		entries: make(map[string]time.Time),
		now:     now,
		index:   newExpiryIndex(),
	}
}

// Seen 报告 key 是否仍在 TTL 内。
//
// #352：读取路径也会回收已过期条目，避免 MemorySent 只删被查询的 key。
func (m *MemorySent) Seen(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.index.sweep(m.entries, now)
	expires, ok := m.entries[key]
	if !ok {
		return false, nil
	}
	if !now.Before(expires) {
		m.index.remove(m.entries, key)
		return false, nil
	}
	return true, nil
}

// Mark 记录 key 到 TTL 之后。
func (m *MemorySent) Mark(_ context.Context, key string, ttl time.Duration) error {
	if ttl <= 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.index.sweep(m.entries, now)
	m.index.ensureCapacity(m.entries, key)
	expires := now.Add(ttl)
	m.entries[key] = expires
	m.index.mark(key, expires)
	return nil
}
