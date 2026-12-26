package effect

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestMemoryOutboxSoakBackpressureAndRecovery 覆盖单 shard 队列满时的背压与
// 恢复：worker 阻塞发送时填满 QueueSize=8 的队列，第 10 个入队必须返回
// ErrBackpressure；释放后全部 9 个效果完成发送、Pending 归零且内部队列清空。
func TestMemoryOutboxSoakBackpressureAndRecovery(t *testing.T) {
	// #729：bubble 内以通道屏障与 WaitIdle 验证背压恢复，leaktest 保留在外层。
	leaktest.Check(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		sendStarted := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
		var startedOnce sync.Once
		var sent atomic.Int32
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers:   1,
			QueueSize: 8,
			Send: func(context.Context, Effect) error {
				startedOnce.Do(func() { close(sendStarted) })
				<-release
				sent.Add(1)
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() {
			releaseSend()
			_ = o.Close(context.Background())
		}()

		if err := o.Enqueue(ctx, eff("inflight", "s")); err != nil {
			t.Fatalf("Enqueue inflight: %v", err)
		}
		select {
		case <-sendStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not start first send")
		}
		for i := range 8 {
			if err := o.Enqueue(ctx, eff(fmt.Sprintf("queued-%d", i), "s")); err != nil {
				t.Fatalf("Enqueue queued-%d: %v", i, err)
			}
		}
		if err := o.Enqueue(ctx, eff("overflow", "s")); !errors.Is(err, ErrBackpressure) {
			t.Fatalf("Enqueue overflow = %v, want ErrBackpressure", err)
		}
		o.mu.Lock()
		queueLen := len(o.queues["s"].items)
		pending := len(o.pending)
		o.mu.Unlock()
		if queueLen != 8 || pending != 9 {
			t.Fatalf("queue=%d pending=%d, want 8/9", queueLen, pending)
		}
		releaseSend()
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}
		if sent.Load() != 9 {
			t.Fatalf("sent = %d, want 9", sent.Load())
		}
		o.mu.Lock()
		queues, pendingMap, ready := len(o.queues), len(o.pending), len(o.ready)
		o.mu.Unlock()
		if queues != 0 || pendingMap != 0 || ready != 0 {
			t.Fatalf("post-drain queues=%d pending=%d ready=%d, want 0/0/0", queues, pendingMap, ready)
		}
	})
}

// TestMemoryOutboxSoakRetryAndDeadLetterBounds 覆盖批量重试与死信边界：
// 40 个效果中 8 个永久失败、部分成功前首次瞬时失败；MaxAttempts=3 时
// 永久失败键恰好尝试 3 次并各触发 1 次死信，其余成功各只投递 1 次，
// Pending 清零后可继续恢复入队。
func TestMemoryOutboxSoakRetryAndDeadLetterBounds(t *testing.T) {
	// #729：bubble 内验证批量重试/死信边界，leaktest 保留在外层。
	leaktest.Check(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var mu sync.Mutex
		attempts := make(map[string]int)
		var succeeded atomic.Int32
		deadKeys := make(chan string, 40)
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers:     4,
			QueueSize:   16,
			MaxAttempts: 3,
			RetryDelay:  0,
			Send: func(_ context.Context, e Effect) error {
				mu.Lock()
				attempts[e.DedupKey]++
				attempt := attempts[e.DedupKey]
				mu.Unlock()
				if e.DedupKey[:1] == "d" {
					return errors.New("permanent")
				}
				if attempt == 1 && e.DedupKey[:1] == "t" {
					return errors.New("transient")
				}
				succeeded.Add(1)
				return nil
			},
			OnDeadLetter: func(e Effect, _ error) {
				deadKeys <- e.DedupKey
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()

		const total = 40
		for i := range total {
			key := fmt.Sprintf("s-%02d", i)
			if i%5 == 0 {
				key = fmt.Sprintf("dead-%02d", i)
			} else if i%2 == 0 {
				key = fmt.Sprintf("t-%02d", i)
			}
			if err := o.Enqueue(ctx, eff(key, fmt.Sprintf("shard-%d", i%4))); err != nil {
				t.Fatalf("Enqueue(%s): %v", key, err)
			}
		}
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}
		dead := 0
		for range 8 {
			select {
			case <-deadKeys:
				dead++
			case <-time.After(5 * time.Second):
				t.Fatalf("dead letter callbacks = %d, want 8", dead)
			}
		}
		if dead != 8 || succeeded.Load() != 32 {
			t.Fatalf("dead=%d succeeded=%d, want 8/32", dead, succeeded.Load())
		}
		if err := o.Enqueue(ctx, eff("after", "shard-0")); err != nil {
			t.Fatalf("Enqueue after recovery: %v", err)
		}
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle after recovery: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		for i := range total {
			key := fmt.Sprintf("s-%02d", i)
			wantAttempts := 1
			if i%5 == 0 {
				key = fmt.Sprintf("dead-%02d", i)
				wantAttempts = 3
			} else if i%2 == 0 {
				key = fmt.Sprintf("t-%02d", i)
				wantAttempts = 2
			}
			if got := attempts[key]; got != wantAttempts {
				t.Fatalf("attempts[%s] = %d, want %d", key, got, wantAttempts)
			}
		}
		if o.Pending() != 0 {
			t.Fatalf("pending after recovery = %d, want 0", o.Pending())
		}
	})
}

// TestMemoryOutboxSoakDoneRetentionBounds 覆盖 DoneRetention 周期性淘汰：
// 使用 fake clock，每轮 40 个唯一 key 完成后推进时钟超过保留期并再次入队，
// 不变量：done/doneOrder 始终有界（过期项被驱逐）、过期 key 可重新发送、
// Pending 归零。
func TestMemoryOutboxSoakDoneRetentionBounds(t *testing.T) {
	leaktest.Check(t)
	ctx := context.Background()
	var clockNS atomic.Int64
	clockNS.Store(time.Unix(1000, 0).UTC().UnixNano())
	clock := func() time.Time { return time.Unix(0, clockNS.Load()).UTC() }
	var sent atomic.Int32
	o, err := newMemoryOutboxWithClock(ctx, OutboxConfig{
		Workers:       2,
		QueueSize:     128,
		DoneRetention: time.Minute,
		Send: func(context.Context, Effect) error {
			sent.Add(1)
			return nil
		},
	}, clock)
	if err != nil {
		t.Fatalf("newMemoryOutboxWithClock: %v", err)
	}
	t.Cleanup(func() { _ = o.Close(context.Background()) })

	const cycles = 5
	const batch = 40
	expectedSent := 0
	previousKey := ""
	trigger := 0
	for cycle := range cycles {
		for i := range batch {
			key := fmt.Sprintf("c%d-%d", cycle, i)
			if err := o.Enqueue(ctx, eff(key, "s")); err != nil {
				t.Fatalf("Enqueue(%s): %v", key, err)
			}
		}
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle cycle %d: %v", cycle, err)
		}
		expectedSent += batch
		if got := sent.Load(); got != int32(expectedSent) {
			t.Fatalf("cycle %d sent = %d, want %d", cycle, got, expectedSent)
		}
		o.mu.Lock()
		doneLen, orderLen := len(o.done), len(o.doneOrder)
		o.mu.Unlock()
		if doneLen > batch+2 || orderLen > batch+2 {
			t.Fatalf("cycle %d done=%d order=%d exceeds batch bound %d", cycle, doneLen, orderLen, batch+2)
		}

		clockNS.Add(int64(2 * time.Minute))
		if cycle > 0 {
			// 上一轮的 key 已过期，重新入队必须再次执行。
			if err := o.Enqueue(ctx, eff(previousKey, "s")); err != nil {
				t.Fatalf("Enqueue expired key %s: %v", previousKey, err)
			}
			expectedSent++
		}
		trigger++
		triggerKey := fmt.Sprintf("trigger-%d", trigger)
		if err := o.Enqueue(ctx, eff(triggerKey, "s")); err != nil {
			t.Fatalf("Enqueue(%s): %v", triggerKey, err)
		}
		expectedSent++
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle trigger %d: %v", trigger, err)
		}
		o.mu.Lock()
		doneLen, orderLen = len(o.done), len(o.doneOrder)
		o.mu.Unlock()
		if doneLen > 2 || orderLen > 2 {
			t.Fatalf("after expiry done=%d order=%d, want <=2", doneLen, orderLen)
		}
		previousKey = fmt.Sprintf("c%d-0", cycle)
	}
	if got := sent.Load(); got != int32(expectedSent) {
		t.Fatalf("total sent = %d, want %d", got, expectedSent)
	}
	if o.Pending() != 0 {
		t.Fatalf("pending = %d, want 0", o.Pending())
	}
}
