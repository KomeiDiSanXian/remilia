package filestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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

func filestoreStoreWithClock(t *testing.T, now func() time.Time) state.Store {
	t.Helper()
	s, err := Open(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.now = now
	return s
}

func TestStateNilValueParity(t *testing.T) { statetest.NilValueParity(t, filestoreStore) }

func TestStateListOrderParity(t *testing.T) { statetest.ListOrderParity(t, filestoreStore) }

func TestStateConformance(t *testing.T) {
	statetest.RunSuite(t, statetest.Suite{New: filestoreStore, NewClocked: filestoreStoreWithClock})
}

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
	base := time.Unix(1_700_000_000, 0).UTC()
	now := base
	dir := t.TempDir()
	s, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.Put(ctx, "ns", "k", []byte("v"), state.WithTTL(2*time.Second)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := s.Get(ctx, "ns", "k"); err != nil {
		t.Fatalf("Get before expiry: %v", err)
	}
	// 落盘时间在重启后仍然按同一时钟生效。
	s2, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	s2.now = func() time.Time { return now }
	now = base.Add(3 * time.Second)
	if _, err := s2.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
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

// TestFilestoreMaxEntriesIgnoresExpiredEntries603 覆盖 #603：过期条目不得占用
// MaxEntries 配额；Put/CAS 在仅有过期项或混合过期/存活项时成功，存活项仍精确限额。
func TestFilestoreMaxEntriesIgnoresExpiredEntries603(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0).UTC()
	now := base
	dir := t.TempDir()
	s, err := Open(Config{Dir: dir, MaxEntries: 1})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.now = func() time.Time { return now }

	if err := s.Put(ctx, "ns", "a", []byte("expired-a"), state.WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put a: %v", err)
	}
	now = base.Add(2 * time.Minute)
	if err := s.Put(ctx, "ns", "b", []byte("live-b"), state.WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put b after a expired = %v, want success", err)
	}
	if _, err := s.Get(ctx, "ns", "a"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get expired a = %v, want ErrNotFound", err)
	}
	if got, err := s.Get(ctx, "ns", "b"); err != nil || string(got) != "live-b" {
		t.Fatalf("Get b = (%q, %v), want live-b", got, err)
	}
	if err := s.Put(ctx, "ns", "c", []byte("over")); !errors.Is(err, ErrNamespaceFull) {
		t.Fatalf("Put c with live b = %v, want ErrNamespaceFull", err)
	}
	if ok, err := s.CAS(ctx, "ns", "d", nil, []byte("over")); ok || !errors.Is(err, ErrNamespaceFull) {
		t.Fatalf("CAS create d with live b = (%v, %v), want false, ErrNamespaceFull", ok, err)
	}
	if err := s.Put(ctx, "ns", "b", []byte("updated-b")); err != nil {
		t.Fatalf("update live b at capacity: %v", err)
	}
	if ok, err := s.CAS(ctx, "ns", "b", []byte("updated-b"), []byte("cas-b")); !ok || err != nil {
		t.Fatalf("CAS update b at capacity = (%v, %v), want true, nil", ok, err)
	}
	// 用 CASWithTTL 为 b 设置 TTL，再推进时钟后验证 CAS 创建新 key 成功。
	if ok, err := s.CASWithTTL(ctx, "ns", "b", []byte("cas-b"), []byte("ttl-b"), time.Minute); !ok || err != nil {
		t.Fatalf("CASWithTTL b = (%v, %v)", ok, err)
	}
	now = base.Add(4 * time.Minute)
	if ok, err := s.CAS(ctx, "ns", "c", nil, []byte("cas-c")); !ok || err != nil {
		t.Fatalf("CAS create c after b expired = (%v, %v), want true, nil", ok, err)
	}
	if _, err := s.Get(ctx, "ns", "b"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get expired b = %v, want ErrNotFound", err)
	}
	if got, err := s.Get(ctx, "ns", "c"); err != nil || string(got) != "cas-c" {
		t.Fatalf("Get c = (%q, %v), want cas-c", got, err)
	}

	// 持久化后重开仍只保留存活条目。
	reopened, err := Open(Config{Dir: dir, MaxEntries: 1})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reopened.now = func() time.Time { return now }
	if _, err := reopened.Get(ctx, "ns", "b"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("reopened Get b = %v, want ErrNotFound", err)
	}
	if got, err := reopened.Get(ctx, "ns", "c"); err != nil || string(got) != "cas-c" {
		t.Fatalf("reopened Get c = (%q, %v), want cas-c", got, err)
	}

	t.Run("mixed-expired-and-live-at-boundary", func(t *testing.T) {
		now = base
		mixed, err := Open(Config{Dir: t.TempDir(), MaxEntries: 2})
		if err != nil {
			t.Fatalf("Open mixed: %v", err)
		}
		mixed.now = func() time.Time { return now }
		if err := mixed.Put(ctx, "ns", "live", []byte("live")); err != nil {
			t.Fatalf("Put live: %v", err)
		}
		if err := mixed.Put(ctx, "ns", "dead", []byte("dead"), state.WithTTL(time.Minute)); err != nil {
			t.Fatalf("Put dead: %v", err)
		}
		now = base.Add(2 * time.Minute)
		if err := mixed.Put(ctx, "ns", "new", []byte("new")); err != nil {
			t.Fatalf("Put new with one live and one expired = %v, want success", err)
		}
		if err := mixed.Put(ctx, "ns", "overflow", []byte("x")); !errors.Is(err, ErrNamespaceFull) {
			t.Fatalf("Put overflow with two live = %v, want ErrNamespaceFull", err)
		}
		list, err := mixed.List(ctx, "ns", "", 0)
		if err != nil {
			t.Fatalf("List mixed: %v", err)
		}
		if len(list) != 2 || list[0].Key != "live" || list[1].Key != "new" {
			t.Fatalf("mixed live entries = %+v, want live,new", list)
		}
	})

	t.Run("save-failure-after-expired-sweep-restores-cache", func(t *testing.T) {
		now = base
		s, err := Open(Config{Dir: t.TempDir(), MaxEntries: 1})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		s.now = func() time.Time { return now }
		if err := s.Put(ctx, "ns", "a", []byte("expired-a"), state.WithTTL(time.Minute)); err != nil {
			t.Fatalf("Put a: %v", err)
		}
		now = base.Add(2 * time.Minute)
		setStoreHook(s, func(op string) error {
			if op == "save.write" {
				return storeENOSPC
			}
			return nil
		})
		if err := s.Put(ctx, "ns", "b", []byte("failed-b")); !errors.Is(err, storeENOSPC) {
			t.Fatalf("Put b with save fault = %v, want ENOSPC", err)
		}
		setStoreHook(s, nil)
		if got, err := s.Get(ctx, "ns", "b"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get failed b = (%q, %v), want ErrNotFound", got, err)
		}
		if err := s.Put(ctx, "ns", "c", []byte("recovered-c")); err != nil {
			t.Fatalf("Put c after clearing fault = %v", err)
		}
		if got, err := s.Get(ctx, "ns", "a"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get expired a = (%q, %v), want ErrNotFound", got, err)
		}
		if got, err := s.Get(ctx, "ns", "c"); err != nil || string(got) != "recovered-c" {
			t.Fatalf("Get c = (%q, %v), want recovered-c", got, err)
		}
	})
}

func filePathFor(dir, ns string) string {
	sum := sha256.Sum256([]byte(ns))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")
}

func TestFileCorruptJSONAndNamespaceMismatch(t *testing.T) {
	ctx := context.Background()
	t.Run("corrupt-json", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filePathFor(dir, "ns"), []byte("{not-json"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		s, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := s.Get(ctx, "ns", "k"); err == nil {
			t.Fatal("Get on corrupt namespace file should fail")
		}
		if err := s.Put(ctx, "ns", "k", []byte("v")); err == nil {
			t.Fatal("Put on corrupt namespace file should fail")
		}
		if got := s.Namespaces(); len(got) != 0 {
			t.Fatalf("Namespaces after failed load = %v, want empty", got)
		}
	})

	t.Run("namespace-mismatch", func(t *testing.T) {
		dir := t.TempDir()
		s, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := s.Put(ctx, "ns", "k", []byte("v")); err != nil {
			t.Fatalf("Put: %v", err)
		}
		path := filePathFor(dir, "ns")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !bytes.Contains(raw, []byte(`"namespace":"ns"`)) {
			t.Fatalf("unexpected namespace file content: %s", raw)
		}
		tampered := bytes.Replace(raw, []byte(`"namespace":"ns"`), []byte(`"namespace":"other"`), 1)
		if err := os.WriteFile(path, tampered, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		s2, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open 2: %v", err)
		}
		if _, err := s2.Get(ctx, "ns", "k"); err == nil || !strings.Contains(err.Error(), "hash collision") {
			t.Fatalf("Get with mismatched namespace = %v, want hash collision error", err)
		}
	})
}

func TestFileNamespacesReportsLoadedNamespaces(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s1, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, ns := range []string{"b", "a", "c"} {
		if err := s1.Put(ctx, ns, "k", []byte(ns)); err != nil {
			t.Fatalf("Put(%s): %v", ns, err)
		}
	}
	s2, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	if got := s2.Namespaces(); len(got) != 0 {
		t.Fatalf("fresh Namespaces = %v, want empty before lazy load", got)
	}
	if _, err := s2.Get(ctx, "b", "k"); err != nil {
		t.Fatalf("Get b: %v", err)
	}
	if got := s2.Namespaces(); len(got) != 1 || got[0] != "b" {
		t.Fatalf("Namespaces after loading b = %v, want [b]", got)
	}
	if _, err := s2.List(ctx, "a", "", 0); err != nil {
		t.Fatalf("List a: %v", err)
	}
	if got := s2.Namespaces(); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("Namespaces = %v, want sorted [a b]", got)
	}
	if got := s2.Namespaces(); !sort.StringsAreSorted(got) {
		t.Fatalf("Namespaces not sorted: %v", got)
	}
}

func TestFileSyncFalseStillPersists(t *testing.T) {
	ctx := context.Background()
	dis := false
	dir := t.TempDir()
	s, err := Open(Config{Dir: dir, Sync: &dis})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Put(ctx, "ns", "k", []byte("v")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	s2, err := Open(Config{Dir: dir, Sync: &dis})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, err := s2.Get(ctx, "ns", "k")
	if err != nil || string(got) != "v" {
		t.Fatalf("Get after reopen = %q, %v; want v", got, err)
	}
}

func TestFileListSweepIsBounded(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0).UTC()
	now := base
	s, err := Open(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.now = func() time.Time { return now }
	const total = listSweepLimit + 10
	if err := s.Put(ctx, "ns", "live", []byte("1")); err != nil {
		t.Fatalf("Put live: %v", err)
	}
	for i := range total {
		if err := s.Put(ctx, "ns", "dead-"+strconv.Itoa(i), []byte("x"), state.WithTTL(time.Minute)); err != nil {
			t.Fatalf("Put dead-%d: %v", i, err)
		}
	}
	now = base.Add(2 * time.Minute)
	items, err := s.List(ctx, "ns", "", 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 || items[0].Key != "live" {
		t.Fatalf("List = %+v, want only live", items)
	}
	s.mu.Lock()
	remaining := len(s.namespaces["ns"].entries)
	s.mu.Unlock()
	if remaining == 0 {
		t.Fatal("sweep was not bounded")
	}
	if swept := total - (remaining - 1); swept > listSweepLimit {
		t.Fatalf("swept %d expired entries in one List, want at most %d", swept, listSweepLimit)
	}
	// 第二次 List 继续回收剩余过期项。
	if _, err := s.List(ctx, "ns", "", 0); err != nil {
		t.Fatalf("List 2: %v", err)
	}
	s.mu.Lock()
	remaining = len(s.namespaces["ns"].entries)
	s.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("entries after second sweep = %d, want 1", remaining)
	}
}
