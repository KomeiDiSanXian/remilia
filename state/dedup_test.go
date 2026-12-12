package state

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDedupClaimRelease(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	d := newMemoryDedupWithClock(func() time.Time { return now })

	first, err := d.Claim(ctx, "event-1", time.Minute)
	if err != nil || !first {
		t.Fatalf("first claim = %v, %v", first, err)
	}
	second, err := d.Claim(ctx, "event-1", time.Minute)
	if err != nil || second {
		t.Fatalf("second claim = %v, %v; want false, nil", second, err)
	}
	if err := d.Release(ctx, "event-1"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	again, err := d.Claim(ctx, "event-1", time.Minute)
	if err != nil || !again {
		t.Fatalf("claim after release = %v, %v", again, err)
	}
}

func TestDedupExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	d := newMemoryDedupWithClock(func() time.Time { return now })

	if ok, err := d.Claim(ctx, "event-1", time.Minute); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	now = now.Add(2 * time.Minute)
	if ok, err := d.Claim(ctx, "event-1", time.Minute); err != nil || !ok {
		t.Fatalf("claim after expiry = %v, %v", ok, err)
	}
}

func TestClaimKeyIncludesEpoch(t *testing.T) {
	if got, want := ClaimKey("event-1", 7), "event-1/7"; got != want {
		t.Fatalf("ClaimKey = %q, want %q", got, want)
	}
	if ClaimKey("event-1", 7) == ClaimKey("event-1", 8) {
		t.Fatal("claim key must change with epoch")
	}
}

func TestDedupValidation(t *testing.T) {
	d := NewMemoryDedup()
	if _, err := d.Claim(context.Background(), "", time.Minute); !errors.Is(err, ErrEmptyDedupKey) {
		t.Fatalf("empty key = %v, want ErrEmptyDedupKey", err)
	}
	if _, err := d.Claim(context.Background(), "k", 0); !errors.Is(err, ErrInvalidTTL) {
		t.Fatalf("zero ttl = %v, want ErrInvalidTTL", err)
	}
}
