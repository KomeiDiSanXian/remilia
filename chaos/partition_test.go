package chaos

import (
	"context"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
)

type failHook struct {
	fail atomic.Bool
}

func (h *failHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return next(ctx, network, addr)
	}
}

func (h *failHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.fail.Load() {
			return errors.New("simulated network partition")
		}
		return next(ctx, cmd)
	}
}

func (h *failHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if h.fail.Load() {
			return errors.New("simulated network partition")
		}
		return next(ctx, cmds)
	}
}

func TestOutboxSurvivesRedisPartition(t *testing.T) {
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping outbox partition test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	hook := &failHook{}
	client.AddHook(hook)
	defer client.Close()

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: testutil.UniqueName(t, "partition-")}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := client.Keys(cleanup, "{a:"+account.Key()+"}:*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanup, keys...).Err()
		}
	}()

	var calls atomic.Int32
	entered := make(chan struct{})
	errs := make(chan error, 8)
	o, err := redisoutbox.Open(context.Background(), redisoutbox.Config{
		Account:        account,
		Client:         client,
		InstanceID:     "node-partition",
		PollInterval:   20 * time.Millisecond,
		RetryDelay:     10 * time.Millisecond,
		MaxRetryDelay:  20 * time.Millisecond,
		ShardQueueSize: 16,
		OnError: func(_ effect.Effect, err error) {
			select {
			case errs <- err:
			default:
			}
		},
		Send: func(context.Context, effect.Effect) error {
			if calls.Add(1) == 1 {
				// The send fails, then Redis disappears while the outbox is
				// recording the failure. The effect must stay in the list.
				hook.fail.Store(true)
				close(entered)
				return errors.New("platform unavailable")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		hook.fail.Store(false)
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = o.Close(closeCtx)
	})
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := o.Enqueue(context.Background(), effect.Effect{
		ID:       "part-1",
		DedupKey: "effect:part-1",
		ShardKey: effect.MakeShardKey(account, "chat"),
		Epoch:    1,
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "chat"},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first send did not run")
	}
	// 等待 outbox 在 Redis 不可用时实际进入失败记录路径（不依赖固定 sleep）。
	select {
	case <-errs:
	case <-time.After(10 * time.Second):
		t.Fatal("outbox did not report failure recording during partition")
	}
	hook.fail.Store(false)

	waitFor(t, "outbox recovers and commits after Redis partition", func() bool {
		return o.Stats().Committed == 1
	})
	if got := o.Stats(); got.Committed != 1 {
		t.Fatalf("effect was lost across partition: %+v calls=%d", got, calls.Load())
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := o.Close(closeCtx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Close: %v", err)
	}
}
