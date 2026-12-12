package state

import (
	"bytes"
	"context"
	"sort"
	"sync"
	"time"
)

type memoryEntry struct {
	value   []byte
	expires time.Time
}

// Memory 是线程安全的内存 StateStore，仅用于单机/M0。
type Memory struct {
	mu   sync.Mutex
	now  func() time.Time
	data map[string]map[string]memoryEntry
}

// NewMemory 创建内存 Store。
func NewMemory() *Memory {
	return newMemoryWithClock(time.Now)
}

func newMemoryWithClock(now func() time.Time) *Memory {
	return &Memory{
		now:  now,
		data: make(map[string]map[string]memoryEntry),
	}
}

// Get 读取 key；过期视为不存在。
func (m *Memory) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.getLocked(namespace, key)
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), e.value...), nil
}

// Put 写入 key，支持 TTL。
func (m *Memory) Put(ctx context.Context, namespace, key string, value []byte, opts ...Opt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var o putOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data[namespace] == nil {
		m.data[namespace] = make(map[string]memoryEntry)
	}
	e := memoryEntry{value: append([]byte(nil), value...)}
	if o.ttl > 0 {
		e.expires = m.now().Add(o.ttl)
	}
	m.data[namespace][key] = e
	return nil
}

// CAS 比较并交换；old 为 nil 时表示“key 不存在则创建”。
func (m *Memory) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.getLocked(namespace, key)
	if !ok {
		if old != nil {
			return false, ErrCASMismatch
		}
		if m.data[namespace] == nil {
			m.data[namespace] = make(map[string]memoryEntry)
		}
		m.data[namespace][key] = memoryEntry{value: append([]byte(nil), new...)}
		return true, nil
	}
	if old == nil || !bytes.Equal(current.value, old) {
		return false, ErrCASMismatch
	}
	current.value = append([]byte(nil), new...)
	m.data[namespace][key] = current
	return true, nil
}

// Delete 删除 key；不存在也返回 nil。
func (m *Memory) Delete(ctx context.Context, namespace, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data[namespace], key)
	return nil
}

// List 返回前缀匹配的 key，按字典序排序。
func (m *Memory) List(ctx context.Context, namespace, prefix string, limit int) ([]KV, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	keys := make([]string, 0, len(m.data[namespace]))
	for key, e := range m.data[namespace] {
		if e.expires.IsZero() || now.Before(e.expires) {
			if len(prefix) == 0 || len(key) >= len(prefix) && key[:len(prefix)] == prefix {
				keys = append(keys, key)
			}
		}
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]KV, 0, len(keys))
	for _, key := range keys {
		out = append(out, KV{Key: key, Value: append([]byte(nil), m.data[namespace][key].value...)})
	}
	return out, nil
}

func (m *Memory) getLocked(namespace, key string) (memoryEntry, bool) {
	e, ok := m.data[namespace][key]
	if !ok {
		return memoryEntry{}, false
	}
	if !e.expires.IsZero() && !m.now().Before(e.expires) {
		delete(m.data[namespace], key)
		return memoryEntry{}, false
	}
	return e, true
}
