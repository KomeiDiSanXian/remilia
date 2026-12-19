package effect

import (
	"context"
	"testing"
)

// TestMemoryOutboxWaitIdleReturnsAfterQueueCleanup668 回归 #668：最后一项完成时
// 必须在广播 WaitIdle 之前清理空 shard 队列，避免 WaitIdle 返回后仍残留空队列。
func TestMemoryOutboxWaitIdleReturnsAfterQueueCleanup668(t *testing.T) {
	ctx := context.Background()
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers:   1,
		QueueSize: 4,
		Send:      func(context.Context, Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	t.Cleanup(func() { _ = o.Close(context.Background()) })

	observed := -1
	o.onComplete = func() {
		if len(o.pending) == 0 {
			observed = len(o.queues)
		}
	}
	if err := o.Enqueue(ctx, eff("last-668", "shard-668")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	if observed != 0 {
		t.Fatalf("#668 completion hook observed queues=%d, want 0", observed)
	}
	o.mu.Lock()
	queues, pending, ready := len(o.queues), len(o.pending), len(o.ready)
	o.mu.Unlock()
	if queues != 0 || pending != 0 || ready != 0 {
		t.Fatalf("post-WaitIdle queues=%d pending=%d ready=%d, want 0/0/0", queues, pending, ready)
	}
}
