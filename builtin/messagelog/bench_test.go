package messagelog

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// benchStore 打开一个用于基准测试的后端（数据库/日文件在 b.TempDir 内）。
func benchStore(b *testing.B, backend string, now func() time.Time) historyStore {
	b.Helper()
	switch backend {
	case backendSQLite:
		st, err := newSQLiteStore(filepath.Join(b.TempDir(), "messages.db"), defaultRetentionDays, now)
		if err != nil {
			b.Fatalf("newSQLiteStore: %v", err)
		}
		return st
	default:
		st, err := newJSONLStore(b.TempDir(), defaultRetentionDays, now)
		if err != nil {
			b.Fatalf("newJSONLStore: %v", err)
		}
		return st
	}
}

// BenchmarkAppend 衡量单条追加的写放大（JSONL vs SQLite，纯文本与带附件）。
func BenchmarkAppend(b *testing.B) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, backend := range []string{backendJSONL, backendSQLite} {
		for _, tc := range []struct {
			name        string
			attachments []attachment
		}{
			{name: "text"},
			{name: "attachment", attachments: []attachment{
				{Type: "image", URL: "https://x/a.png", MIME: "image/png", Name: "a.png", Size: 1024},
			}},
		} {
			b.Run(backend+"/"+tc.name, func(b *testing.B) {
				st := benchStore(b, backend, func() time.Time { return base.Add(time.Hour) })
				defer func() { _ = st.Close() }()
				rec := record{
					Time: base, ChatID: "g1", UserID: "u1", Kind: "group_message",
					Direction: directionIn, Text: "benchmark message", Attachments: tc.attachments,
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					rec.EventID = "e" + strconv.Itoa(i)
					rec.Time = base.Add(time.Duration(i) * time.Second)
					if err := st.Append(context.Background(), rec); err != nil {
						b.Fatalf("Append: %v", err)
					}
				}
			})
		}
	}
}

// BenchmarkQuery 衡量带会话过滤与 limit 的查询（JSONL 只扫相关日文件，SQLite 走索引）。
func BenchmarkQuery(b *testing.B) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const seed = 500
	for _, backend := range []string{backendJSONL, backendSQLite} {
		b.Run(backend, func(b *testing.B) {
			st := benchStore(b, backend, func() time.Time { return base.Add(24 * time.Hour) })
			defer func() { _ = st.Close() }()
			for i := 0; i < seed; i++ {
				rec := record{
					Time:    base.Add(time.Duration(i) * time.Second),
					EventID: "seed-" + strconv.Itoa(i),
					ChatID:  "g" + strconv.Itoa(i%5),
					UserID:  "u" + strconv.Itoa(i%20),
					Kind:    "group_message",
					Text:    "seed message " + strconv.Itoa(i),
				}
				if err := st.Append(context.Background(), rec); err != nil {
					b.Fatalf("seed Append: %v", err)
				}
			}
			filter := queryFilter{ChatID: "g1", Since: base, Limit: defaultQueryLimit}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := st.Query(context.Background(), filter); err != nil {
					b.Fatalf("Query: %v", err)
				}
			}
		})
	}
}
