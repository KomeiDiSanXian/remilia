package state

import (
	"context"
	"strconv"
	"testing"
)

// BenchmarkParityMemory 测量内存 State Store 基础操作：单个 goroutine，
// 分别覆盖 Put/Get 32B 与 4KB 值以及 100 个 key 的 namespace 上 List(prefix,10)，
// 每次迭代测量值拷贝、map 查找/排序与锁开销（b.ReportAllocs）。
func BenchmarkParityMemory(b *testing.B) {
	ctx := context.Background()
	s := NewMemory()
	small := []byte("value-0123456789")
	large := make([]byte, 4096)
	for i := range large {
		large[i] = 'x'
	}
	b.Run("Put/32B", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := s.Put(ctx, "bench", "k", small); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Put/4KB", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := s.Put(ctx, "bench", "k", large); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Get/32B", func(b *testing.B) {
		if err := s.Put(ctx, "bench", "k", small); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := s.Get(ctx, "bench", "k"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Get/4KB", func(b *testing.B) {
		if err := s.Put(ctx, "bench", "k", large); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := s.Get(ctx, "bench", "k"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("List/100", func(b *testing.B) {
		for i := range 100 {
			if err := s.Put(ctx, "list", "key:"+strconv.Itoa(i), small); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := s.List(ctx, "list", "key:", 10); err != nil {
				b.Fatal(err)
			}
		}
	})
}
