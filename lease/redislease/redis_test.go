package redislease

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func testAssigner(t *testing.T) (*Assigner, *redis.Client) {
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
		t.Fatalf("Ping: %v", err)
	}
	prefix := fmt.Sprintf("testlease:%d:", time.Now().UnixNano())
	a, err := Open(context.Background(), Config{
		Client: client,
		Owner:  "test-owner",
		Prefix: prefix,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := client.Keys(ctx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
		_ = client.Close()
	})
	return a, client
}

func TestAcquireRenewReleaseAndEpoch(t *testing.T) {
	ctx := context.Background()
	a, _ := testAssigner(t)
	defer a.Close()

	l1, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if l1.Epoch != 1 || l1.Owner != "test-owner" {
		t.Fatalf("unexpected lease: %+v", l1)
	}
	if _, err := a.Acquire(ctx, "account/a", time.Minute); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("second Acquire = %v, want ErrHeld", err)
	}
	l1.Expires = time.Now().Add(2 * time.Minute)
	if err := a.Renew(ctx, l1); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := a.Release(ctx, l1); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old Renew = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old Release = %v, want ErrStale", err)
	}
}

func TestExpiryAllowsTakeover(t *testing.T) {
	ctx := context.Background()
	a, _ := testAssigner(t)
	defer a.Close()
	l1, err := a.Acquire(ctx, "account/a", 50*time.Millisecond)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	l2, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after expiry: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
}
