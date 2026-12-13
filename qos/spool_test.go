package qos

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestGuardedSpoolRejectsOverQuota(t *testing.T) {
	inner := spool.NewMemory()
	limiter, err := NewLimiter(Config{PerSecond: 1, Burst: 1})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("a")
	guarded := Guard(inner, limiter, ref)
	if _, ok := guarded.(*GuardedSpool); !ok {
		t.Fatalf("GuardedSpool = %T", guarded)
	}
	ctx := context.Background()
	if _, err := guarded.Append(ctx, transport.Delivery{Receipt: "r1"}); err != nil {
		t.Fatalf("first append: %v", err)
	}
	_, err = guarded.Append(ctx, transport.Delivery{Receipt: "r2"})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("second append = %v, want ErrQuotaExceeded", err)
	}
	if stats := guarded.Stats(); stats.Appended != 1 || stats.Pending != 1 {
		t.Fatalf("spool stats = %+v", stats)
	}
	// Unwrap 保留可选接口（如 spool.Historian）的访问路径。
	if unwrapped, ok := guarded.(interface{ Unwrap() spool.Spool }); !ok || unwrapped.Unwrap() != inner {
		t.Fatalf("Unwrap = %v", guarded)
	}
}

func TestGuardDisabledReturnsInner(t *testing.T) {
	inner := spool.NewMemory()
	if got := Guard(inner, nil, testRef("a")); got != inner {
		t.Fatalf("Guard(nil limiter) = %v", got)
	}
	limiter, err := NewLimiter(Config{})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	if got := Guard(inner, limiter, testRef("a")); got != inner {
		t.Fatalf("Guard(disabled) = %v", got)
	}
}
