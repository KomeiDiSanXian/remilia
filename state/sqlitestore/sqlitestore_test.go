package sqlitestore

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/statetest"
)

// 修复 #276：sqlite 与其它后端共享同一套一致性用例。
func sqliteStore(t *testing.T) state.Store {
	t.Helper()
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStateNilValueParity(t *testing.T) { statetest.NilValueParity(t, sqliteStore) }

func TestStateListOrderParity(t *testing.T) { statetest.ListOrderParity(t, sqliteStore) }

func TestStateContextCancellation(t *testing.T) { statetest.ContextCancellation(t, sqliteStore) }

func TestStateConformance(t *testing.T) { statetest.Run(t, sqliteStore) }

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

// 修复 #209：SQLite 的 substr 按字符计数，List 必须用 length(prefix) 过滤，
// 不能用 len(prefix) 的字节长度，否则非 ASCII 前缀会返回空列表。
func TestStoreListNonASCIIPrefix(t *testing.T) {
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	for _, item := range []struct {
		key   string
		value string
	}{
		{"用户/a", "1"},
		{"用户/b", "2"},
		{"other/c", "3"},
	} {
		if err := s.Put(ctx, "ns", item.key, []byte(item.value)); err != nil {
			t.Fatalf("Put %s: %v", item.key, err)
		}
	}

	items, err := s.List(ctx, "ns", "用户/", 10)
	if err != nil {
		t.Fatalf("List non-ASCII: %v", err)
	}
	if len(items) != 2 || items[0].Key != "用户/a" || items[1].Key != "用户/b" {
		t.Fatalf("List non-ASCII = %+v, want 用户/a and 用户/b", items)
	}

	items, err = s.List(ctx, "ns", "other/", 10)
	if err != nil || len(items) != 1 || items[0].Key != "other/c" {
		t.Fatalf("List ASCII = %+v %v, want other/c", items, err)
	}
	items, err = s.List(ctx, "ns", "", 10)
	if err != nil || len(items) != 3 {
		t.Fatalf("List all = %+v %v, want 3 items", items, err)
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

// 修复 #197：Put(nil) 必须与 memory/file 后端一致，写入空值而不是触发 NOT NULL。
func TestStorePutNilValue(t *testing.T) {
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	if err := s.Put(ctx, "ns", "nil", nil); err != nil {
		t.Fatalf("Put(nil): %v", err)
	}
	got, err := s.Get(ctx, "ns", "nil")
	if err != nil {
		t.Fatalf("Get(nil): %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("Get(nil) = %#v, want empty non-nil value", got)
	}
	if err := s.Put(ctx, "ns", "nil", []byte("v")); err != nil {
		t.Fatalf("overwrite nil: %v", err)
	}
	got, err = s.Get(ctx, "ns", "nil")
	if err != nil || string(got) != "v" {
		t.Fatalf("Get after overwrite = %q %v", got, err)
	}
	if ok, err := s.CAS(ctx, "ns", "nil", []byte("v"), nil); err != nil || !ok {
		t.Fatalf("CAS to nil = %v %v", ok, err)
	}
	got, err = s.Get(ctx, "ns", "nil")
	if err != nil || len(got) != 0 {
		t.Fatalf("Get after CAS nil = %#v %v", got, err)
	}
}

// 修复 #195：List 必须顺带删除过期的 SQLite 行，而不仅仅是过滤结果。
func TestListSweepsExpiredRows(t *testing.T) {
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	if err := s.Put(ctx, "ns", "live", []byte("1")); err != nil {
		t.Fatalf("Put live: %v", err)
	}
	if err := s.Put(ctx, "ns", "dead", []byte("2"), state.WithTTL(20*time.Millisecond)); err != nil {
		t.Fatalf("Put dead: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	items, err := s.List(ctx, "ns", "", 10)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 || items[0].Key != "live" {
		t.Fatalf("List = %+v, want only live", items)
	}
	var count int
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM state WHERE namespace = ? AND key = ?", "ns", "dead").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("expired row retained after List: %d", count)
	}
}

// 过期行很多时清理必须有界，但 List 结果仍不能包含过期行。
func TestListSweepIsBounded(t *testing.T) {
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	const total = listSweepLimit + 10
	for i := 0; i < total; i++ {
		key := "dead-" + strconv.Itoa(i)
		if err := s.Put(ctx, "ns", key, []byte("x"), state.WithTTL(10*time.Millisecond)); err != nil {
			t.Fatalf("Put %s: %v", key, err)
		}
	}
	time.Sleep(25 * time.Millisecond)
	if items, err := s.List(ctx, "ns", "", 0); err != nil || len(items) != 0 {
		t.Fatalf("List = %d items, %v", len(items), err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM state WHERE namespace = ?", "ns").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count == 0 {
		t.Fatal("sweep was not bounded")
	}
	if swept := total - count; swept > listSweepLimit {
		t.Fatalf("swept %d rows in one List, want at most %d", swept, listSweepLimit)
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
