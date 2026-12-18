package filestore

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// BenchmarkParityStore 测量持久化 KV 的写入放大：单个 goroutine，关闭 Sync，
// namespace 预置 10/100/1000 个 19B key；每次迭代测量单 key 更新 Put 或单 key
// Get（含整文件快照重写/JSON 编码与解码）的延迟和分配（b.ReportAllocs）。
// filestore 每次 Put 都会重写整个 namespace 文件，成本随 namespace 大小线性增长。
func BenchmarkParityStore(b *testing.B) {
	ctx := context.Background()
	noSync := false
	// 10000 is omitted here because seeding via Put is O(N²); the report's
	// 10k number was measured separately with the same benchmark body.
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("Put/%d", n), func(b *testing.B) {
			s, err := Open(Config{Dir: filepath.Join(b.TempDir(), "state"), Sync: &noSync})
			if err != nil {
				b.Fatal(err)
			}
			for i := range n {
				key := fmt.Sprintf("key:%06d", i)
				if err := s.Put(ctx, "bench", key, []byte("value-0123456789"), state.WithTTL(0)); err != nil {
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
			s, err := Open(Config{Dir: filepath.Join(b.TempDir(), "state"), Sync: &noSync})
			if err != nil {
				b.Fatal(err)
			}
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
