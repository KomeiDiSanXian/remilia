package redisstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestRedisExporterReplaceScopeTTLAndUnsupportedKeys 需要 REDIS_URL；未配置时显式跳过。
func TestRedisExporterReplaceScopeTTLAndUnsupportedKeys(t *testing.T) {
	ctx := context.Background()
	store, client := testStore(t)
	if err := store.Put(ctx, "a/fsm", "会话", []byte("值"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put TTL: %v", err)
	}
	if err := store.Put(ctx, "a/fsm", "empty", nil); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if err := store.Put(ctx, "b/fsm", "keep", []byte("v")); err != nil {
		t.Fatalf("Put b: %v", err)
	}
	namespaces, err := store.ListNamespaces(ctx)
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	if len(namespaces) < 2 {
		t.Fatalf("ListNamespaces = %v, want a/fsm and b/fsm", namespaces)
	}
	entries, err := store.ExportNamespace(ctx, "a/fsm")
	if err != nil {
		t.Fatalf("ExportNamespace: %v", err)
	}
	if len(entries) != 2 || entries[0].Key != "empty" || entries[0].Value == nil || entries[1].Key != "会话" {
		t.Fatalf("ExportNamespace = %+v", entries)
	}
	if entries[1].ExpiresAt == nil || !entries[1].ExpiresAt.After(time.Now()) {
		t.Fatalf("exported TTL missing: %+v", entries[1])
	}
	// 仅替换 a/ 前缀，b/ 保留。
	expiry := time.Now().Add(30 * time.Minute).UTC()
	if err := store.ReplaceScope(ctx, "a/", []state.Entry{
		{Namespace: "a/fsm", Key: "new", Value: []byte("新值"), ExpiresAt: &expiry},
	}); err != nil {
		t.Fatalf("ReplaceScope: %v", err)
	}
	if _, err := store.Get(ctx, "a/fsm", "会话"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("old key = %v, want ErrNotFound", err)
	}
	if got, err := store.Get(ctx, "b/fsm", "keep"); err != nil || string(got) != "v" {
		t.Fatalf("other scope = (%q, %v), want v", got, err)
	}
	ttl, err := store.TTL(ctx, "a/fsm", "new")
	if err != nil || ttl <= 0 || ttl > 30*time.Minute {
		t.Fatalf("TTL after ReplaceScope = (%v, %v), want (0, 30m]", ttl, err)
	}
	items, err := store.List(ctx, "a/fsm", "", 0)
	if err != nil || len(items) != 1 || string(items[0].Value) != "新值" {
		t.Fatalf("List after replace = (%+v, %v)", items, err)
	}
	if ok, err := store.CAS(ctx, "a/fsm", "new", []byte("新值"), []byte("cas")); err != nil || !ok {
		t.Fatalf("CAS = (%v, %v)", ok, err)
	}
	ttl, err = store.TTL(ctx, "a/fsm", "new")
	if err != nil || ttl <= 0 || ttl > 30*time.Minute {
		t.Fatalf("TTL after CAS = (%v, %v), want preserved expiring", ttl, err)
	}
	// 不支持布局的键必须显式报告，不能被静默忽略。
	if err := client.Set(ctx, store.prefix+"broken", "x", 0).Err(); err != nil {
		t.Fatalf("Set malformed key: %v", err)
	}
	if _, err := store.ListNamespaces(ctx); !errors.Is(err, state.ErrUnsupportedKey) {
		t.Fatalf("ListNamespaces malformed key = %v, want ErrUnsupportedKey", err)
	}
	if err := store.ReplaceScope(ctx, "", nil); !errors.Is(err, state.ErrUnsupportedKey) {
		t.Fatalf("ReplaceScope malformed existing key = %v, want ErrUnsupportedKey", err)
	}
}
