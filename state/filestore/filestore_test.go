package filestore

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/statetest"
)

// 修复 #276：filestore 与其它后端共享同一套一致性用例。
func filestoreStore(t *testing.T) state.Store {
	t.Helper()
	s, err := Open(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func TestStateNilValueParity(t *testing.T) { statetest.NilValueParity(t, filestoreStore) }

func TestStateListOrderParity(t *testing.T) { statetest.ListOrderParity(t, filestoreStore) }

func TestStateConformance(t *testing.T) { statetest.Run(t, filestoreStore) }

// 修复 #276：filestore 必须和其它后端一样响应 ctx 取消。
func TestFilestoreHonorsContext(t *testing.T) { statetest.ContextCancellation(t, filestoreStore) }

func TestStoreRoundTripAndPersistence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(Config{Dir: dir})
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

	// 重新打开验证落盘。
	s2, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, err = s2.Get(ctx, "perm", "user:1")
	if err != nil || string(got) != `["admin"]` {
		t.Fatalf("reopen Get = %q %v", got, err)
	}
}

func TestStoreCAS(t *testing.T) {
	s, err := Open(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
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
	s, err := Open(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	if err := s.Put(ctx, "ns", "k", []byte("v"), state.WithTTL(2*time.Second)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := s.Get(ctx, "ns", "k"); err != nil {
		t.Fatalf("Get before expiry: %v", err)
	}
	time.Sleep(3 * time.Second)
	if _, err := s.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after expiry = %v", err)
	}
}

func TestOpenRequiresDir(t *testing.T) {
	if _, err := Open(Config{}); err == nil {
		t.Fatal("missing dir should fail")
	}
}

// 修复 #181：大 namespace 的写放大应可配置为硬上限；达到上限后拒绝新增 key，
// 但已有 key 的更新仍然允许，避免 ACL 等覆盖写被容量限制误伤。
func TestMaxEntriesBlocksLargeNamespace(t *testing.T) {
	s, err := Open(Config{Dir: t.TempDir(), MaxEntries: 2})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	for _, key := range []string{"a", "b"} {
		if err := s.Put(ctx, "ns", key, []byte("v")); err != nil {
			t.Fatalf("Put(%s): %v", key, err)
		}
	}
	if err := s.Put(ctx, "ns", "c", []byte("v")); !errors.Is(err, ErrNamespaceFull) {
		t.Fatalf("Put over limit = %v, want ErrNamespaceFull", err)
	}
	if err := s.Put(ctx, "ns", "a", []byte("v2")); err != nil {
		t.Fatalf("update existing key: %v", err)
	}
	if ok, err := s.CAS(ctx, "ns", "c", nil, []byte("v")); ok || !errors.Is(err, ErrNamespaceFull) {
		t.Fatalf("CAS create over limit = %v, %v; want false, ErrNamespaceFull", ok, err)
	}
	// 其它 namespace 有独立上限。
	if err := s.Put(ctx, "other", "a", []byte("v")); err != nil {
		t.Fatalf("Put other namespace: %v", err)
	}
	if _, err := Open(Config{Dir: t.TempDir(), MaxEntries: -1}); err == nil {
		t.Fatal("negative MaxEntries should fail")
	}
}
