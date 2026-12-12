package redisstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/statetest"
)

// 修复 #276：Redis 与其它后端共享同一套一致性用例；未设置 REDIS_URL 时跳过。
func redisStore(t *testing.T) state.Store {
	t.Helper()
	s, _ := testStore(t)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStateNilValueParity(t *testing.T) { statetest.NilValueParity(t, redisStore) }

func TestStateListOrderParity(t *testing.T) { statetest.ListOrderParity(t, redisStore) }

func TestStateContextCancellation(t *testing.T) { statetest.ContextCancellation(t, redisStore) }

func TestStateConformance(t *testing.T) { statetest.Run(t, redisStore) }

func testStore(t *testing.T) (*Store, *redis.Client) {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis state integration test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	s, err := Open(context.Background(), Config{
		Client: client,
		Prefix: fmt.Sprintf("teststate:%d:", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return s, client
}

func TestStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	defer s.Close()

	if err := s.Put(ctx, "perm", "u1", []byte("admin")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := s.Get(ctx, "perm", "u1")
	if err != nil || string(got) != "admin" {
		t.Fatalf("Get = %q %v", got, err)
	}
	if err := s.Put(ctx, "perm", "u2", []byte("user")); err != nil {
		t.Fatalf("Put2: %v", err)
	}
	list, err := s.List(ctx, "perm", "u", 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("List = %+v %v", list, err)
	}
	if err := s.Delete(ctx, "perm", "u2"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(ctx, "perm", "u2"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get deleted = %v", err)
	}
}

func TestStoreCAS(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	defer s.Close()

	ok, err := s.CAS(ctx, "ns", "k", nil, []byte("v1"))
	if err != nil || !ok {
		t.Fatalf("create = %v %v", ok, err)
	}
	ok, _ = s.CAS(ctx, "ns", "k", nil, []byte("v2"))
	if ok {
		t.Fatal("duplicate create should fail")
	}
	ok, err = s.CAS(ctx, "ns", "k", []byte("v1"), []byte("v2"))
	if err != nil || !ok {
		t.Fatalf("update = %v %v", ok, err)
	}
	got, _ := s.Get(ctx, "ns", "k")
	if !bytes.Equal(got, []byte("v2")) {
		t.Fatalf("value = %q", got)
	}
	// 修复 #230：普通 CAS 不匹配统一返回 (false, nil)。
	ok, err = s.CAS(ctx, "ns", "k", []byte("v1"), []byte("v3"))
	if ok || err != nil {
		t.Fatalf("stale CAS = %v %v; want false, nil", ok, err)
	}
	ok, err = s.CAS(ctx, "ns", "missing", []byte("v1"), []byte("v3"))
	if ok || err != nil {
		t.Fatalf("missing CAS = %v %v; want false, nil", ok, err)
	}
}

func TestStoreTTL(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	defer s.Close()

	if err := s.Put(ctx, "ns", "k", []byte("v"), state.WithTTL(50*time.Millisecond)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := s.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get expired = %v", err)
	}
}
