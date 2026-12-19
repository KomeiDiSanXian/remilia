package app

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
)

// TestNodeRedisOutboxFailoverDeliversPendingEffect646 回归 #646：
// 合法的 ha.mode=node + Redis outbox 配置在 owner 切换后必须交付旧 owner
// 尚未提交的 pending effect。Redis 部分由 REDIS_URL 门控；未设置时显式 skip。
func TestNodeRedisOutboxFailoverDeliversPendingEffect646(t *testing.T) {
	cfg, err := ParseConfig([]byte(`version: 1
state: {backend: redis, addr: "redis.internal:6379"}
ha:
  mode: node
  profile: strict
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"]}
  spool: {backend: redis, addr: "redis.internal:6379"}
  outbox: {backend: redis, addr: "redis.internal:6379"}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`))
	if err != nil {
		t.Fatalf("node+Redis config rejected: %v", err)
	}
	if cfg.HA.Mode != "node" || cfg.HA.Outbox.Backend != "redis" {
		t.Fatalf("node config = mode:%q outbox:%q, want node/redis", cfg.HA.Mode, cfg.HA.Outbox.Backend)
	}

	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping node+Redis outbox failover test (env-gated)")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = client.Ping(pingCtx).Err()
	pingCancel()
	if err != nil {
		t.Fatalf("Ping REDIS_URL: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: testutil.UniqueName(t, "node-failover-")}
	prefix := "{a:" + account.Key() + "}:ob:"
	ctx := context.Background()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := client.Keys(cleanup, prefix+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanup, keys...).Err()
		}
		_ = client.Close()
	})

	entered := make(chan struct{}, 1)
	ownerA, err := redisoutbox.Open(ctx, redisoutbox.Config{
		Account:      account,
		Client:       client,
		InstanceID:   "node-a",
		PollInterval: 5 * time.Millisecond,
		Send: func(sendCtx context.Context, _ effect.Effect) error {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-sendCtx.Done()
			return sendCtx.Err()
		},
	})
	if err != nil {
		t.Fatalf("Open owner A: %v", err)
	}
	t.Cleanup(func() { _ = ownerA.Close(context.Background()) })
	ownerA.SetEpoch(1)
	if err := ownerA.Start(ctx); err != nil {
		t.Fatalf("Start owner A: %v", err)
	}
	pending := effect.Effect{
		ID:       "failover-1",
		DedupKey: "effect:failover-1",
		ShardKey: effect.MakeShardKey(account, "chat-1"),
		Epoch:    1,
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "chat-1"},
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pending"}}},
	}
	if err := ownerA.Enqueue(ctx, pending); err != nil {
		t.Fatalf("owner A Enqueue: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("owner A did not start sending pending effect (deadlock guard)")
	}
	// 模拟 owner A 崩溃/失租：Close 取消在途 Send，效果留在 Redis 供新 owner 重放。
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = ownerA.Close(closeCtx)
	closeCancel()
	if err != nil {
		t.Fatalf("Close owner A: %v", err)
	}
	if got := ownerA.Stats().Committed; got != 0 {
		t.Fatalf("owner A committed = %d, want 0 pending", got)
	}
	if n, err := client.LLen(ctx, prefix+"q:"+pending.ShardKey).Result(); err != nil || n != 1 {
		t.Fatalf("pending list length after owner A close = %d, %v; want 1", n, err)
	}

	delivered := make(chan effect.Effect, 1)
	ownerB, err := redisoutbox.Open(ctx, redisoutbox.Config{
		Account:      account,
		Client:       client,
		InstanceID:   "node-b",
		PollInterval: 5 * time.Millisecond,
		Send: func(_ context.Context, e effect.Effect) error {
			delivered <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open owner B: %v", err)
	}
	t.Cleanup(func() { _ = ownerB.Close(context.Background()) })
	ownerB.SetEpoch(2)
	if err := ownerB.Start(ctx); err != nil {
		t.Fatalf("Start owner B: %v", err)
	}
	select {
	case e := <-delivered:
		if e.DedupKey != pending.DedupKey {
			t.Fatalf("owner B delivered %q, want %q", e.DedupKey, pending.DedupKey)
		}
		if e.Epoch != 2 {
			t.Fatalf("owner B delivered epoch = %d, want 2", e.Epoch)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("owner B did not deliver pending effect after failover (deadlock guard)")
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if err := ownerB.WaitIdle(waitCtx); err != nil {
		t.Fatalf("owner B WaitIdle: %v", err)
	}
	if got := ownerB.Stats().Committed; got != 1 {
		t.Fatalf("owner B committed = %d, want 1", got)
	}
}
