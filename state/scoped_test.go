package state

import (
	"context"
	"testing"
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
