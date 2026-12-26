package effect

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// testRateLimitedError 避免测试直接 import transport（transport 依赖 effect，会形成测试导入环）。
type testRateLimitedError struct{ after time.Duration }

func (e *testRateLimitedError) Error() string             { return "rate limited" }
func (e *testRateLimitedError) RetryAfter() time.Duration { return e.after }

func TestMemoryOutboxRunsShardsInParallel(t *testing.T) {
	// #729：synctest bubble 验证跨 shard 并行启动，释放闸门用 defer+Once 保证失败路径解锁。
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		started := make(chan string, 2)
		release := make(chan struct{})
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers: 2,
			Send: func(_ context.Context, e Effect) error {
				started <- e.ShardKey
				<-release
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		var releaseOnce sync.Once
		releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
		defer func() {
			releaseSend()
			_ = o.Close(context.Background())
		}()
		if err := o.Enqueue(ctx, eff("a", "s1")); err != nil {
			t.Fatalf("Enqueue a: %v", err)
		}
		if err := o.Enqueue(ctx, eff("b", "s2")); err != nil {
			t.Fatalf("Enqueue b: %v", err)
		}
		got := map[string]bool{}
		for range 2 {
			select {
			case shard := <-started:
				got[shard] = true
			case <-time.After(5 * time.Second):
				t.Fatalf("both shards did not start concurrently; started=%v", got)
			}
		}
		releaseSend()
		if !got["s1"] || !got["s2"] {
			t.Fatalf("started shards = %v, want s1 and s2", got)
		}
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestMemoryOutboxRecoversSendPanic(t *testing.T) {
	ctx := context.Background()
	errCh := make(chan error, 4)
	deadCh := make(chan error, 4)
	var sent []string
	var mu sync.Mutex
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers:     1,
		MaxAttempts: 1,
		Send: func(_ context.Context, e Effect) error {
			if e.DedupKey == "boom" {
				panic("send exploded")
			}
			mu.Lock()
			sent = append(sent, e.DedupKey)
			mu.Unlock()
			return nil
		},
		OnError: func(_ Effect, err error) { errCh <- err },
		OnDeadLetter: func(_ Effect, err error) {
			deadCh <- err
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	cleanupMemoryOutbox(t, o)
	if err := o.Enqueue(ctx, eff("boom", "s")); err != nil {
		t.Fatalf("Enqueue boom: %v", err)
	}
	if err := o.Enqueue(ctx, eff("ok", "s")); err != nil {
		t.Fatalf("Enqueue ok: %v", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-errCh:
		if !strings.Contains(err.Error(), "panic") || !strings.Contains(err.Error(), "send exploded") {
			t.Fatalf("OnError = %v, want recovered panic", err)
		}
	default:
		t.Fatal("OnError was not called for send panic")
	}
	select {
	case err := <-deadCh:
		if !strings.Contains(err.Error(), "send exploded") {
			t.Fatalf("OnDeadLetter = %v, want panic detail", err)
		}
	default:
		t.Fatal("OnDeadLetter was not called for send panic")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 || sent[0] != "ok" {
		t.Fatalf("sent = %v, want [ok] (worker must survive panic)", sent)
	}
}

func TestMemoryOutboxRetryAfterPrecedence(t *testing.T) {
	cases := []struct {
		name       string
		retryDelay time.Duration
		sendErr    error
		wantDelay  time.Duration
	}{
		{
			name:       "retry-after-larger",
			retryDelay: 10 * time.Second,
			sendErr:    &testRateLimitedError{after: 90 * time.Second},
			wantDelay:  90 * time.Second,
		},
		{
			name:       "retry-delay-larger",
			retryDelay: 5 * time.Second,
			sendErr:    &testRateLimitedError{after: 100 * time.Millisecond},
			wantDelay:  5 * time.Second,
		},
		{
			name:       "plain-error",
			retryDelay: 7 * time.Second,
			sendErr:    errors.New("transient"),
			wantDelay:  7 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var calls atomic.Int32
			o, err := NewMemoryOutbox(ctx, OutboxConfig{
				Workers:     1,
				MaxAttempts: 3,
				RetryDelay:  tc.retryDelay,
				Send: func(context.Context, Effect) error {
					if calls.Add(1) == 1 {
						return tc.sendErr
					}
					return nil
				},
			})
			if err != nil {
				t.Fatalf("NewMemoryOutbox: %v", err)
			}
			cleanupMemoryOutbox(t, o)
			delays := make(chan time.Duration, 4)
			o.waitRetry = func(_ context.Context, _ <-chan struct{}, d time.Duration) bool {
				delays <- d
				return true
			}
			if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			if err := o.Close(ctx); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if calls.Load() != 2 {
				t.Fatalf("send calls = %d, want 2 (retry succeeded)", calls.Load())
			}
			select {
			case got := <-delays:
				if got != tc.wantDelay {
					t.Fatalf("retry delay = %s, want %s", got, tc.wantDelay)
				}
			default:
				t.Fatal("waitRetry was not called")
			}
		})
	}
}

func TestMemoryOutboxCloseDuringBackoffDoesNotHang(t *testing.T) {
	// #729：synctest bubble 下验证 Close 唤醒退避等待，不依赖真实时间。
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		started := make(chan struct{}, 1)
		backoffEntered := make(chan struct{}, 1)
		var calls atomic.Int32
		o, err := NewMemoryOutbox(ctx, OutboxConfig{
			Workers:     1,
			MaxAttempts: 5,
			RetryDelay:  time.Hour,
			Send: func(context.Context, Effect) error {
				if calls.Add(1) == 1 {
					started <- struct{}{}
				}
				return errors.New("transient")
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()
		o.waitRetry = func(waitCtx context.Context, stop <-chan struct{}, _ time.Duration) bool {
			select {
			case backoffEntered <- struct{}{}:
			default:
			}
			select {
			case <-waitCtx.Done():
				return false
			case <-stop:
				return false
			}
		}
		if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		waitTestSignal(t, "send start", started)
		waitTestSignal(t, "retry backoff", backoffEntered)
		// worker 已进入重试退避等待；Close 通过 close 信号唤醒它，无需等待 RetryDelay。
		done := make(chan error, 1)
		go func() { done <- o.Close(context.Background()) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Close error = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Close hung in retry backoff (deadlock guard)")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("send calls after Close = %d, want 1 (no retry after close)", got)
		}
	})
}

func TestMemoryOutboxInvalidConfigAndEnqueueValidation(t *testing.T) {
	ctx := context.Background()
	if _, err := NewMemoryOutbox(ctx, OutboxConfig{}); err == nil {
		t.Fatal("missing Send should fail")
	}
	if _, err := NewMemoryOutbox(ctx, OutboxConfig{
		Send:        func(context.Context, Effect) error { return nil },
		ReplyPolicy: ReplyPolicy("bogus"),
	}); err == nil {
		t.Fatal("invalid ReplyPolicy should fail")
	}
	// nil ctx 必须被接受为 Background。
	var nilCtx context.Context
	o, err := NewMemoryOutbox(nilCtx, OutboxConfig{
		Workers: 1,
		Send:    func(context.Context, Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox(nil ctx): %v", err)
	}
	t.Cleanup(func() { _ = o.Close(context.Background()) })

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := o.Enqueue(canceled, eff("a", "s")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Enqueue(canceled) = %v, want context.Canceled", err)
	}
	if err := o.Enqueue(ctx, Effect{ID: "x", DedupKey: "x"}); err == nil {
		t.Fatal("Enqueue without ShardKey should fail")
	}
	if err := o.Enqueue(ctx, Effect{ShardKey: "s"}); err == nil {
		t.Fatal("Enqueue without DedupKey/ID should fail")
	}
	if got := o.Pending(); got != 0 {
		t.Fatalf("Pending after rejected Enqueues = %d, want 0", got)
	}
}

func TestMemoryOutboxFallsBackToIDForDedup(t *testing.T) {
	ctx := context.Background()
	var sends atomic.Int32
	seen := make(chan string, 2)
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers: 1,
		Send: func(_ context.Context, e Effect) error {
			sends.Add(1)
			seen <- e.ID
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	cleanupMemoryOutbox(t, o)
	e := Effect{ID: "id-only", ShardKey: "s", Action: ActionSend}
	if err := o.Enqueue(ctx, e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := o.Enqueue(ctx, e); err != nil {
		t.Fatalf("duplicate Enqueue: %v", err)
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("sends = %d, want 1 (ID fallback dedup)", got)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
