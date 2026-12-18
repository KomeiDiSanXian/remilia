package effect

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// BenchmarkMemoryOutboxSend 测量 MemoryOutbox 稳态效果发送管道：单个
// goroutine，1 个 worker、无操作 Send、每个唯一 DedupKey 入队后 WaitIdle，
// 测量 Enqueue、按 shard 排队、worker 调度、done 去重标记与 WaitIdle 唤醒的
// 端到端成本（同步屏障包含在测量对象内）。
func BenchmarkMemoryOutboxSend(b *testing.B) {
	ctx := context.Background()
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers:   1,
		QueueSize: 8,
		Send:      func(context.Context, Effect) error { return nil },
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = o.Close(context.Background()) })
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := "bench-" + strconv.Itoa(i)
		if err := o.Enqueue(ctx, Effect{
			ID:       key,
			DedupKey: key,
			ShardKey: "s",
			Action:   ActionSend,
		}); err != nil {
			b.Fatal(err)
		}
		if err := o.WaitIdle(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMemoryOutboxEnqueueDedup 测量重复 DedupKey 的在途去重快路径：
// 单个 goroutine，已发送并处于 DoneRetention 内的同一 key 反复 Enqueue，
// 测量 done 校验、驱逐检查与锁开销（worker 不参与）。
func BenchmarkMemoryOutboxEnqueueDedup(b *testing.B) {
	ctx := context.Background()
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers:       1,
		DoneRetention: 24 * time.Hour,
		Send:          func(context.Context, Effect) error { return nil },
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = o.Close(context.Background()) })
	e := Effect{ID: "dup", DedupKey: "dup", ShardKey: "s", Action: ActionSend}
	if err := o.Enqueue(ctx, e); err != nil {
		b.Fatal(err)
	}
	if err := o.WaitIdle(ctx); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := o.Enqueue(ctx, e); err != nil {
			b.Fatal(err)
		}
	}
}
