package state

import (
	"slices"
	"time"
)

// defaultMemoryTTLMapLimit 是内存 TTL 表的硬上限；超限时优先清理过期项，
// 仍然超限则按插入顺序淘汰最旧条目，避免长期运行时无限增长。
const defaultMemoryTTLMapLimit = 4096

type expiryRecord struct {
	key     string
	expires time.Time
}

// expiryIndex 为 MemoryDedup/MemorySent 提供共享的过期回收与容量淘汰。
//
// 调用方必须持有各自的内存表锁。order 按写入顺序保存记录，用于 O(1)
// 均摊的过期判断和 FIFO 淘汰；map 仍是权威数据（与 #228 的 outbox 去重
// 标记回收思路一致）。
type expiryIndex struct {
	order    []expiryRecord
	earliest time.Time
	limit    int
}

func newExpiryIndex() expiryIndex {
	return expiryIndex{limit: defaultMemoryTTLMapLimit}
}

// sweep 在到达最早过期时间或表为空时清理所有过期项；正常写入路径只在
// 确有条目可能过期时做一次全量扫描，避免每次 Claim/Mark 都遍历整张表。
func (x *expiryIndex) sweep(entries map[string]time.Time, now time.Time) {
	if len(entries) == 0 {
		x.order = x.order[:0]
		x.earliest = time.Time{}
		return
	}
	if x.earliest.IsZero() {
		x.recomputeEarliest(entries)
	}
	if x.earliest.IsZero() || now.Before(x.earliest) {
		return
	}
	for key, expires := range entries {
		if !now.Before(expires) {
			delete(entries, key)
		}
	}
	x.compact(entries)
}

// mark 在写入 entries 后记录顺序；调用方负责先执行 sweep 与容量检查。
func (x *expiryIndex) mark(key string, expires time.Time) {
	x.order = append(x.order, expiryRecord{key: key, expires: expires})
	if x.earliest.IsZero() || expires.Before(x.earliest) {
		x.earliest = expires
	}
}

// ensureCapacity 为即将写入的新 key 腾出空间。调用方已持有 entries 并完成
// sweep；只在 key 尚不存在时调用，避免误淘汰仍有效的条目。
func (x *expiryIndex) ensureCapacity(entries map[string]time.Time, key string) {
	if _, exists := entries[key]; exists {
		return
	}
	if x.limit <= 0 {
		x.limit = defaultMemoryTTLMapLimit
	}
	if len(entries) < x.limit {
		return
	}
	need := len(entries) - x.limit + 1
	for need > 0 {
		if !x.evictOldest(entries) {
			break
		}
		need--
	}
}

// evictOldest 淘汰最早写入且仍是当前值的 key；过期/被覆盖的旧记录直接跳过。
func (x *expiryIndex) evictOldest(entries map[string]time.Time) bool {
	for len(x.order) > 0 {
		rec := x.order[0]
		x.order = x.order[1:]
		if expires, ok := entries[rec.key]; ok && expires.Equal(rec.expires) {
			delete(entries, rec.key)
			x.earliest = time.Time{}
			return true
		}
	}
	// 理论上 order 与 entries 同步；兜底避免表超过上限。
	for key := range entries {
		delete(entries, key)
		x.earliest = time.Time{}
		return true
	}
	return false
}

// remove 删除 key 后的索引维护；order 中的旧记录会在后续扫描时被跳过/压缩。
func (x *expiryIndex) remove(entries map[string]time.Time, key string) {
	delete(entries, key)
	if len(entries) == 0 {
		x.order = x.order[:0]
		x.earliest = time.Time{}
	}
}

// compact 按当前 entries 重建顺序并重新计算最早过期时间。
func (x *expiryIndex) compact(entries map[string]time.Time) {
	if len(entries) == 0 {
		x.order = x.order[:0]
		x.earliest = time.Time{}
		return
	}
	kept := make([]expiryRecord, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for i := len(x.order) - 1; i >= 0; i-- {
		rec := x.order[i]
		expires, ok := entries[rec.key]
		if !ok || !expires.Equal(rec.expires) {
			continue
		}
		if _, dup := seen[rec.key]; dup {
			continue
		}
		seen[rec.key] = struct{}{}
		kept = append(kept, rec)
	}
	slices.Reverse(kept)
	x.order = kept
	x.recomputeEarliest(entries)
}

func (x *expiryIndex) recomputeEarliest(entries map[string]time.Time) {
	var earliest time.Time
	for _, expires := range entries {
		if earliest.IsZero() || expires.Before(earliest) {
			earliest = expires
		}
	}
	x.earliest = earliest
}
