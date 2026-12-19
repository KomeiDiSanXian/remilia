package redisstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestRedisNamespaceKeyCodecLosslessAndColonFreeUnchanged(t *testing.T) {
	namespaces := []string{
		"default/onebot/10001/fsm",
		"default/onebot/10001/connector:feed",
		"default/onebot/10001/connector:feed:cursor",
		"tenant:acme/identity",
		"percent%raw",
		"percent%3Araw",
		"mixed:a%b:c",
	}
	seen := make(map[string]string, len(namespaces))
	for _, ns := range namespaces {
		encoded := encodeNamespace(ns)
		if strings.Contains(encoded, ":") {
			t.Fatalf("encodeNamespace(%q) = %q, still contains raw colon", ns, encoded)
		}
		if !strings.ContainsAny(ns, "%:") && encoded != ns {
			t.Fatalf("colon/percent-free namespace %q changed to %q", ns, encoded)
		}
		if prev, dup := seen[encoded]; dup {
			t.Fatalf("encodeNamespace collision: %q and %q both encode to %q", prev, ns, encoded)
		}
		seen[encoded] = ns
		decoded, ok := decodeNamespace(encoded)
		if !ok || decoded != ns {
			t.Fatalf("decodeNamespace(encodeNamespace(%q)) = (%q, %v)", ns, decoded, ok)
		}
		// 通过真实 Store 键布局验证 parseKey 能无损反解 namespace/key。
		s := &Store{prefix: "state:"}
		full := s.k(ns, "key:with:colons")
		gotNS, gotKey, err := s.parseKey(full)
		if err != nil {
			t.Fatalf("parseKey(%q): %v", full, err)
		}
		if gotNS != ns || gotKey != "key:with:colons" {
			t.Fatalf("parseKey(%q) = (%q, %q), want (%q, %q)", full, gotNS, gotKey, ns, "key:with:colons")
		}
	}
	for _, bad := range []string{"connector%3", "connector%ZZ", "connector%", "connector%2"} {
		if decoded, ok := decodeNamespace(bad); ok {
			t.Fatalf("decodeNamespace(%q) = %q, want failure for malformed escape", bad, decoded)
		}
	}
	s := &Store{prefix: "state:"}
	for _, full := range []string{"other:ns:key", "state:broken", "state:connector%ZZ:key", "state::key", "state:ns:"} {
		if _, _, err := s.parseKey(full); !errors.Is(err, state.ErrUnsupportedKey) {
			t.Fatalf("parseKey(%q) error = %v, want ErrUnsupportedKey", full, err)
		}
	}
}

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

// TestRedisConnectorNamespaceRoundTrip 需要 REDIS_URL；验证 connector:<name>
// 等含冒号 namespace 在 Redis Put/List/Export/ReplaceScope 中无损往返（#535）。
func TestRedisConnectorNamespaceRoundTrip(t *testing.T) {
	ctx := context.Background()
	store, client := testStore(t)
	ns := "default/onebot/10001/connector:feed"
	plainNS := "default/onebot/10001/fsm"
	if err := store.Put(ctx, ns, "cursor", []byte(`{"seen":["a"]}`)); err != nil {
		t.Fatalf("Put connector cursor: %v", err)
	}
	if err := store.Put(ctx, ns, "health:last", []byte("ok"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put connector health: %v", err)
	}
	if err := store.Put(ctx, ns+":nested", "k:1", []byte("nested")); err != nil {
		t.Fatalf("Put nested connector namespace: %v", err)
	}
	if err := store.Put(ctx, plainNS, "user:1", []byte("plain")); err != nil {
		t.Fatalf("Put plain namespace with colon key: %v", err)
	}
	// 原始 Redis 键使用编码后的 namespace，不含未转义冒号作为分隔冲突。
	rawKey := store.prefix + "default/onebot/10001/connector%3Afeed:cursor"
	if err := client.Get(ctx, rawKey).Err(); err != nil {
		t.Fatalf("encoded connector key missing %q: %v", rawKey, err)
	}
	namespaces, err := store.ListNamespaces(ctx)
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	wantNS := map[string]bool{ns: false, ns + ":nested": false, plainNS: false}
	for _, got := range namespaces {
		if _, ok := wantNS[got]; !ok {
			t.Fatalf("unexpected namespace %q in %v", got, namespaces)
		}
		wantNS[got] = true
	}
	for name, found := range wantNS {
		if !found {
			t.Fatalf("ListNamespaces missing %q: %v", name, namespaces)
		}
	}
	entries, err := store.ExportNamespace(ctx, ns)
	if err != nil {
		t.Fatalf("ExportNamespace(%q): %v", ns, err)
	}
	if len(entries) != 2 || entries[0].Key != "cursor" || entries[1].Key != "health:last" {
		t.Fatalf("ExportNamespace(%q) = %+v", ns, entries)
	}
	if entries[1].ExpiresAt == nil {
		t.Fatalf("connector health TTL lost: %+v", entries[1])
	}
	// ReplaceScope 以账号前缀原子替换时必须保留含冒号 namespace。
	if err := store.ReplaceScope(ctx, "default/onebot/10001/", []state.Entry{
		{Namespace: ns, Key: "cursor", Value: []byte(`{"seen":["b"]}`)},
		{Namespace: plainNS, Key: "user:1", Value: []byte("plain2")},
	}); err != nil {
		t.Fatalf("ReplaceScope: %v", err)
	}
	got, err := store.Get(ctx, ns, "cursor")
	if err != nil || string(got) != `{"seen":["b"]}` {
		t.Fatalf("Get connector cursor after ReplaceScope = (%q, %v)", got, err)
	}
	if _, err := store.Get(ctx, ns, "health:last"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("old connector health after ReplaceScope = %v, want ErrNotFound", err)
	}
	items, err := store.List(ctx, ns, "", 0)
	if err != nil || len(items) != 1 || items[0].Key != "cursor" {
		t.Fatalf("List connector namespace = (%+v, %v)", items, err)
	}
}
