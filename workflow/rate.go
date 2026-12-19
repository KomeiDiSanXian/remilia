package workflow

import (
	"sort"
	"sync"
	"time"
)

type rateEntry struct {
	window int64
	count  int
	seen   time.Time
}

type rateTracker struct {
	mu      sync.Mutex
	entries map[string]rateEntry
	maxKeys int
}

func newRateTracker(maxKeys int) *rateTracker {
	if maxKeys <= 0 {
		maxKeys = DefaultLimits().MaxRateKeys
	}
	return &rateTracker{entries: make(map[string]rateEntry), maxKeys: maxKeys}
}

// allow 在固定窗口内计数并返回是否未超过 limit。
func (t *rateTracker) allow(key string, limit int, window time.Duration, now time.Time) bool {
	if t == nil || limit <= 0 || window <= 0 {
		return true
	}
	windowNanos := window.Nanoseconds()
	bucket := now.UnixNano() / windowNanos
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.entries[key]
	if entry.window != bucket {
		entry = rateEntry{window: bucket}
	}
	entry.count++
	entry.seen = now
	t.entries[key] = entry
	if len(t.entries) > t.maxKeys {
		t.pruneLocked(bucket)
	}
	return entry.count <= limit
}

func (t *rateTracker) pruneLocked(currentBucket int64) {
	// 先删除过期窗口，仍超限时按最近使用时间（再按 key）淘汰最旧项，保证确定性。
	for key, entry := range t.entries {
		if entry.window != currentBucket {
			delete(t.entries, key)
		}
	}
	if len(t.entries) <= t.maxKeys {
		return
	}
	keys := make([]string, 0, len(t.entries))
	for key := range t.entries {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := t.entries[keys[i]], t.entries[keys[j]]
		if !a.seen.Equal(b.seen) {
			return a.seen.Before(b.seen)
		}
		return keys[i] < keys[j]
	})
	for _, key := range keys[:len(keys)-t.maxKeys] {
		delete(t.entries, key)
	}
}

func (t *rateTracker) reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.entries)
	t.mu.Unlock()
}

func (t *rateTracker) setMaxKeys(maxKeys int) {
	if t == nil || maxKeys <= 0 {
		return
	}
	t.mu.Lock()
	t.maxKeys = maxKeys
	if len(t.entries) > maxKeys {
		keys := make([]string, 0, len(t.entries))
		for key := range t.entries {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys[:len(keys)-maxKeys] {
			delete(t.entries, key)
		}
	}
	t.mu.Unlock()
}
