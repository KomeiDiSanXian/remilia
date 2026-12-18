package redislease

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/leasetest"
)

func testRedisClient(t *testing.T) (*redis.Client, redis.Options) {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis lease integration test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Fatalf("Ping: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, *opt
}

func uniqueRedisPrefix() string {
	return fmt.Sprintf("testlease:%d:%s:", os.Getpid(), rand.Text())
}

func cleanupRedisPrefix(t *testing.T, client *redis.Client, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var cursor uint64
		for {
			keys, next, err := client.Scan(ctx, cursor, prefix+"*", 100).Result()
			if err != nil {
				return
			}
			if len(keys) > 0 {
				_ = client.Del(ctx, keys...).Err()
			}
			if next == 0 {
				return
			}
			cursor = next
		}
	})
}

type redisTestBackend struct {
	client *redis.Client
	prefix string
}

func newRedisTestBackend(t *testing.T) *redisTestBackend {
	t.Helper()
	client, _ := testRedisClient(t)
	prefix := uniqueRedisPrefix()
	cleanupRedisPrefix(t, client, prefix)
	return &redisTestBackend{client: client, prefix: prefix}
}

func (b *redisTestBackend) Open(t *testing.T, owner string) lease.Assigner {
	t.Helper()
	a, err := Open(context.Background(), Config{
		Client: b.client,
		Owner:  owner,
		Prefix: b.prefix,
	})
	if err != nil {
		t.Fatalf("Open(%s): %v", owner, err)
	}
	// 测试把 Watch 轮询间隔缩短到 2ms，避免依赖 1s 固定 tick 拖慢套件（#397）。
	a.watchInterval = 2 * time.Millisecond
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func (b *redisTestBackend) Expire(t *testing.T, key string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := b.client.Del(ctx, b.prefix+"{"+key+"}").Err(); err != nil {
		t.Fatalf("simulate expiry del: %v", err)
	}
}

// TestRedisLeaseContract 运行跨后端契约套件，覆盖校验、取消、Watch、过期接管、
// 旧 holder fencing 与并发单赢家（#397）。
func TestRedisLeaseContract(t *testing.T) {
	leasetest.Run(t, leasetest.Suite{
		New:                    func(t *testing.T) leasetest.Backend { return newRedisTestBackend(t) },
		SupportsExpiryTakeover: true,
		WatchEvents:            true,
		WatchClosesOnCancel:    true,
	})
}

// TestOpenValidationWithoutRedis 验证参数校验在连接 Redis 之前失败（#397）。
func TestOpenValidationWithoutRedis(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(ctx, Config{}); err == nil {
		t.Fatal("Open with empty owner should fail")
	}
	if _, err := Open(ctx, Config{Owner: "bad|owner"}); err == nil {
		t.Fatal("Open with '|' in owner should fail")
	}
}

// TestRenewAndReleaseRejectForgedOwner 回归 #397：Renew/Release 必须以传入
// Lease.Owner 校验，而不能忽略它只使用当前 Assigner 的 owner。
func TestRenewAndReleaseRejectForgedOwner(t *testing.T) {
	ctx := context.Background()
	b := newRedisTestBackend(t)
	a := b.Open(t, "real-owner")
	l, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	forged := l
	forged.Owner = "forged-owner"
	forged.Expires = l.Expires.Add(time.Minute)
	if err := a.Renew(ctx, forged); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew forged owner = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, forged); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release forged owner = %v, want ErrStale", err)
	}
	// 原始租约必须仍然有效且可释放。
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew original after forged ops: %v", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release original: %v", err)
	}
}

// TestTinyPositiveTTLAccepted 验证正但小于 1ms 的 TTL 至少按 1ms 处理，
// 而不是向 Redis 发送非法的 `PX 0`（#397）。
func TestTinyPositiveTTLAccepted(t *testing.T) {
	ctx := context.Background()
	b := newRedisTestBackend(t)
	a := b.Open(t, "tiny-ttl")
	l, err := a.Acquire(ctx, "account/tiny", time.Nanosecond)
	if err != nil {
		t.Fatalf("Acquire tiny ttl: %v", err)
	}
	if l.Key != "account/tiny" || l.Owner != "tiny-ttl" || l.Epoch == 0 {
		t.Fatalf("unexpected lease: %+v", l)
	}
}

// TestExpiryAllowsTakeoverByPolling 用条件轮询（显式 deadline）等待 Redis TTL
// 自然过期，不再使用固定 sleep；旧持有者过期后无法续约/释放（#397）。
func TestExpiryAllowsTakeoverByPolling(t *testing.T) {
	ctx := context.Background()
	b := newRedisTestBackend(t)
	a := b.Open(t, "owner-a")
	other := b.Open(t, "owner-b")
	l1, err := a.Acquire(ctx, "account/expiry", 50*time.Millisecond)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	var l2 lease.Lease
	for l2.Key == "" {
		got, err := other.Acquire(waitCtx, "account/expiry", time.Minute)
		if err == nil {
			l2 = got
			break
		}
		if !errors.Is(err, lease.ErrHeld) {
			t.Fatalf("Acquire while waiting for expiry: %v", err)
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("lease did not expire before deadline: %v", waitCtx.Err())
		case <-ticker.C:
		}
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("takeover epoch = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Renew after expiry takeover = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Release after expiry takeover = %v, want ErrStale", err)
	}
	if err := other.Renew(ctx, l2); err != nil {
		t.Fatalf("new owner Renew: %v", err)
	}
	if err := other.Release(ctx, l2); err != nil {
		t.Fatalf("new owner Release: %v", err)
	}
}

// TestWatchOwnershipChanges 验证 Watch 观察 owner/epoch 变化并在 ctx 取消后关闭。
func TestWatchOwnershipChanges(t *testing.T) {
	ctx := context.Background()
	b := newRedisTestBackend(t)
	watcher := b.Open(t, "watcher")
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := watcher.Watch(watchCtx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	holderA := b.Open(t, "holder-a")
	l1, err := holderA.Acquire(ctx, "account/watch", time.Minute)
	if err != nil {
		t.Fatalf("Acquire holder-a: %v", err)
	}
	got := waitRedisAssignment(t, ch)
	if got.Key != "account/watch" || got.Owner != "holder-a" || got.Epoch != l1.Epoch {
		t.Fatalf("first assignment = %+v", got)
	}
	if err := holderA.Release(ctx, l1); err != nil {
		t.Fatalf("Release holder-a: %v", err)
	}
	holderB := b.Open(t, "holder-b")
	l2, err := holderB.Acquire(ctx, "account/watch", time.Minute)
	if err != nil {
		t.Fatalf("Acquire holder-b: %v", err)
	}
	got = waitRedisAssignment(t, ch)
	if got.Key != "account/watch" || got.Owner != "holder-b" || got.Epoch != l2.Epoch {
		t.Fatalf("second assignment = %+v", got)
	}
	if err := holderB.Release(ctx, l2); err != nil {
		t.Fatalf("Release holder-b: %v", err)
	}
	cancel()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline.C:
			t.Fatal("watch channel did not close after ctx cancellation")
		}
	}
}

// TestCloseOwnership 区分注入 client 与自建 client：Close 只关闭自建 client，
// 不得关闭调用方注入的共享 client（#397）。
func TestCloseOwnership(t *testing.T) {
	ctx := context.Background()
	client, opt := testRedisClient(t)
	prefix := uniqueRedisPrefix()
	cleanupRedisPrefix(t, client, prefix)

	injected, err := Open(ctx, Config{Client: client, Owner: "injected", Prefix: prefix})
	if err != nil {
		t.Fatalf("Open injected: %v", err)
	}
	if err := injected.Close(); err != nil {
		t.Fatalf("Close injected: %v", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		t.Fatalf("Close closed injected client: %v", err)
	}
	if _, err := injected.Acquire(ctx, "injected-key", time.Minute); err != nil {
		t.Fatalf("Acquire after no-op Close on injected client: %v", err)
	}

	if opt.TLSConfig != nil {
		t.Skip("REDIS_URL uses TLS; redislease.Config has no TLS fields for owned-client test")
	}
	owned, err := Open(ctx, Config{
		Addr:     opt.Addr,
		Username: opt.Username,
		Password: opt.Password,
		DB:       opt.DB,
		Owner:    "owned",
		Prefix:   prefix,
	})
	if err != nil {
		t.Fatalf("Open owned: %v", err)
	}
	l, err := owned.Acquire(ctx, "owned-key", time.Minute)
	if err != nil {
		t.Fatalf("Acquire owned: %v", err)
	}
	if err := owned.Release(ctx, l); err != nil {
		t.Fatalf("Release owned: %v", err)
	}
	if err := owned.Close(); err != nil {
		t.Fatalf("Close owned: %v", err)
	}
	if _, err := owned.Acquire(ctx, "owned-after-close", time.Minute); err == nil {
		t.Fatal("owned client should be closed after Close")
	}
}

func waitRedisAssignment(t *testing.T, ch <-chan lease.Assignment) lease.Assignment {
	t.Helper()
	select {
	case got, ok := <-ch:
		if !ok {
			t.Fatal("watch channel closed before assignment")
		}
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for watch assignment")
		return lease.Assignment{}
	}
}
