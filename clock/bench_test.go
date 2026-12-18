package clock

import (
	"testing"
	"time"
)

// BenchmarkSeededRandomParallel 测量共享 SeededRandom 在 8 并发 goroutine
// 下的吞吐与分配（目标：验证锁保护下无额外堆分配、可复现随机源可用于并发插件）。
func BenchmarkSeededRandomParallel(b *testing.B) {
	r := NewSeededRandom(1)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = r.IntN(1000)
		}
	})
}

// BenchmarkVirtualAdvanceManyTimers 测量一次性推进 1000 个定时器的调度开销
// （负载 1000 个并发定时器、单 goroutine 推进、目标为线性调度且无忙循环）。
func BenchmarkVirtualAdvanceManyTimers(b *testing.B) {
	start := time.Unix(0, 0).UTC()
	b.ReportAllocs()
	for range b.N {
		v := NewVirtual(start)
		for i := range 1000 {
			v.After(time.Duration(i+1) * time.Millisecond)
		}
		if err := v.Advance(time.Second); err != nil {
			b.Fatalf("Advance: %v", err)
		}
		if v.Pending() != 0 {
			b.Fatalf("pending = %d", v.Pending())
		}
	}
}
