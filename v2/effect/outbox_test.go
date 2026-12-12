package effect

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func eff(key, shard string) Effect {
	return Effect{ID: key, DedupKey: key, ShardKey: shard, Action: ActionSend}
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
	close(release)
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
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := o.Enqueue(context.Background(), eff("a", "s")); !errors.Is(err, ErrOutboxClosed) {
		t.Fatalf("Enqueue after close = %v, want ErrOutboxClosed", err)
	}
	time.Sleep(time.Millisecond)
}

func TestOutboxExpiredReplyNotRetried(t *testing.T) {
	ctx := context.Background()
	var calls, dead atomic.Int32
	o, err := NewMemoryOutbox(ctx, OutboxConfig{
		Workers:     1,
		MaxAttempts: 3,
		RetryDelay:  time.Millisecond,
		Send: func(context.Context, Effect) error {
			calls.Add(1)
			return ErrReplyWindowExpired
		},
		OnDeadLetter: func(Effect, error) {
			dead.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	if err := o.Enqueue(ctx, eff("x", "s")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && dead.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if dead.Load() != 1 {
		t.Fatalf("dead-letter = %d, want 1", dead.Load())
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
