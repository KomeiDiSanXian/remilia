package state

import (
	"context"
	"testing"
	"time"
)

func TestScopedIsolatesNamespaces(t *testing.T) {
	ctx := context.Background()
	base := NewMemory()
	a := Scoped(base, "tenant/platform/account-a")
	b := Scoped(base, "tenant/platform/account-b")
	if err := a.Put(ctx, "perm", "u1", []byte("admin")); err != nil {
		t.Fatalf("Put a: %v", err)
	}
	if _, err := b.Get(ctx, "perm", "u1"); err != ErrNotFound {
		t.Fatalf("b should not see a: %v", err)
	}
	got, err := a.Get(ctx, "perm", "u1")
	if err != nil || string(got) != "admin" {
		t.Fatalf("Get a = %q %v", got, err)
	}
}

// 修复 #279：Scoped 只在底层 Store 真正实现可选扩展时才暴露它们，
// 否则上层会误以为 Scoped 的结果支持原子 CAS+TTL。
func TestScopedPropagatesOptionalExtensions(t *testing.T) {
	ctx := context.Background()
	scoped := Scoped(NewMemory(), "tenant")
	if _, ok := scoped.(TTLCAS); !ok {
		t.Fatal("Scoped(memory) should implement TTLCAS")
	}
	if _, ok := scoped.(CondDelete); !ok {
		t.Fatal("Scoped(memory) should implement CondDelete")
	}
	if ok, err := CASWithTTL(ctx, scoped, "ns", "k", nil, []byte("v"), time.Minute); err != nil || !ok {
		t.Fatalf("scoped CASWithTTL = %v, %v", ok, err)
	}
	if ok, err := DeleteIf(ctx, scoped, "ns", "k", []byte("v")); err != nil || !ok {
		t.Fatalf("scoped DeleteIf = %v, %v", ok, err)
	}

	plain := struct{ Store }{NewMemory()}
	wrapped := Scoped(plain, "tenant")
	if _, ok := wrapped.(TTLCAS); ok {
		t.Fatal("Scoped should not advertise TTLCAS for a plain Store")
	}
	if _, ok := wrapped.(CondDelete); ok {
		t.Fatal("Scoped should not advertise CondDelete for a plain Store")
	}
}
