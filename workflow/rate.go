package workflow

import (
	"sort"
	"strconv"
	"sync"
	"time"
)

type rateEntry struct {
	window  int64
	count   int
	seen    time.Time
	expires time.Time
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

// allow 按 rate key + window 独立维护固定窗口计数，并返回是否未超过 limit。
// 同一 key 的不同窗口使用不同条目，互不覆盖（#890）。
func (t *rateTracker) allow(key string, limit int, window time.Duration, now time.Time) bool {
	if t == nil || limit <= 0 || window <= 0 {
		return true
	}
	windowNanos := window.Nanoseconds()
	nowNanos := now.UnixNano()
	bucket := nowNanos / windowNanos
	rem := nowNanos % windowNanos
	if rem < 0 {
		rem += windowNanos
	}
	expires := now.Add(window - time.Duration(rem))
	entryKey := key + "\x00" + strconv.FormatInt(windowNanos, 10)
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.entries[entryKey]
	if entry.window != bucket || entry.expires.IsZero() || !now.Before(entry.expires) {
		entry = rateEntry{window: bucket, expires: expires}
	}
	entry.count++
	entry.seen = now
	t.entries[entryKey] = entry
	if len(t.entries) > t.maxKeys {
		t.pruneLocked(now)
	}
	return entry.count <= limit
}

func (t *rateTracker) pruneLocked(now time.Time) {
	// 先按每个条目自己的窗口到期时间删除过期项；仍超限时按最近使用时间
	// （再按 key）淘汰最旧项，保证确定性。
	for key, entry := range t.entries {
		if !now.Before(entry.expires) {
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
