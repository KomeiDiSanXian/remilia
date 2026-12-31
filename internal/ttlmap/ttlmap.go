// Package ttlmap 提供带过期时间与容量上限的键值缓存。
//
// 适配器用它保存交互回调票据（#275）与历史查询会话路由缓存（#908）：条目只在
// 限定窗口内有效，长跑进程不能让它无界增长；缓存必须并发安全，因为 Decode
// （写入）与 Encode/历史查询（读取）可能在不同 goroutine 上执行。
package ttlmap

import (
	"sync"
	"time"
)

const (
	defaultTTL = 15 * time.Minute
	defaultMax = 1024
)

type item struct {
	value   string
	expires time.Time
}

// Cache 是并发安全的 TTL 缓存；零值不可用，必须用 New 构造。
type Cache struct {
	mu    sync.Mutex
	now   func() time.Time
	ttl   time.Duration
	max   int
	items map[string]item
}

// New 创建缓存。ttl<=0 时取 15 分钟，max<=0 时取 1024，now 为 nil 时使用 time.Now。
// now 可注入假时钟，测试据此验证过期而不必等待真实时间（#275）。
func New(ttl time.Duration, max int, now func() time.Time) *Cache {
	if ttl <= 0 {
		ttl = defaultTTL
	}
	if max <= 0 {
		max = defaultMax
	}
	if now == nil {
		now = time.Now
	}
	return &Cache{now: now, ttl: ttl, max: max, items: make(map[string]item)}
}

// Put 写入键值，容量达到上限时先清理过期项，仍满则淘汰最早到期的一项，
// 保证缓存条目数始终不超过上限。
func (c *Cache) Put(key, value string) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	// 更新已存在的 key 不增加条目数，不得因为容量已满而淘汰其它条目（#888）。
	if _, exists := c.items[key]; !exists && len(c.items) >= c.max {
		c.pruneLocked(now)
		for len(c.items) >= c.max {
			if !c.evictSoonestLocked() {
				break
			}
		}
	}
	c.items[key] = item{value: value, expires: now.Add(c.ttl)}
}

// Get 返回未过期的值；命中过期条目时顺带删除并返回空串。
func (c *Cache) Get(key string) string {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[key]
	if !ok {
		return ""
	}
	if !now.Before(it.expires) {
		delete(c.items, key)
		return ""
	}
	return it.value
}

// Len 返回当前未过期条目数，用于诊断与回归测试。
func (c *Cache) Len() int {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)
	return len(c.items)
}

func (c *Cache) pruneLocked(now time.Time) {
	for key, it := range c.items {
		if !now.Before(it.expires) {
			delete(c.items, key)
		}
	}
}

func (c *Cache) evictSoonestLocked() bool {
	var (
		oldestKey string
		oldest    time.Time
		found     bool
	)
	for key, it := range c.items {
		if !found || it.expires.Before(oldest) {
			oldestKey, oldest, found = key, it.expires, true
		}
	}
	if !found {
		return false
	}
	delete(c.items, oldestKey)
	return true
}
