package sqlitestore

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestStoreRoundTripAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	if err := s.Put(ctx, "perm", "user:1", []byte(`["admin"]`)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := s.Get(ctx, "perm", "user:1")
	if err != nil || string(got) != `["admin"]` {
		t.Fatalf("Get = %q %v", got, err)
	}
	if err := s.Put(ctx, "perm", "user:2", []byte(`[]`)); err != nil {
		t.Fatalf("Put2: %v", err)
	}
	list, err := s.List(ctx, "perm", "user:", 10)
	if err != nil || len(list) != 2 || list[0].Key != "user:1" {
		t.Fatalf("List = %+v %v", list, err)
	}
	if err := s.Delete(ctx, "perm", "user:2"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(ctx, "perm", "user:2"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get deleted = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	got, err = s2.Get(ctx, "perm", "user:1")
	if err != nil || string(got) != `["admin"]` {
		t.Fatalf("reopen Get = %q %v", got, err)
	}
}

func TestStoreCAS(t *testing.T) {
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	ok, err := s.CAS(ctx, "ns", "k", nil, []byte("v1"))
	if err != nil || !ok {
		t.Fatalf("create CAS = %v %v", ok, err)
	}
	ok, err = s.CAS(ctx, "ns", "k", nil, []byte("v2"))
	if err != nil || ok {
		t.Fatalf("duplicate create CAS = %v %v", ok, err)
	}
	ok, err = s.CAS(ctx, "ns", "k", []byte("v1"), []byte("v2"))
	if err != nil || !ok {
		t.Fatalf("update CAS = %v %v", ok, err)
	}
	got, _ := s.Get(ctx, "ns", "k")
	if !bytes.Equal(got, []byte("v2")) {
		t.Fatalf("value = %q", got)
	}
	ok, _ = s.CAS(ctx, "ns", "k", []byte("v1"), []byte("v3"))
	if ok {
		t.Fatal("stale CAS should fail")
	}
}

func TestStoreTTL(t *testing.T) {
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	if err := s.Put(ctx, "ns", "k", []byte("v"), state.WithTTL(50*time.Millisecond)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := s.Get(ctx, "ns", "k"); err != nil {
		t.Fatalf("Get before expiry: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	if _, err := s.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after expiry = %v", err)
	}
	// 过期后 CAS(create) 必须可重新创建。
	if ok, err := s.CAS(ctx, "ns", "k", nil, []byte("v2")); err != nil || !ok {
		t.Fatalf("CAS after expiry = %v %v", ok, err)
	}
}

func TestOpenRequiresPath(t *testing.T) {
	if _, err := Open(Config{}); err == nil {
		t.Fatal("missing path should fail")
	}
}
