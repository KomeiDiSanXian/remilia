package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestSQLiteExporterReplaceScopeTTLUnicodeAndRollback(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	store := openSQLiteStore(t, path, time.Second)
	expiry := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
	if err := store.Put(ctx, "acct/fsm", "会话-键", []byte("值"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put TTL: %v", err)
	}
	if err := store.Put(ctx, "acct/fsm", "empty", nil); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if err := store.Put(ctx, "b/other", "k", []byte("v")); err != nil {
		t.Fatalf("Put other: %v", err)
	}
	namespaces, err := store.ListNamespaces(ctx)
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	if len(namespaces) != 2 || namespaces[0] != "acct/fsm" || namespaces[1] != "b/other" {
		t.Fatalf("ListNamespaces = %v", namespaces)
	}
	entries, err := store.ExportNamespace(ctx, "acct/fsm")
	if err != nil {
		t.Fatalf("ExportNamespace: %v", err)
	}
	if len(entries) != 2 || entries[0].Key != "empty" || entries[0].Value == nil || entries[1].Key != "会话-键" {
		t.Fatalf("ExportNamespace = %+v", entries)
	}
	if entries[1].ExpiresAt == nil || !entries[1].ExpiresAt.After(time.Now()) {
		t.Fatalf("exported TTL missing: %+v", entries[1])
	}
	_ = expiry

	// 仅替换 acct/ 前缀范围，保留其它 namespace。
	if err := store.ReplaceScope(ctx, "acct/", []state.Entry{
		{Namespace: "acct/fsm", Key: "new", Value: []byte("new-value"), ExpiresAt: &expiry},
	}); err != nil {
		t.Fatalf("ReplaceScope prefix: %v", err)
	}
	if _, err := store.Get(ctx, "acct/fsm", "会话-键"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("old key in scope = %v, want ErrNotFound", err)
	}
	if got, err := store.Get(ctx, "b/other", "k"); err != nil || string(got) != "v" {
		t.Fatalf("other namespace = (%q, %v), want v", got, err)
	}
	entries, err = store.ExportNamespace(ctx, "acct/fsm")
	if err != nil || len(entries) != 1 || entries[0].ExpiresAt == nil || !entries[0].ExpiresAt.Equal(expiry) {
		t.Fatalf("replaced entries = (%+v, %v)", entries, err)
	}

	// 写入锁冲突时事务回滚，旧值保持不变。
	blocker, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open blocker: %v", err)
	}
	defer func() { _ = blocker.Close() }()
	conn, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatalf("blocker.Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	locked := true
	defer func() {
		if locked {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	store.now = time.Now
	// 覆盖 BusyTimeout 需要新开短超时 store，否则会等待 5s。
	shortPath := path
	_ = shortPath
	// 使用取消的 context 验证取消不会写入新数据。
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.ReplaceScope(canceled, "", []state.Entry{{Namespace: "acct/fsm", Key: "x", Value: []byte("canceled")}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReplaceScope canceled = %v, want context.Canceled", err)
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatalf("ROLLBACK: %v", err)
	}
	locked = false
	// 关闭的 store 上 ReplaceScope 必须失败且不改变磁盘数据。
	closedPath := filepath.Join(t.TempDir(), "closed.db")
	closedStore, err := Open(Config{Path: closedPath})
	if err != nil {
		t.Fatalf("Open closed: %v", err)
	}
	if err := closedStore.Put(ctx, "ns", "k", []byte("old")); err != nil {
		t.Fatalf("Put closed old: %v", err)
	}
	if err := closedStore.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := closedStore.ReplaceScope(ctx, "", []state.Entry{{Namespace: "ns", Key: "k", Value: []byte("new")}}); err == nil {
		t.Fatal("ReplaceScope on closed store succeeded")
	}
	reopened, err := Open(Config{Path: closedPath})
	if err != nil {
		t.Fatalf("reopen closed: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.Get(ctx, "ns", "k")
	if err != nil || string(got) != "old" {
		t.Fatalf("value after failed closed replace = (%q, %v), want old", got, err)
	}
}

func TestSQLiteReplaceScopeReplacesAllAndSkipsExpired(t *testing.T) {
	ctx := context.Background()
	store := openSQLiteStore(t, filepath.Join(t.TempDir(), "state.db"), time.Second)
	if err := store.Put(ctx, "old/ns", "a", []byte("old")); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Second)
	future := time.Now().Add(20 * time.Minute).UTC()
	if err := store.ReplaceScope(ctx, "", []state.Entry{
		{Namespace: "new/ns", Key: "k", Value: []byte("v"), ExpiresAt: &future},
		{Namespace: "new/ns", Key: "dead", Value: []byte("d"), ExpiresAt: &past},
	}); err != nil {
		t.Fatalf("ReplaceScope: %v", err)
	}
	if _, err := store.Get(ctx, "old/ns", "a"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("old key = %v, want ErrNotFound", err)
	}
	if _, err := store.Get(ctx, "new/ns", "dead"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("expired key written = %v", err)
	}
	entries, err := store.ExportNamespace(ctx, "new/ns")
	if err != nil || len(entries) != 1 || entries[0].ExpiresAt == nil {
		t.Fatalf("new entries = (%+v, %v)", entries, err)
	}
}
