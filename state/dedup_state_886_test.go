package state

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 回归 #886：worker-side dedup claim 必须区分 in_progress/done/failed，
// failed 可重试、done 不允许重新执行，终态随 TTL 过期回收。
func TestMemoryDedupClaimStateTransitions886(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	d := newMemoryDedupWithClock(func() time.Time { return now })

	first, err := d.ClaimStatus(ctx, "event-1", time.Minute)
	if err != nil || !first.Acquired || first.State != ClaimStateInProgress {
		t.Fatalf("first ClaimStatus = %+v, %v; want acquired in_progress", first, err)
	}
	second, err := d.ClaimStatus(ctx, "event-1", time.Minute)
	if err != nil || second.Acquired || second.State != ClaimStateInProgress {
		t.Fatalf("second ClaimStatus = %+v, %v; want not acquired in_progress", second, err)
	}
	if ok, err := d.Claim(ctx, "event-1", time.Minute); err != nil || ok {
		t.Fatalf("Claim while in progress = %v, %v; want false, nil", ok, err)
	}

	if err := d.MarkClaimFailed(ctx, "event-1", time.Minute); err != nil {
		t.Fatalf("MarkClaimFailed: %v", err)
	}
	d.mu.Lock()
	storedFailed := d.states["event-1"]
	d.mu.Unlock()
	if storedFailed != ClaimStateFailed {
		t.Fatalf("stored state after failure = %q, want %q", storedFailed, ClaimStateFailed)
	}
	retry, err := d.ClaimStatus(ctx, "event-1", time.Minute)
	if err != nil || !retry.Acquired || retry.State != ClaimStateInProgress {
		t.Fatalf("ClaimStatus after failure = %+v, %v; want acquired in_progress retry", retry, err)
	}
	if ok, err := d.Claim(ctx, "event-1", time.Minute); err != nil || ok {
		t.Fatalf("Claim while retried in progress = %v, %v; want false, nil", ok, err)
	}

	if err := d.MarkClaimDone(ctx, "event-1", time.Minute); err != nil {
		t.Fatalf("MarkClaimDone: %v", err)
	}
	done, err := d.ClaimStatus(ctx, "event-1", time.Minute)
	if err != nil || done.Acquired || done.State != ClaimStateDone {
		t.Fatalf("ClaimStatus after done = %+v, %v; want not acquired done", done, err)
	}
	if ok, err := d.Claim(ctx, "event-1", time.Minute); err != nil || ok {
		t.Fatalf("Claim after done = %v, %v; want false, nil", ok, err)
	}

	if err := d.Release(ctx, "event-1"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	released, err := d.ClaimStatus(ctx, "event-1", time.Minute)
	if err != nil || !released.Acquired || released.State != ClaimStateInProgress {
		t.Fatalf("ClaimStatus after release = %+v, %v; want acquired in_progress", released, err)
	}
}

func TestMemoryDedupClaimStateExpiryAndValidation886(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	d := newMemoryDedupWithClock(func() time.Time { return now })

	if _, err := d.ClaimStatus(ctx, "done", time.Minute); err != nil {
		t.Fatalf("ClaimStatus done: %v", err)
	}
	if err := d.MarkClaimDone(ctx, "done", time.Minute); err != nil {
		t.Fatalf("MarkClaimDone: %v", err)
	}
	if _, err := d.ClaimStatus(ctx, "failed", time.Minute); err != nil {
		t.Fatalf("ClaimStatus failed: %v", err)
	}
	if err := d.MarkClaimFailed(ctx, "failed", time.Minute); err != nil {
		t.Fatalf("MarkClaimFailed: %v", err)
	}
	now = now.Add(2 * time.Minute)
	for _, key := range []string{"done", "failed"} {
		result, err := d.ClaimStatus(ctx, key, time.Minute)
		if err != nil || !result.Acquired || result.State != ClaimStateInProgress {
			t.Fatalf("ClaimStatus(%s) after expiry = %+v, %v; want acquired in_progress", key, result, err)
		}
	}

	if _, err := d.ClaimStatus(ctx, "", time.Minute); !errors.Is(err, ErrEmptyDedupKey) {
		t.Fatalf("ClaimStatus empty key = %v, want ErrEmptyDedupKey", err)
	}
	if _, err := d.ClaimStatus(ctx, "k", 0); !errors.Is(err, ErrInvalidTTL) {
		t.Fatalf("ClaimStatus zero ttl = %v, want ErrInvalidTTL", err)
	}
	if err := d.MarkClaimDone(ctx, "k", 0); !errors.Is(err, ErrInvalidTTL) {
		t.Fatalf("MarkClaimDone zero ttl = %v, want ErrInvalidTTL", err)
	}
	if err := d.MarkClaimFailed(ctx, "", time.Minute); !errors.Is(err, ErrEmptyDedupKey) {
		t.Fatalf("MarkClaimFailed empty key = %v, want ErrEmptyDedupKey", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.ClaimStatus(canceled, "k", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClaimStatus canceled = %v, want context.Canceled", err)
	}
	if err := d.MarkClaimDone(canceled, "k", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("MarkClaimDone canceled = %v, want context.Canceled", err)
	}
	if err := d.MarkClaimFailed(canceled, "k", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("MarkClaimFailed canceled = %v, want context.Canceled", err)
	}
	if err := d.Release(canceled, "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Release canceled = %v, want context.Canceled", err)
	}
}
