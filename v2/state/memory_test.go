package state

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPutGetDelete(t *testing.T) {
	ctx := context.Background()
	s := NewMemory()
	if err := s.Put(ctx, "plugin", "k", []byte("v")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := s.Get(ctx, "plugin", "k")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(got) != "v" {
		t.Fatalf("Get = %q, want v", got)
	}
	if err := s.Delete(ctx, "plugin", "k"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(ctx, "plugin", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestTTL(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	s := newMemoryWithClock(func() time.Time { return now })
	if err := s.Put(ctx, "plugin", "k", []byte("v"), WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := s.Get(ctx, "plugin", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected expired key, got %v", err)
	}
}

func TestCAS(t *testing.T) {
	ctx := context.Background()
	s := NewMemory()
	if ok, err := s.CAS(ctx, "plugin", "k", nil, []byte("v1")); err != nil || !ok {
		t.Fatalf("create CAS = %v, %v", ok, err)
	}
	if ok, err := s.CAS(ctx, "plugin", "k", []byte("wrong"), []byte("v2")); err == nil || ok {
		t.Fatalf("mismatch CAS = %v, %v; want false, ErrCASMismatch", ok, err)
	}
	if ok, err := s.CAS(ctx, "plugin", "k", []byte("v1"), []byte("v2")); err != nil || !ok {
		t.Fatalf("update CAS = %v, %v", ok, err)
	}
	got, err := s.Get(ctx, "plugin", "k")
	if err != nil || string(got) != "v2" {
		t.Fatalf("Get after CAS = %q, %v", got, err)
	}
}

func TestListAndNamespace(t *testing.T) {
	ctx := context.Background()
	s := NewMemory()
	for _, k := range []string{"b", "a", "c"} {
		if err := s.Put(ctx, "ns1", k, []byte(k)); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	if err := s.Put(ctx, "ns2", "a", []byte("other")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	items, err := s.List(ctx, "ns1", "", 2)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 2 || items[0].Key != "a" || items[1].Key != "b" {
		t.Fatalf("unexpected list: %+v", items)
	}
}
