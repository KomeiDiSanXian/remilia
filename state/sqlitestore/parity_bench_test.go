package sqlitestore

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// BenchmarkParityStore 与 filestore 的写入放大对照：单个 goroutine，namespace
// 预置 10/100/1000/10000 个 19B key；每次迭代测量单 key Put 或 Get（SQLite
// 单行写入/读取 + 查询）的延迟与分配（b.ReportAllocs）。
func BenchmarkParityStore(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("Put/%d", n), func(b *testing.B) {
			s, err := Open(Config{Path: filepath.Join(b.TempDir(), "state.db")})
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			for i := range n {
				key := fmt.Sprintf("key:%06d", i)
				if err := s.Put(ctx, "bench", key, []byte("value-0123456789")); err != nil {
					b.Fatal(err)
				}
			}
			value := []byte("value-0123456789")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := s.Put(ctx, "bench", "key:000000", value); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("Get/%d", n), func(b *testing.B) {
			s, err := Open(Config{Path: filepath.Join(b.TempDir(), "state.db")})
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			for i := range n {
				key := fmt.Sprintf("key:%06d", i)
				if err := s.Put(ctx, "bench", key, []byte("value-0123456789")); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.Get(ctx, "bench", "key:000000"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
