package state

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sort"
	"time"
)

// ChecksumEntries 计算记录集合的确定性校验和（排序后覆盖 namespace/key/value，
// 不包含绝对过期时间；TTL 语义通过 ExpiresAt 是否存在单独校验）。
func ChecksumEntries(entries []Entry) string {
	items := make([]Entry, len(entries))
	for i, entry := range entries {
		items[i] = Entry{Namespace: entry.Namespace, Key: entry.Key, Value: CloneValue(entry.Value)}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Key < items[j].Key
	})
	h := sha256.New()
	var lenBuf [8]byte
	writeBytes := func(b []byte) {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(b)
	}
	for _, item := range items {
		writeBytes([]byte(item.Namespace))
		writeBytes([]byte(item.Key))
		writeBytes(item.Value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// LiveEntries 返回在 now 时刻未过期的记录副本。
func LiveEntries(entries []Entry, now time.Time) []Entry {
	out := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		if entry.Expired(now) {
			continue
		}
		out = append(out, entry.Clone())
	}
	return out
}
