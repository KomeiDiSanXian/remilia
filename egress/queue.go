package egress

import (
	"context"
	"sync"
)

// envelopeQueue 是单订阅的有界 FIFO 队列。
//
// push 从不阻塞：队列满时按 DropPolicy 丢弃并返回 dropped=true。pop 只在
// 队列为空且未关闭时等待 notify/closed/ctx；Close 会唤醒所有等待的 worker，
// 剩余项先排空再返回 false。
type envelopeQueue struct {
	mu       sync.Mutex
	items    []Delivery
	capacity int
	policy   DropPolicy
	closed   bool
	notify   chan struct{}
	done     chan struct{}
	// onPopWait 是包内测试观察点：pop 进入阻塞等待前调用；生产为 nil。
	onPopWait func()
}

func newEnvelopeQueue(capacity int, policy DropPolicy) *envelopeQueue {
	if capacity <= 0 {
		capacity = DefaultQueueSize
	}
	if !policy.Valid() {
		policy = DropOldest
	}
	return &envelopeQueue{
		capacity: capacity,
		policy:   policy,
		notify:   make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
}

// push 非阻塞入队；返回 dropped 表示发生丢弃，ok=false 表示队列已关闭
// （关闭竞态）或新项被丢弃。
func (q *envelopeQueue) push(item Delivery) (dropped, ok bool) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false, false
	}
	if len(q.items) >= q.capacity {
		if q.policy == DropNewest {
			q.mu.Unlock()
			return true, false
		}
		// drop_oldest：移除队首，再追加新项。容量通常很小，复制成本可忽略。
		copy(q.items, q.items[1:])
		q.items[len(q.items)-1] = Delivery{}
		q.items = q.items[:len(q.items)-1]
		dropped = true
	}
	q.items = append(q.items, item)
	q.mu.Unlock()
	q.signal()
	return dropped, true
}

// tryPush 仅在队列有空位时入队；不应用 DropPolicy，也不会丢弃队列中已有项。
//
// 返回 false 表示队列已满或已关闭，调用方应保留该条目（例如 requeue 导入
// 时留在 requeue 文件中），避免静默丢弃（#378）。
func (q *envelopeQueue) tryPush(item Delivery) bool {
	q.mu.Lock()
	if q.closed || len(q.items) >= q.capacity {
		q.mu.Unlock()
		return false
	}
	q.items = append(q.items, item)
	q.mu.Unlock()
	q.signal()
	return true
}

// pop 阻塞取队首；队列关闭且为空、或 ctx 取消时返回 false。
func (q *envelopeQueue) pop(ctx context.Context) (Delivery, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			item := q.items[0]
			q.items[0] = Delivery{}
			q.items = q.items[1:]
			q.mu.Unlock()
			return item, true
		}
		if q.closed {
			q.mu.Unlock()
			return Delivery{}, false
		}
		q.mu.Unlock()
		if ctx != nil && ctx.Err() != nil {
			return Delivery{}, false
		}
		if q.onPopWait != nil {
			q.onPopWait()
		}
		select {
		case <-q.notify:
		case <-q.done:
		case <-ctxDone(ctx):
			// Dispatcher 关闭超时：worker 立即退出，剩余项由 Close 写 DLQ，
			// 避免在已取消的 ctx 上继续重试。
			return Delivery{}, false
		}
	}
}

// ctxDone 返回 ctx.Done()；nil ctx 返回 nil channel（永不触发）。
func ctxDone(ctx context.Context) <-chan struct{} {
	if ctx == nil {
		return nil
	}
	return ctx.Done()
}

func (q *envelopeQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.done)
	}
	q.mu.Unlock()
	q.signal()
}

func (q *envelopeQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

func (q *envelopeQueue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}
