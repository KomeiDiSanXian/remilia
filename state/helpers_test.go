package state

import (
	"context"
	"errors"
	"testing"
	"time"
)

// plainStore 隐藏可选的 TTLCAS/CondDelete 扩展，用于验证辅助函数退化路径。
type plainStore struct{ Store }

func TestCASWithTTLFallbackAppliesTTLWithoutExtension(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0)
	now := base
	mem := newMemoryWithClock(func() time.Time { return now })
	s := plainStore{Store: mem}

	if ok, err := CASWithTTL(ctx, s, "ns", "k", nil, []byte("v1"), time.Hour); err != nil || !ok {
		t.Fatalf("CASWithTTL create = %v, %v", ok, err)
	}
	got, err := s.Get(ctx, "ns", "k")
	if err != nil || string(got) != "v1" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	now = base.Add(2 * time.Hour)
	if _, err := s.Get(ctx, "ns", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after fallback TTL = %v, want ErrNotFound", err)
	}

	// ttl<=0 只执行 CAS，不写 TTL、不清除已有 TTL。
	now = base.Add(3 * time.Hour)
	if ok, err := CASWithTTL(ctx, s, "ns", "k", nil, []byte("v2"), time.Hour); err != nil || !ok {
		t.Fatalf("CASWithTTL recreate = %v, %v", ok, err)
	}
	now = base.Add(3*time.Hour + 30*time.Minute)
	if ok, err := CASWithTTL(ctx, s, "ns", "k", []byte("v2"), []byte("v3"), 0); err != nil || !ok {
		t.Fatalf("CASWithTTL zero = %v, %v", ok, err)
	}
	now = base.Add(4*time.Hour + time.Nanosecond)
	if _, err := s.Get(ctx, "ns", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after zero TTL fallback = %v, want ErrNotFound", err)
	}

	// 不匹配返回 (false, nil) 且不修改值/TTL。
	now = base.Add(5 * time.Hour)
	if ok, err := CASWithTTL(ctx, s, "ns", "k", nil, []byte("v4"), time.Hour); err != nil || !ok {
		t.Fatalf("CASWithTTL recreate2 = %v, %v", ok, err)
	}
	if ok, err := CASWithTTL(ctx, s, "ns", "k", []byte("wrong"), []byte("v5"), time.Hour); err != nil || ok {
		t.Fatalf("CASWithTTL mismatch = %v, %v", ok, err)
	}
	now = base.Add(6*time.Hour + time.Nanosecond)
	if _, err := s.Get(ctx, "ns", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after mismatch = %v, want ErrNotFound", err)
	}
}

func TestDeleteIfFallbackMatchesValue(t *testing.T) {
	ctx := context.Background()
	mem := NewMemory()
	s := plainStore{Store: mem}
	if err := s.Put(ctx, "ns", "k", []byte("v")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if ok, err := DeleteIf(ctx, s, "ns", "k", []byte("wrong")); err != nil || ok {
		t.Fatalf("DeleteIf mismatch = %v, %v", ok, err)
	}
	if ok, err := DeleteIf(ctx, s, "ns", "missing", []byte("v")); err != nil || ok {
		t.Fatalf("DeleteIf missing = %v, %v", ok, err)
	}
	if ok, err := DeleteIf(ctx, s, "ns", "k", []byte("v")); err != nil || !ok {
		t.Fatalf("DeleteIf match = %v, %v", ok, err)
	}
	if _, err := s.Get(ctx, "ns", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after delete = %v", err)
	}
}

type failingStore struct{ Store }

func (f failingStore) Get(ctx context.Context, ns, key string) ([]byte, error) {
	return nil, errors.New("get failed")
}

func TestDeleteIfFallbackPropagatesGetError(t *testing.T) {
	s := failingStore{Store: NewMemory()}
	if ok, err := DeleteIf(context.Background(), s, "ns", "k", []byte("v")); err == nil || ok {
		t.Fatalf("DeleteIf with failing Get = %v, %v; want error", ok, err)
	}
}
