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
}

// NewMemorySent 创建内存 SentStore。
func NewMemorySent() *MemorySent {
	return &MemorySent{entries: make(map[string]time.Time), now: time.Now}
}

// Seen 报告 key 是否仍在 TTL 内。
func (m *MemorySent) Seen(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	expires, ok := m.entries[key]
	if !ok {
		return false, nil
	}
	if m.now().After(expires) {
		delete(m.entries, key)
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
	m.entries[key] = m.now().Add(ttl)
	m.mu.Unlock()
	return nil
}
