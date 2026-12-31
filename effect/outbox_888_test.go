package effect

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// 回归 #888：Close 打断重试退避时必须把在途效果按终端失败记账（死信），
// 并清理 pending，保证 Pending/WaitIdle 进入一致终态而不是静默丢弃。
func TestMemoryOutboxCloseDuringBackoffAccountsPending888(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		sendErr := errors.New("transient-888")
		firstAttempt := make(chan struct{}, 1)
		nextAttempt := make(chan struct{}, 1)
		var retryCalls atomic.Int32
		deadEffects := make(chan Effect, 1)
		deadErrs := make(chan error, 1)

		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers:     1,
			MaxAttempts: 5,
			RetryDelay:  time.Hour,
			Send: func(_ context.Context, e Effect) error {
				switch e.DedupKey {
				case "retry-888":
					retryCalls.Add(1)
					firstAttempt <- struct{}{}
					return sendErr
				case "next-888":
					nextAttempt <- struct{}{}
					return nil
				default:
					return errors.New("unexpected effect: " + e.DedupKey)
				}
			},
			OnDeadLetter: func(e Effect, err error) {
				deadEffects <- e
				deadErrs <- err
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()

		idleWaiting := make(chan struct{})
		var idleOnce sync.Once
		o.onWaitIdle = func() { idleOnce.Do(func() { close(idleWaiting) }) }

		if err := o.Enqueue(ctx, eff("retry-888", "s-888")); err != nil {
			t.Fatalf("Enqueue retry-888: %v", err)
		}
		waitTestSignal(t, "retry first attempt", firstAttempt)
		// worker 已阻塞在虚拟时钟的 1h 重试退避等待中。
		synctest.Wait()
		if err := o.Enqueue(ctx, eff("next-888", "s-888")); err != nil {
			t.Fatalf("Enqueue next-888: %v", err)
		}

		waitCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		idleDone := make(chan error, 1)
		go func() { idleDone <- o.WaitIdle(waitCtx) }()
		waitTestSignal(t, "WaitIdle blocking", idleWaiting)

		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-idleDone:
			if err != nil {
				t.Fatalf("WaitIdle after Close = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WaitIdle hung after Close (deadlock guard)")
		}
		select {
		case <-nextAttempt:
		default:
			t.Fatal("queued effect was not processed during Close drain")
		}
		if got := retryCalls.Load(); got != 1 {
			t.Fatalf("retry send calls after Close = %d, want 1", got)
		}
		if got := o.Pending(); got != 0 {
			t.Fatalf("Pending after Close = %d, want 0", got)
		}
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle after Close = %v, want nil", err)
		}
		select {
		case e := <-deadEffects:
			if e.DedupKey != "retry-888" {
				t.Fatalf("dead-lettered effect = %q, want retry-888", e.DedupKey)
			}
		default:
			t.Fatal("OnDeadLetter was not called for backoff-aborted effect")
		}
		select {
		case err := <-deadErrs:
			if !errors.Is(err, sendErr) {
				t.Fatalf("dead-letter error = %v, want %v", err, sendErr)
			}
		default:
			t.Fatal("dead-letter error was not reported")
		}
		// 重复 Close 幂等，关闭后拒绝新效果。
		if err := o.Close(ctx); err != nil {
			t.Fatalf("repeated Close = %v, want nil", err)
		}
		if err := o.Enqueue(ctx, eff("after-close-888", "s-888")); !errors.Is(err, ErrOutboxClosed) {
			t.Fatalf("Enqueue after Close = %v, want ErrOutboxClosed", err)
		}
	})
}

// 回归 #888：Close 打断退避时同一 shard 与其它 shard 的排队重试项也必须
// 逐个按终端失败记账，不能留下 pending。
func TestMemoryOutboxCloseDuringBackoffAccountsAllQueuedRetries888(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		sendErr := errors.New("transient-queued-888")
		started := make(chan struct{}, 4)
		dead := make(chan Effect, 4)
		var sends atomic.Int32

		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers:     1,
			MaxAttempts: 3,
			RetryDelay:  time.Hour,
			Send: func(_ context.Context, _ Effect) error {
				sends.Add(1)
				started <- struct{}{}
				return sendErr
			},
			OnDeadLetter: func(e Effect, _ error) {
				dead <- e
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()

		if err := o.Enqueue(ctx, eff("r1-888", "s1-888")); err != nil {
			t.Fatalf("Enqueue r1: %v", err)
		}
		waitTestSignal(t, "r1 first attempt", started)
		synctest.Wait()
		if err := o.Enqueue(ctx, eff("r2-888", "s1-888")); err != nil {
			t.Fatalf("Enqueue r2: %v", err)
		}
		if err := o.Enqueue(ctx, eff("r3-888", "s2-888")); err != nil {
			t.Fatalf("Enqueue r3: %v", err)
		}

		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := sends.Load(); got != 3 {
			t.Fatalf("send attempts after Close = %d, want 3", got)
		}
		if got := o.Pending(); got != 0 {
			t.Fatalf("Pending after Close = %d, want 0", got)
		}
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle after Close = %v", err)
		}
		got := map[string]int{}
		for range 3 {
			select {
			case e := <-dead:
				got[e.DedupKey]++
			default:
				t.Fatal("missing dead-letter callback for queued retry")
			}
		}
		for _, key := range []string{"r1-888", "r2-888", "r3-888"} {
			if got[key] != 1 {
				t.Fatalf("dead-letter counts = %v, want each queued effect once", got)
			}
		}
	})
}

// 回归 #888：多 worker 并发退避时 Close 仍必须清空所有 pending，
// 且不得遗留阻塞的后台 goroutine。
func TestMemoryOutboxCloseDuringBackoffConcurrentShards888(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		const workers = 4
		sendErr := errors.New("transient-concurrent-888")
		started := make(chan struct{}, workers)
		dead := make(chan Effect, workers)
		var sends atomic.Int32

		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers:     workers,
			MaxAttempts: 3,
			RetryDelay:  time.Hour,
			Send: func(_ context.Context, _ Effect) error {
				sends.Add(1)
				started <- struct{}{}
				return sendErr
			},
			OnDeadLetter: func(e Effect, _ error) {
				dead <- e
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()

		for i := range workers {
			key := "c" + string(rune('a'+i)) + "-888"
			shard := "shard-" + string(rune('a'+i)) + "-888"
			if err := o.Enqueue(ctx, eff(key, shard)); err != nil {
				t.Fatalf("Enqueue %s: %v", key, err)
			}
		}
		for range workers {
			waitTestSignal(t, "concurrent retry attempt", started)
		}
		synctest.Wait()

		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := o.Pending(); got != 0 {
			t.Fatalf("Pending after concurrent Close = %d, want 0", got)
		}
		if got := sends.Load(); got != workers {
			t.Fatalf("send attempts = %d, want %d", got, workers)
		}
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle after concurrent Close = %v", err)
		}
		if got := len(dead); got != workers {
			t.Fatalf("dead-letter callbacks = %d, want %d", got, workers)
		}
	})
}
