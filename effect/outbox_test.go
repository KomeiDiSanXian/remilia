package effect

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/trace"
)

func eff(key, shard string) Effect {
	return Effect{ID: key, DedupKey: key, ShardKey: shard, Action: ActionSend}
}

func waitTestSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

func cleanupMemoryOutbox(t *testing.T, o *MemoryOutbox) {
	t.Helper()
	t.Cleanup(func() { _ = o.Close(context.Background()) })
}

func TestOutboxDedupAndShardOrder(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var got []string
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers: 2,
		Send: func(_ context.Context, e Effect) error {
			mu.Lock()
			got = append(got, e.DedupKey)
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	cleanupMemoryOutbox(t, o)
	for _, key := range []string{"a", "b", "a"} {
		if err := o.Enqueue(ctx, eff(key, "s1")); err != nil {
			t.Fatalf("Enqueue(%s): %v", key, err)
		}
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got = %v, want [a b]", got)
	}
}

func TestOutboxRetry(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	var errorsSeen atomic.Int32
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers:     1,
		MaxAttempts: 3,
		Send: func(context.Context, Effect) error {
			if calls.Add(1) < 3 {
				return errors.New("transient")
			}
			return nil
		},
		OnError: func(Effect, error) { errorsSeen.Add(1) },
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	cleanupMemoryOutbox(t, o)
	if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if calls.Load() != 3 || errorsSeen.Load() != 2 {
		t.Fatalf("calls=%d errors=%d, want 3/2", calls.Load(), errorsSeen.Load())
	}
}

func TestOutboxDeadLetter(t *testing.T) {
	ctx := context.Background()
	var dead atomic.Int32
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers:     1,
		MaxAttempts: 2,
		Send:        func(context.Context, Effect) error { return errors.New("permanent") },
		OnDeadLetter: func(Effect, error) {
			dead.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	cleanupMemoryOutbox(t, o)
	if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if dead.Load() != 1 {
		t.Fatalf("dead letters = %d, want 1", dead.Load())
	}
}

func TestOutboxBackpressure(t *testing.T) {
	ctx := context.Background()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers:   1,
		QueueSize: 1,
		Send: func(context.Context, Effect) error {
			started <- struct{}{}
			<-release
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	cleanupMemoryOutbox(t, o)
	var releaseOnce sync.Once
	releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseSend)
	if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
		t.Fatalf("first Enqueue: %v", err)
	}
	<-started
	if err := o.Enqueue(ctx, eff("b", "s")); err != nil {
		t.Fatalf("second Enqueue: %v", err)
	}
	if err := o.Enqueue(ctx, eff("c", "s")); !errors.Is(err, ErrBackpressure) {
		t.Fatalf("third Enqueue = %v, want ErrBackpressure", err)
	}
	releaseSend()
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestOutboxCloseRejectsEnqueue(t *testing.T) {
	o, err := NewMemoryOutbox(context.Background(), OutboxConfig{
		Send: func(context.Context, Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	cleanupMemoryOutbox(t, o)
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := o.Enqueue(context.Background(), eff("a", "s")); !errors.Is(err, ErrOutboxClosed) {
		t.Fatalf("Enqueue after close = %v, want ErrOutboxClosed", err)
	}
}

// TestMemoryOutboxCloseAfterCancelWaits 覆盖 #284：取消生命周期 ctx 后
// stopLocked 会把 closed 置位；Close 仍必须等待在途 send 结束，不能立即返回。
// #729：迁移到 synctest 虚拟时钟与 Wait 同步，去重宽限定时器不再依赖真实时间。
func TestMemoryOutboxCloseAfterCancelWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan struct{})
		release := make(chan struct{})
		var sends, inFlight atomic.Int32
		var releaseOnce sync.Once
		releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
		var closeWaitOnce sync.Once
		closeWaiting := make(chan struct{})
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers: 1,
			Send: func(context.Context, Effect) error {
				sends.Add(1)
				inFlight.Add(1)
				close(started)
				<-release
				inFlight.Add(-1)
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
		o.onCloseWait = func() { closeWaitOnce.Do(func() { close(closeWaiting) }) }
		if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		waitTestSignal(t, "send start", started)
		cancel()
		// #229 的停止路径：取消后首次 Enqueue 会拒绝效果并置 closed（#284）。
		if err := o.Enqueue(context.Background(), eff("b", "s2")); !errors.Is(err, ErrOutboxClosed) {
			t.Fatalf("Enqueue after cancellation = %v, want ErrOutboxClosed", err)
		}
		waitTestSignal(t, "outbox closed after cancellation", o.closedCh)

		closeDone := make(chan error, 1)
		go func() { closeDone <- o.Close(context.Background()) }()
		waitTestSignal(t, "Close reaching in-flight wait", closeWaiting)
		synctest.Wait()
		select {
		case err := <-closeDone:
			t.Fatalf("Close returned before in-flight send finished: %v", err)
		default:
		}
		releaseSend()
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not return after the send finished")
		}
		if got := inFlight.Load(); got != 0 {
			t.Fatalf("in-flight sends = %d after Close, want 0", got)
		}
		sent := sends.Load()
		if err := o.Close(context.Background()); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if got := sends.Load(); got != sent {
			t.Fatalf("sends after Close = %d, want %d", got, sent)
		}
	})
}

// TestOutboxDoneRetention 覆盖 #228/#413：done 去重标记必须在保留窗口后过期，
// 否则进程长时间运行会无限增长；窗口内仍保持去重语义。测试使用 fake clock 与
// WaitIdle 同步，不依赖真实耗时或 time.Sleep，避免慢 runner 上的时序抖动。
func TestOutboxDoneRetention(t *testing.T) {
	ctx := context.Background()
	var sends atomic.Int32
	var clockNS atomic.Int64
	clockNS.Store(time.Unix(1000, 0).UTC().UnixNano())
	clock := func() time.Time { return time.Unix(0, clockNS.Load()).UTC() }

	o, err := newMemoryOutboxWithClock(ctx, OutboxConfig{
		Workers:       1,
		DoneRetention: time.Minute,
		Send: func(context.Context, Effect) error {
			sends.Add(1)
			return nil
		},
	}, clock)
	if err != nil {
		t.Fatalf("newMemoryOutboxWithClock: %v", err)
	}
	t.Cleanup(func() {
		if err := o.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle after first send: %v", err)
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("sends after first enqueue = %d, want 1", got)
	}

	// 保留窗口内重复入队必须在 Enqueue 内同步丢弃，不能产生第二次发送。
	if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
		t.Fatalf("duplicate Enqueue: %v", err)
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle after duplicate: %v", err)
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("sends within retention = %d, want 1", got)
	}
	o.mu.Lock()
	doneLen, orderLen := len(o.done), len(o.doneOrder)
	o.mu.Unlock()
	if doneLen != 1 || orderLen != 1 {
		t.Fatalf("done=%d order=%d within retention, want 1/1", doneLen, orderLen)
	}

	// 将 fake clock 推进到保留窗口之后：同一 DedupKey 可以再次入队并发送，
	// 同时惰性淘汰旧 done 标记，done map/order 仍只保留当前标记。
	clockNS.Add(int64(time.Minute + time.Nanosecond))
	if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
		t.Fatalf("Enqueue after retention: %v", err)
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle after second send: %v", err)
	}
	if got := sends.Load(); got != 2 {
		t.Fatalf("sends after retention = %d, want 2", got)
	}

	o.mu.Lock()
	doneLen, orderLen = len(o.done), len(o.doneOrder)
	o.mu.Unlock()
	if doneLen != 1 || orderLen != 1 {
		t.Fatalf("done=%d order=%d, want 1/1 after eviction", doneLen, orderLen)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestOutboxCancelDuringBackoffRejectsEnqueue 覆盖 #229：退避期间 ctx 被取消后，
// outbox 必须停止接收新效果并返回 ErrOutboxClosed，而不是留下永远不会被调度的
// running 队列、静默吞掉后续效果。
func TestOutboxCancelDuringBackoffRejectsEnqueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan struct{}, 1)
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers:     1,
			MaxAttempts: 5,
			RetryDelay:  time.Hour,
			Send: func(context.Context, Effect) error {
				select {
				case started <- struct{}{}:
				default:
				}
				return errors.New("transient")
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()
		if err := o.Enqueue(ctx, eff("a", "s1")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		waitTestSignal(t, "send start", started)
		cancel()

		waitTestSignal(t, "outbox closed after cancellation", o.closedCh)
		if err := o.Enqueue(context.Background(), eff("b", "s2")); !errors.Is(err, ErrOutboxClosed) {
			t.Fatalf("Enqueue after cancellation = %v, want ErrOutboxClosed", err)
		}

		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		if err := o.Close(closeCtx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestOutboxExpiredReplyNotRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var calls atomic.Int32
		dead := make(chan struct{}, 1)
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers:     1,
			MaxAttempts: 3,
			RetryDelay:  time.Millisecond,
			Send: func(context.Context, Effect) error {
				calls.Add(1)
				return ErrReplyWindowExpired
			},
			OnDeadLetter: func(Effect, error) {
				dead <- struct{}{}
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()
		if err := o.Enqueue(ctx, eff("x", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		select {
		case <-dead:
		case <-time.After(5 * time.Second):
			t.Fatal("dead-letter was not reported (deadlock guard)")
		}
		if calls.Load() != 1 {
			t.Fatalf("send calls = %d, want 1", calls.Load())
		}
		if got := o.ExpiredReplies(); got != 1 {
			t.Fatalf("expired replies = %d, want 1", got)
		}
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestOutboxFallbackActive(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	var fallback Effect
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers:     1,
		ReplyPolicy: ReplyPolicyFallbackActive,
		Send: func(_ context.Context, e Effect) error {
			if calls.Add(1) == 1 {
				return ErrReplyWindowExpired
			}
			fallback = e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	cleanupMemoryOutbox(t, o)
	e := eff("fallback", "s")
	e.ReplyTo = "passive"
	if err := o.Enqueue(ctx, e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if calls.Load() != 2 || fallback.ReplyTo != "" {
		t.Fatalf("calls=%d replyTo=%q", calls.Load(), fallback.ReplyTo)
	}
	if got := o.ExpiredReplies(); got != 0 {
		t.Fatalf("expired = %d, want 0", got)
	}
}

func TestOutboxSendInheritsTraceContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		traceID := trace.TraceID{1, 2, 3}
		spanID := trace.SpanID{4, 5, 6}
		spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    traceID,
			SpanID:     spanID,
			TraceFlags: trace.FlagsSampled,
		})
		enqueueCtx := trace.ContextWithSpanContext(ctx, spanCtx)

		got := make(chan trace.SpanContext, 1)
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers: 1,
			Send: func(sendCtx context.Context, _ Effect) error {
				got <- trace.SpanContextFromContext(sendCtx)
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()
		if err := o.Enqueue(enqueueCtx, eff("a", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		select {
		case sendCtx := <-got:
			if sendCtx.SpanID() != spanID || sendCtx.TraceID() != traceID {
				t.Fatalf("send span = %s/%s, want %s/%s", sendCtx.TraceID(), sendCtx.SpanID(), traceID, spanID)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for send")
		}
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

// TestMemoryOutboxWaitIdle 覆盖 drain 依赖的 pending 归零等待（#236）。
func TestMemoryOutboxWaitIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		var releaseOnce sync.Once
		releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers: 1,
			Send: func(context.Context, Effect) error {
				once.Do(func() { close(started) })
				<-release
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
		waiting := make(chan struct{})
		var waitingOnce sync.Once
		o.onWaitIdle = func() { waitingOnce.Do(func() { close(waiting) }) }
		if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		waitTestSignal(t, "send start", started)
		done := make(chan error, 1)
		go func() { done <- o.WaitIdle(context.Background()) }()
		waitTestSignal(t, "WaitIdle entering wait", waiting)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("WaitIdle returned before send finished: %v", err)
		default:
		}
		releaseSend()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("WaitIdle: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WaitIdle did not observe idle outbox")
		}
		if got := o.Pending(); got != 0 {
			t.Fatalf("Pending = %d, want 0", got)
		}
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

// TestMemoryOutboxWaitIdleContext 覆盖 ctx 取消返回错误（#236）。
func TestMemoryOutboxWaitIdleContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		var releaseOnce sync.Once
		releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers: 1,
			Send: func(context.Context, Effect) error {
				once.Do(func() { close(started) })
				<-release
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
		waiting := make(chan struct{})
		var waitingOnce sync.Once
		o.onWaitIdle = func() { waitingOnce.Do(func() { close(waiting) }) }
		if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		waitTestSignal(t, "send start", started)
		waitCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- o.WaitIdle(waitCtx) }()
		waitTestSignal(t, "WaitIdle entering wait", waiting)
		synctest.Wait()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("WaitIdle = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WaitIdle did not return after cancellation")
		}
		releaseSend()
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}
