package sqlitestore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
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

func sqliteStoreWithClock(t *testing.T, now func() time.Time) state.Store {
	t.Helper()
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.now = now
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStateNilValueParity(t *testing.T) { statetest.NilValueParity(t, sqliteStore) }

func TestStateListOrderParity(t *testing.T) { statetest.ListOrderParity(t, sqliteStore) }

func TestStateContextCancellation(t *testing.T) { statetest.ContextCancellation(t, sqliteStore) }

func TestStateConformance(t *testing.T) {
	statetest.RunSuite(t, statetest.Suite{New: sqliteStore, NewClocked: sqliteStoreWithClock})
}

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
	base := time.Unix(1_700_000_000, 0).UTC()
	now := base
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.Put(ctx, "ns", "live", []byte("1")); err != nil {
		t.Fatalf("Put live: %v", err)
	}
	if err := s.Put(ctx, "ns", "dead", []byte("2"), state.WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put dead: %v", err)
	}
	now = base.Add(2 * time.Minute)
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
	base := time.Unix(1_700_000_000, 0).UTC()
	now := base
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	const total = listSweepLimit + 10
	for i := range total {
		key := "dead-" + strconv.Itoa(i)
		if err := s.Put(ctx, "ns", key, []byte("x"), state.WithTTL(time.Minute)); err != nil {
			t.Fatalf("Put %s: %v", key, err)
		}
	}
	now = base.Add(2 * time.Minute)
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
	base := time.Unix(1_700_000_000, 0).UTC()
	now := base
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.Put(ctx, "ns", "k", []byte("v"), state.WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := s.Get(ctx, "ns", "k"); err != nil {
		t.Fatalf("Get before expiry: %v", err)
	}
	now = base.Add(2 * time.Minute)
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

func TestOpenCorruptDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrupt.db")
	if err := os.WriteFile(path, []byte("this is not a sqlite database"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if s, err := Open(Config{Path: path}); err == nil {
		_ = s.Close()
		t.Fatal("Open on corrupt database should fail")
	}
}

func TestBusyTimeoutPragma(t *testing.T) {
	ctx := context.Background()
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db"), BusyTimeout: 1234 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	var got int
	if err := s.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&got); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if got != 1234 {
		t.Fatalf("busy_timeout = %d, want 1234", got)
	}

	def, err := Open(Config{Path: filepath.Join(t.TempDir(), "default.db")})
	if err != nil {
		t.Fatalf("Open default: %v", err)
	}
	defer func() { _ = def.Close() }()
	var gotDefault int
	if err := def.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&gotDefault); err != nil {
		t.Fatalf("PRAGMA default busy_timeout: %v", err)
	}
	if gotDefault != 5000 {
		t.Fatalf("default busy_timeout = %d, want 5000", gotDefault)
	}
}

// DeleteIf 不得删除过期行，且过期值必须返回 false（不能被 CAS/DeleteIf 误判为匹配）。
func TestDeleteIfExpiredValue(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	now := base
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.Put(ctx, "ns", "k", []byte("v"), state.WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	now = base.Add(2 * time.Minute)
	ok, err := s.DeleteIf(ctx, "ns", "k", []byte("v"))
	if err != nil || ok {
		t.Fatalf("DeleteIf(expired) = %v, %v; want false, nil", ok, err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM state WHERE namespace = ? AND key = ?", "ns", "k").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("expired row count = %d, want 1 (DeleteIf must not delete expired rows)", count)
	}
	if _, err := s.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get expired = %v, want ErrNotFound", err)
	}
}

func TestListLimitAndClosedErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	for _, key := range []string{"c", "a", "b"} {
		if err := s.Put(ctx, "ns", key, []byte(key)); err != nil {
			t.Fatalf("Put %s: %v", key, err)
		}
	}
	items, err := s.List(ctx, "ns", "", 2)
	if err != nil {
		t.Fatalf("List limit: %v", err)
	}
	if len(items) != 2 || items[0].Key != "a" || items[1].Key != "b" {
		t.Fatalf("List limit = %+v, want [a b]", items)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// 关闭后所有方法都必须返回错误而不是 panic/静默成功。
	if _, err := s.Get(ctx, "ns", "a"); err == nil {
		t.Fatal("Get after Close should fail")
	}
	if err := s.Put(ctx, "ns", "d", []byte("d")); err == nil {
		t.Fatal("Put after Close should fail")
	}
	if _, err := s.CAS(ctx, "ns", "a", []byte("a"), []byte("x")); err == nil {
		t.Fatal("CAS after Close should fail")
	}
	if _, err := s.DeleteIf(ctx, "ns", "a", []byte("a")); err == nil {
		t.Fatal("DeleteIf after Close should fail")
	}
	if err := s.Delete(ctx, "ns", "a"); err == nil {
		t.Fatal("Delete after Close should fail")
	}
	if _, err := s.List(ctx, "ns", "", 0); err == nil {
		t.Fatal("List after Close should fail")
	}
}

func TestConcurrentOpenCloseSameDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	// 先建立 schema，避免把首次建库的锁竞争混入并发开关测试。
	init, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open init: %v", err)
	}
	if err := init.Close(); err != nil {
		t.Fatalf("Close init: %v", err)
	}

	const workers = 8
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			s, err := Open(Config{Path: path, BusyTimeout: 5 * time.Second})
			if err != nil {
				errCh <- err
				return
			}
			ctx := context.Background()
			if err := s.Put(ctx, "ns", "k"+strconv.Itoa(i), []byte("v")); err != nil {
				errCh <- err
				_ = s.Close()
				return
			}
			if err := s.Close(); err != nil {
				errCh <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent open/put/close: %v", err)
	}

	final, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open final: %v", err)
	}
	defer func() { _ = final.Close() }()
	items, err := final.List(context.Background(), "ns", "", 0)
	if err != nil {
		t.Fatalf("List final: %v", err)
	}
	if len(items) != workers {
		t.Fatalf("final items = %d, want %d", len(items), workers)
	}
}
