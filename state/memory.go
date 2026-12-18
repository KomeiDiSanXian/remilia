package state

import (
	"bytes"
	"context"
	"sort"
	"sync"
	"time"
)

// listSweepLimit 限制单次 List 顺带清理的过期条目数，避免超大 namespace 拖慢读请求。
const listSweepLimit = 128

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

// NewMemoryWithClock 创建使用指定时钟的内存 Store，供确定性 TTL 测试/回放使用。
//
// now 为 nil 时回退到 time.Now；生产代码通常使用 NewMemory。
func NewMemoryWithClock(now func() time.Time) *Memory {
	if now == nil {
		now = time.Now
	}
	return newMemoryWithClock(now)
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
	if err := ValidateKey(namespace, key); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.getLocked(namespace, key)
	if !ok {
		return nil, ErrNotFound
	}
	return CloneValue(e.value), nil
}

// Put 写入 key，支持 TTL。
func (m *Memory) Put(ctx context.Context, namespace, key string, value []byte, opts ...Opt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateKey(namespace, key); err != nil {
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
	e := memoryEntry{value: CloneValue(value)}
	if o.ttl > 0 {
		e.expires = m.now().Add(o.ttl)
	}
	m.data[namespace][key] = e
	return nil
}

// CAS 比较并交换；old 为 nil 时表示“key 不存在则创建”。
//
// 期望值不匹配是正常结果，返回 (false, nil)；只有上下文/存储错误才返回 error。
// 修复 #230：与 filestore/sqlitestore/redisstore 统一 CAS 失败语义。
func (m *Memory) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	return m.cas(ctx, namespace, key, old, new, 0, false)
}

// CASWithTTL 实现 state.TTLCAS：CAS 成功时用 ttl 刷新过期时间（修复 #279）。
// ttl <= 0 时保留当前 TTL，与 CAS 行为一致。
func (m *Memory) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return m.cas(ctx, namespace, key, old, new, ttl, ttl > 0)
}

func (m *Memory) cas(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration, refresh bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := ValidateKey(namespace, key); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.getLocked(namespace, key)
	if !ok {
		if old != nil {
			return false, nil
		}
		if m.data[namespace] == nil {
			m.data[namespace] = make(map[string]memoryEntry)
		}
		e := memoryEntry{value: CloneValue(new)}
		if refresh && ttl > 0 {
			e.expires = m.now().Add(ttl)
		}
		m.data[namespace][key] = e
		return true, nil
	}
	if old == nil || !bytes.Equal(current.value, old) {
		return false, nil
	}
	current.value = CloneValue(new)
	if refresh && ttl > 0 {
		current.expires = m.now().Add(ttl)
	}
	m.data[namespace][key] = current
	return true, nil
}

// Delete 删除 key；不存在也返回 nil。
func (m *Memory) Delete(ctx context.Context, namespace, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateKey(namespace, key); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data[namespace], key)
	return nil
}

// DeleteIf 实现 state.CondDelete：仅当当前值等于 old 时删除（修复 #279）。
func (m *Memory) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := ValidateKey(namespace, key); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.getLocked(namespace, key)
	if !ok || !bytes.Equal(current.value, old) {
		return false, nil
	}
	delete(m.data[namespace], key)
	return true, nil
}

// List 返回前缀匹配的 key，按字典序排序。
//
// 修复 #195：List 顺带清理过期的 entry（单次最多 listSweepLimit 条），
// 避免只读路径上的 namespace 无限增长；Get 的过期删除语义保持不变。
func (m *Memory) List(ctx context.Context, namespace, prefix string, limit int) ([]KV, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	entries := m.data[namespace]
	swept := 0
	for key, e := range entries {
		if swept >= listSweepLimit {
			break
		}
		if !e.expires.IsZero() && !now.Before(e.expires) {
			delete(entries, key)
			swept++
		}
	}
	if len(entries) == 0 {
		delete(m.data, namespace)
	}
	keys := make([]string, 0, len(entries))
	for key, e := range entries {
		if !e.expires.IsZero() && !now.Before(e.expires) {
			// 达到清理上限时可能仍有少量过期项，继续过滤但不返回。
			continue
		}
		if len(prefix) == 0 || len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]KV, 0, len(keys))
	for _, key := range keys {
		out = append(out, KV{Key: key, Value: CloneValue(m.data[namespace][key].value)})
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
