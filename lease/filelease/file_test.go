package filelease

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func openTest(t *testing.T, dir, owner string) *Assigner {
	t.Helper()
	a, err := Open(Config{Dir: dir, Owner: owner, PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func TestAcquireRenewRelease(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := openTest(t, dir, "node-a")

	l, err := a.Acquire(ctx, "account/t/p/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if l.Epoch != 1 || l.Owner != "node-a" {
		t.Fatalf("unexpected lease: %+v", l)
	}
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	stale := l
	stale.Epoch++
	if err := a.Renew(ctx, stale); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew stale = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := a.Release(ctx, l); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("second Release = %v, want ErrStale", err)
	}
}

func TestSecondOwnerHeldAndEpochAdvances(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := openTest(t, dir, "node-a")
	b := openTest(t, dir, "node-b")

	l, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire a: %v", err)
	}
	if _, err := b.Acquire(ctx, "k", time.Minute); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("Acquire b = %v, want ErrHeld", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release a: %v", err)
	}
	l2, err := b.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire b after release: %v", err)
	}
	if l2.Epoch != 2 {
		t.Fatalf("epoch = %d, want 2", l2.Epoch)
	}
}

func TestAcquireSameAssignerHeld(t *testing.T) {
	ctx := context.Background()
	a := openTest(t, t.TempDir(), "node-a")
	if _, err := a.Acquire(ctx, "k", time.Minute); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if _, err := a.Acquire(ctx, "k", time.Minute); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("second Acquire = %v, want ErrHeld", err)
	}
}

func TestWatchReportsOwnerChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	a := openTest(t, dir, "node-a")
	b := openTest(t, dir, "node-b")

	ch, err := b.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	l, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	select {
	case got := <-ch:
		if got.Key != "k" || got.Owner != "node-a" || got.Epoch != l.Epoch {
			t.Fatalf("assignment = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for assignment")
	}
}

func TestCloseReleasesLocks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, err := Open(Config{Dir: dir, Owner: "node-a"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := a.Acquire(ctx, "k", time.Minute); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := a.Acquire(ctx, "k", time.Minute); !errors.Is(err, ErrClosed) {
		t.Fatalf("Acquire after Close = %v, want ErrClosed", err)
	}
	b := openTest(t, dir, "node-b")
	if _, err := b.Acquire(ctx, "k", time.Minute); err != nil {
		t.Fatalf("Acquire by b after a.Close: %v", err)
	}
}
