package state

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

func TestMemoryExporterReplaceScopeTTLASCIAndUnicode(t *testing.T) {
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	now := base
	store := NewMemoryWithClock(func() time.Time { return now })
	ctx := context.Background()

	if err := store.Put(ctx, "acct/fsm", "session-键", []byte("值-1"), WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put TTL: %v", err)
	}
	if err := store.Put(ctx, "acct/fsm", "empty", nil); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if err := store.Put(ctx, "acct/cache", "c", []byte("cache")); err != nil {
		t.Fatalf("Put cache: %v", err)
	}
	if err := store.Put(ctx, "acct/ttl", "only", []byte("t"), WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put ttl-only: %v", err)
	}
	namespaces, err := store.ListNamespaces(ctx)
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	if len(namespaces) != 3 || namespaces[0] != "acct/cache" || namespaces[1] != "acct/fsm" || namespaces[2] != "acct/ttl" {
		t.Fatalf("ListNamespaces = %v", namespaces)
	}
	entries, err := store.ExportNamespace(ctx, "acct/fsm")
	if err != nil {
		t.Fatalf("ExportNamespace: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("ExportNamespace len = %d, want 2", len(entries))
	}
	if entries[0].Key != "empty" || entries[0].Value == nil || len(entries[0].Value) != 0 {
		t.Fatalf("empty entry = %+v, want non-nil empty value", entries[0])
	}
	if entries[1].Key != "session-键" || entries[1].ExpiresAt == nil || !entries[1].ExpiresAt.Equal(base.Add(time.Hour)) {
		t.Fatalf("unicode TTL entry = %+v", entries[1])
	}
	// 时钟推进到 TTL 之后，导出必须跳过过期记录且 ListNamespaces 不再包含仅剩过期项的 namespace。
	now = base.Add(2 * time.Hour)
	after, err := store.ExportNamespace(ctx, "acct/fsm")
	if err != nil || len(after) != 1 || after[0].Key != "empty" {
		t.Fatalf("ExportNamespace after expiry = (%v, %v), want only permanent empty key", after, err)
	}
	if after, err := store.ExportNamespace(ctx, "acct/ttl"); err != nil || len(after) != 0 {
		t.Fatalf("ExportNamespace ttl after expiry = (%v, %v), want empty", after, err)
	}
	namespaces, err = store.ListNamespaces(ctx)
	if err != nil {
		t.Fatalf("ListNamespaces after expiry: %v", err)
	}
	if len(namespaces) != 2 || namespaces[0] != "acct/cache" || namespaces[1] != "acct/fsm" {
		t.Fatalf("ListNamespaces after expiry = %v, want [acct/cache acct/fsm]", namespaces)
	}

	// ReplaceScope 替换整个 store 并保留带 TTL/空值/Unicode 数据。
	newExpiry := now.Add(30 * time.Minute)
	err = store.ReplaceScope(ctx, "", []Entry{
		{Namespace: "acct/new", Key: "ttl-键", Value: []byte("v"), ExpiresAt: &newExpiry},
		{Namespace: "acct/new", Key: "nil", Value: nil},
		{Namespace: "acct/new", Key: "expired", Value: []byte("dead"), ExpiresAt: new(now.Add(-time.Minute))},
	})
	if err != nil {
		t.Fatalf("ReplaceScope: %v", err)
	}
	if _, err := store.Get(ctx, "acct/cache", "c"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old key after ReplaceScope = %v, want ErrNotFound", err)
	}
	if _, err := store.Get(ctx, "acct/new", "expired"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired entry was not skipped: %v", err)
	}
	got, err := store.Get(ctx, "acct/new", "ttl-键")
	if err != nil || string(got) != "v" {
		t.Fatalf("Get new = (%q, %v)", got, err)
	}
	entries, err = store.ExportNamespace(ctx, "acct/new")
	if err != nil || len(entries) != 2 || entries[0].Key != "nil" || entries[1].Key != "ttl-键" {
		t.Fatalf("ExportNamespace after ReplaceScope = (%+v, %v)", entries, err)
	}
	if entries[1].ExpiresAt == nil || !entries[1].ExpiresAt.Equal(newExpiry) {
		t.Fatalf("TTL after ReplaceScope = %+v, want %v", entries[1].ExpiresAt, newExpiry)
	}
	// CAS 语义保留：匹配值可写且 TTL 保留，不匹配失败不写。
	if ok, err := store.CAS(ctx, "acct/new", "ttl-键", []byte("v"), []byte("v2")); err != nil || !ok {
		t.Fatalf("CAS = (%v, %v)", ok, err)
	}
	entries, _ = store.ExportNamespace(ctx, "acct/new")
	if entries[1].ExpiresAt == nil || !entries[1].ExpiresAt.Equal(newExpiry) {
		t.Fatalf("CAS lost TTL: %+v", entries[1].ExpiresAt)
	}
	if ok, err := store.CAS(ctx, "acct/new", "ttl-键", []byte("wrong"), []byte("v3")); err != nil || ok {
		t.Fatalf("CAS mismatch = (%v, %v), want false,nil", ok, err)
	}
	if ok, err := DeleteIf(ctx, store, "acct/new", "ttl-键", []byte("v2")); err != nil || !ok {
		t.Fatalf("DeleteIf = (%v, %v), want true,nil", ok, err)
	}
}

func TestMemoryReplaceScopePrefixPreservesOtherNamespaces(t *testing.T) {
	ctx := context.Background()
	store := NewMemory()
	if err := store.Put(ctx, "a/fsm", "k", []byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "b/fsm", "k", []byte("keep")); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceScope(ctx, "a/", []Entry{{Namespace: "a/fsm", Key: "new", Value: []byte("v")}}); err != nil {
		t.Fatalf("ReplaceScope prefix: %v", err)
	}
	if _, err := store.Get(ctx, "a/fsm", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old key in scope = %v, want ErrNotFound", err)
	}
	if got, err := store.Get(ctx, "b/fsm", "k"); err != nil || string(got) != "keep" {
		t.Fatalf("other namespace = (%q, %v), want keep", got, err)
	}
	if err := store.ReplaceScope(ctx, "a/", []Entry{{Namespace: "b/fsm", Key: "x", Value: []byte("v")}}); err == nil {
		t.Fatal("ReplaceScope accepted entry outside scope")
	}
}

func TestSnapshotAllFilteredChecksumAndValidation(t *testing.T) {
	ctx := context.Background()
	store := NewMemory()
	if err := store.Put(ctx, "acct/fsm", "b", []byte("2")); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "acct/fsm", "a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "acct/acl", "x", []byte("y")); err != nil {
		t.Fatal(err)
	}
	all, err := SnapshotAll(ctx, store)
	if err != nil {
		t.Fatalf("SnapshotAll: %v", err)
	}
	if len(all) != 3 || all[0].Namespace != "acct/acl" || all[1].Key != "a" || all[2].Key != "b" {
		t.Fatalf("SnapshotAll order = %+v", all)
	}
	filtered, err := SnapshotFiltered(ctx, store, "acct/fsm")
	if err != nil || len(filtered) != 2 {
		t.Fatalf("SnapshotFiltered = (%+v, %v), want 2", filtered, err)
	}
	if ChecksumEntries(all) != ChecksumEntries([]Entry{all[2], all[0], all[1]}) {
		t.Fatal("ChecksumEntries must be order-independent")
	}
	modified := []Entry{all[0], all[1], {Namespace: all[2].Namespace, Key: all[2].Key, Value: []byte("changed")}}
	if ChecksumEntries(all) == ChecksumEntries(modified) {
		t.Fatal("ChecksumEntries did not detect value change")
	}
	if _, err := ValidateEntries("acct/", []Entry{{Namespace: "acct/a", Key: "k"}, {Namespace: "acct/a", Key: "k"}}); err == nil {
		t.Fatal("ValidateEntries accepted duplicate")
	}
	if _, err := ValidateEntries("acct/", []Entry{{Namespace: "other/a", Key: "k"}}); err == nil {
		t.Fatal("ValidateEntries accepted out-of-scope entry")
	}
}

func TestSnapshotUnsupportedStoreReturnsTypedError(t *testing.T) {
	ctx := context.Background()
	var store Store = &minimalStore{}
	if _, err := SnapshotAll(ctx, store); !errors.Is(err, ErrUnsupportedOperation) {
		t.Fatalf("SnapshotAll unsupported store = %v, want ErrUnsupportedOperation", err)
	}
}

type minimalStore struct{}

func (m *minimalStore) Get(context.Context, string, string) ([]byte, error) {
	return nil, ErrNotFound
}
func (m *minimalStore) Put(context.Context, string, string, []byte, ...Opt) error { return nil }
func (m *minimalStore) CAS(context.Context, string, string, []byte, []byte) (bool, error) {
	return false, nil
}
func (m *minimalStore) Delete(context.Context, string, string) error { return nil }
func (m *minimalStore) List(context.Context, string, string, int) ([]KV, error) {
	return nil, nil
}

func TestLiveEntriesDropsExpired(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	expired := now.Add(-time.Second)
	future := now.Add(time.Second)
	entries := []Entry{
		{Namespace: "n", Key: "a", Value: []byte("a")},
		{Namespace: "n", Key: "b", Value: []byte("b"), ExpiresAt: &expired},
		{Namespace: "n", Key: "c", Value: []byte("c"), ExpiresAt: &future},
	}
	live := LiveEntries(entries, now)
	if len(live) != 2 || !bytes.Equal(live[0].Value, []byte("a")) || !bytes.Equal(live[1].Value, []byte("c")) {
		t.Fatalf("LiveEntries = %+v", live)
	}
}
