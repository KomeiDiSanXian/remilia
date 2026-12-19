package redisoutbox

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
)

// TestRedisOutboxCloseExpiredContextThenRepeatCleansOwnedClient 是 Redis 集成
// 测试（#534）：首次 Close 在发送被阻塞时因 ctx 过期返回，但自建 client 最终
// 在 worker 退出后关闭；重复 Close 等待清理完成，Enqueue 在 Close 后被拒绝，
// 未提交效果保留给下一个 owner。未设置 REDIS_URL 且本机 Redis 不可用时跳过。
func TestRedisOutboxCloseExpiredContextThenRepeatCleansOwnedClient(t *testing.T) {
	ctx := context.Background()
	admin := testClient(t)
	t.Cleanup(func() { _ = admin.Close() })

	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		raw = "redis://127.0.0.1:6379/0"
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	account := uniqueTestAccount()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	o, err := Open(ctx, Config{
		Account:      account,
		Addr:         opt.Addr,
		Username:     opt.Username,
		Password:     opt.Password,
		DB:           opt.DB,
		Workers:      1,
		PollInterval: 5 * time.Millisecond,
		SendTimeout:  30 * time.Second,
		Send: func(context.Context, effect.Effect) error {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open owned outbox: %v", err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := admin.Keys(cleanup, o.prefix+"*").Result()
		if len(keys) > 0 {
			_ = admin.Del(cleanup, keys...).Err()
		}
	})
	if !o.owns {
		t.Fatal("test requires owned Redis client")
	}
	o.SetEpoch(1)
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := eff(account, "close-int", "c1")
	if err := o.Enqueue(ctx, e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("send did not start (deadlock guard)")
	}

	expired, cancelExpired := context.WithCancel(context.Background())
	cancelExpired()
	if err := o.Close(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("first Close(expired) = %v, want context.Canceled", err)
	}
	if err := o.Enqueue(ctx, eff(account, "close-int", "late")); !errors.Is(err, effect.ErrOutboxClosed) {
		t.Fatalf("Enqueue after Close began = %v, want ErrOutboxClosed", err)
	}
	// worker 仍阻塞在 Send 中；自建 client 此时尚未关闭。
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 2*time.Second)
	pingErr := o.client.Ping(pingCtx).Err()
	pingCancel()
	if pingErr != nil {
		t.Fatalf("owned client Ping while worker blocked = %v, want nil", pingErr)
	}
	close(release)
	secondCtx, secondCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer secondCancel()
	if err := o.Close(secondCtx); err != nil {
		t.Fatalf("second Close = %v, want nil after cleanup", err)
	}
	if err := o.client.Ping(context.Background()).Err(); !errors.Is(err, redis.ErrClosed) {
		t.Fatalf("owned client Ping after cleanup = %v, want redis.ErrClosed", err)
	}
	if llen, err := admin.LLen(ctx, o.listKey(e.ShardKey)).Result(); err != nil || llen != 1 {
		t.Fatalf("list length after Close = %d, %v; want 1 (left for next owner)", llen, err)
	}
	if exists, err := admin.Exists(ctx, o.prefix+"e:"+e.DedupKey).Result(); err != nil || exists != 1 {
		t.Fatalf("effect hash after Close exists=%d err=%v, want 1", exists, err)
	}
}
