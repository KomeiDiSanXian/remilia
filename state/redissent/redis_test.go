package redissent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func testStore(t *testing.T) (*Store, *redis.Client) {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis SentStore integration test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	prefix := fmt.Sprintf("testsent:%d:%s:", os.Getpid(), rand.Text())
	s, err := Open(ctx, Config{Client: client, Prefix: prefix})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		iter := client.Scan(cleanupCtx, 0, prefix+"*", 256).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = client.Close()
	})
	return s, client
}

func TestSeenMarkExpiry(t *testing.T) {
	ctx := context.Background()
	s, client := testStore(t)
	if seen, err := s.Seen(ctx, "k"); err != nil || seen {
		t.Fatalf("Seen before = %v/%v", seen, err)
	}
	if err := s.Mark(ctx, "k", time.Minute); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if seen, err := s.Seen(ctx, "k"); err != nil || !seen {
		t.Fatalf("Seen after = %v/%v", seen, err)
	}
	if ttl, err := client.PTTL(ctx, s.prefix+"k").Result(); err != nil || ttl <= 0 || ttl > time.Minute {
		t.Fatalf("PTTL after Mark = %v, %v; want (0,1m]", ttl, err)
	}
	// 确定性模拟过期，不依赖 sleep。
	if err := client.PExpireAt(ctx, s.prefix+"k", time.UnixMilli(1)).Err(); err != nil {
		t.Fatalf("PExpireAt: %v", err)
	}
	if seen, err := s.Seen(ctx, "k"); err != nil || seen {
		t.Fatalf("Seen after expiry = %v/%v", seen, err)
	}
}

func TestValidationAndContext(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	if _, err := s.Seen(ctx, ""); err == nil {
		t.Fatal("Seen(empty key) should fail")
	}
	if err := s.Mark(ctx, "", time.Minute); err == nil {
		t.Fatal("Mark(empty key) should fail")
	}
	for _, ttl := range []time.Duration{0, -time.Second} {
		if err := s.Mark(ctx, "k", ttl); err == nil {
			t.Fatalf("Mark(ttl=%s) should fail", ttl)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Seen(canceled, "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Seen(canceled) = %v; want context.Canceled", err)
	}
	if err := s.Mark(canceled, "k", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Mark(canceled) = %v; want context.Canceled", err)
	}
}

func TestCloseOwnership(t *testing.T) {
	ctx := context.Background()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis SentStore ownership test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}

	shared := redis.NewClient(opt)
	defer func() { _ = shared.Close() }()
	s, err := Open(ctx, Config{Client: shared, Prefix: fmt.Sprintf("testsent:%d:%s:shared:", os.Getpid(), rand.Text())})
	if err != nil {
		t.Fatalf("Open shared: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close shared: %v", err)
	}
	if err := shared.Ping(ctx).Err(); err != nil {
		t.Fatalf("injected client was closed by Store.Close: %v", err)
	}

	owned, err := Open(ctx, Config{
		Addr:     opt.Addr,
		Username: opt.Username,
		Password: opt.Password,
		DB:       opt.DB,
		Prefix:   fmt.Sprintf("testsent:%d:%s:owned:", os.Getpid(), rand.Text()),
	})
	if err != nil {
		t.Fatalf("Open owned: %v", err)
	}
	client := owned.client
	if err := owned.Close(); err != nil {
		t.Fatalf("Close owned: %v", err)
	}
	if err := client.Ping(ctx).Err(); err == nil {
		t.Fatal("owned client should be closed after Store.Close")
	}
}
