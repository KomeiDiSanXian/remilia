package state

import (
	"context"
	"errors"
	"strconv"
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

// 修复 #195：List 必须顺带清理过期的内存条目，而不仅仅是过滤结果。
func TestListSweepsExpiredEntries(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	s := newMemoryWithClock(func() time.Time { return now })
	if err := s.Put(ctx, "ns", "live", []byte("1")); err != nil {
		t.Fatalf("Put live: %v", err)
	}
	if err := s.Put(ctx, "ns", "dead", []byte("2"), WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put dead: %v", err)
	}
	now = now.Add(2 * time.Minute)
	items, err := s.List(ctx, "ns", "", 10)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 || items[0].Key != "live" {
		t.Fatalf("List = %+v, want only live", items)
	}
	s.mu.Lock()
	_, retained := s.data["ns"]["dead"]
	s.mu.Unlock()
	if retained {
		t.Fatal("expired entry retained after List")
	}
}

// 过期条目很多时清理必须有界，但 List 结果仍不能包含过期项。
func TestListSweepIsBoundedButFiltersAllExpired(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	s := newMemoryWithClock(func() time.Time { return now })
	const total = listSweepLimit + 10
	for i := 0; i < total; i++ {
		key := "dead-" + strconv.Itoa(i)
		if err := s.Put(ctx, "ns", key, []byte("x"), WithTTL(time.Minute)); err != nil {
			t.Fatalf("Put %s: %v", key, err)
		}
	}
	now = now.Add(2 * time.Minute)
	items, err := s.List(ctx, "ns", "", 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("List returned %d expired items", len(items))
	}
	s.mu.Lock()
	remaining := len(s.data["ns"])
	s.mu.Unlock()
	if remaining == 0 {
		t.Fatal("sweep was not bounded")
	}
	if remaining > total-listSweepLimit {
		t.Fatalf("swept %d entries in one List, want at most %d", total-remaining, listSweepLimit)
	}
}

func TestCAS(t *testing.T) {
	ctx := context.Background()
	s := NewMemory()
	if ok, err := s.CAS(ctx, "plugin", "k", nil, []byte("v1")); err != nil || !ok {
		t.Fatalf("create CAS = %v, %v", ok, err)
	}
	// 修复 #230：CAS 期望值不匹配统一返回 (false, nil)，与 file/sqlite/redis 一致。
	if ok, err := s.CAS(ctx, "plugin", "k", nil, []byte("v1")); err != nil || ok {
		t.Fatalf("duplicate create CAS = %v, %v; want false, nil", ok, err)
	}
	if ok, err := s.CAS(ctx, "plugin", "k", []byte("wrong"), []byte("v2")); err != nil || ok {
		t.Fatalf("mismatch CAS = %v, %v; want false, nil", ok, err)
	}
	if ok, err := s.CAS(ctx, "missing", "k", []byte("v1"), []byte("v2")); err != nil || ok {
		t.Fatalf("missing CAS = %v, %v; want false, nil", ok, err)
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
