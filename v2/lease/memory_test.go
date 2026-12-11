package lease

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAcquireRenewRelease(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	m := newMemoryWithClock(func() time.Time { return now })
	defer m.Close()

	l1, err := m.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if l1.Epoch != 1 || l1.Owner == "" {
		t.Fatalf("unexpected lease: %+v", l1)
	}
	if _, err := m.Acquire(ctx, "account/a", time.Minute); !errors.Is(err, ErrHeld) {
		t.Fatalf("expected ErrHeld, got %v", err)
	}

	l1.Expires = now.Add(2 * time.Minute)
	if err := m.Renew(ctx, l1); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := m.Release(ctx, l1); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := m.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch after release = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
}

func TestExpireAndFencing(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	m := newMemoryWithClock(func() time.Time { return now })
	defer m.Close()

	l1, err := m.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	now = now.Add(2 * time.Minute)
	l2, err := m.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after expiry: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
	if err := m.Renew(ctx, l1); !errors.Is(err, ErrStale) {
		t.Fatalf("old lease renew: expected ErrStale, got %v", err)
	}
	if err := m.Release(ctx, l1); !errors.Is(err, ErrStale) {
		t.Fatalf("old lease release: expected ErrStale, got %v", err)
	}
}

func TestWatch(t *testing.T) {
	ctx := context.Background()
	m := newMemoryWithClock(time.Now)
	defer m.Close()

	ch, err := m.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	l, err := m.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	select {
	case a := <-ch:
		if a.Key != l.Key || a.Owner != l.Owner || a.Epoch != l.Epoch {
			t.Fatalf("unexpected assignment: %+v", a)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for assignment")
	}
}
