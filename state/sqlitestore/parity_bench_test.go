package sqlitestore

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// BenchmarkParityStore 与 filestore 的写入放大对照：SQLite 每次 Put 只改一行。
func BenchmarkParityStore(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("Put/%d", n), func(b *testing.B) {
			s, err := Open(Config{Path: filepath.Join(b.TempDir(), "state.db")})
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			for i := 0; i < n; i++ {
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
			for i := 0; i < n; i++ {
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
