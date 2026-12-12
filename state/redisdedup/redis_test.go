package redisdedup

import (
	"context"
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
		t.Skip("REDIS_URL not set; skipping Redis DedupStore integration test")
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
	s, err := Open(context.Background(), Config{
		Client: client,
		Prefix: fmt.Sprintf("testdedup:%d:", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
	})
	return s, client
}

func TestClaimReleaseExpiry(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	defer s.Close()

	ok, err := s.Claim(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("first Claim = %v, %v", ok, err)
	}
	ok, err = s.Claim(ctx, "k", time.Minute)
	if err != nil || ok {
		t.Fatalf("second Claim = %v, %v; want false", ok, err)
	}
	if err := s.Release(ctx, "k"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	ok, err = s.Claim(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Claim after release = %v, %v", ok, err)
	}
}

func TestExpiry(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	defer s.Close()
	if ok, err := s.Claim(ctx, "k", 50*time.Millisecond); err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	time.Sleep(100 * time.Millisecond)
	if ok, err := s.Claim(ctx, "k", time.Minute); err != nil || !ok {
		t.Fatalf("Claim after expiry = %v, %v", ok, err)
	}
}
