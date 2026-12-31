package media

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func writeShardObject(t *testing.T, root, hash string, data []byte) string {
	t.Helper()
	path := filepath.Join(root, hash[:shardLen], hash[shardLen:shardLen*shardParts], hash)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
	return path
}

// TestStoreOpenValidation 覆盖缓存目录/容量/TTL/密钥长度配置校验。
func TestStoreOpenValidation(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		wantMsg string
	}{
		{"empty dir", Config{}, "cache dir is required"},
		{"whitespace dir", Config{Dir: "   "}, "cache dir is required"},
		{"negative max bytes", Config{Dir: t.TempDir(), MaxBytes: -1}, "max_bytes must be >= 0"},
		{"negative max entries", Config{Dir: t.TempDir(), MaxEntries: -1}, "max_entries must be >= 0"},
		{"negative ttl", Config{Dir: t.TempDir(), TTL: -time.Second}, "ttl must be >= 0"},
		{"bad encrypt key", Config{Dir: t.TempDir(), EncryptKey: bytes.Repeat([]byte{1}, 10)}, "encrypt key must be 16, 24 or 32 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Open(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("Open = %v, want %q", err, tc.wantMsg)
			}
		})
	}
}

// TestStoreClosedRejectsOperationsAndCloseIdempotent 覆盖关闭后的全部操作拒绝、
// Close 幂等以及关闭后索引仍可重开读取。
func TestStoreClosedRejectsOperationsAndCloseIdempotent(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	data := []byte("closed store bytes")
	ref, err := store.Put(ctx, data, Meta{MIME: "text/plain", Name: "a.txt"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := store.Put(ctx, []byte("x"), Meta{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Put after close = %v, want ErrClosed", err)
	}
	if _, err := store.Get(ctx, ref); !errors.Is(err, ErrClosed) {
		t.Fatalf("Get after close = %v, want ErrClosed", err)
	}
	if _, err := store.Open(ctx, ref); !errors.Is(err, ErrClosed) {
		t.Fatalf("Open after close = %v, want ErrClosed", err)
	}
	if _, err := store.Stat(ctx, ref); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stat after close = %v, want ErrClosed", err)
	}
	if err := store.Delete(ctx, ref); !errors.Is(err, ErrClosed) {
		t.Fatalf("Delete after close = %v, want ErrClosed", err)
	}
	if _, err := store.GC(ctx, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, ErrClosed) {
		t.Fatalf("GC after close = %v, want ErrClosed", err)
	}

	reopened, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	got, err := reopened.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("data after reopen = %q, %v", got, err)
	}
}

// TestStoreCancellationInvalidHashAndLookupURL 覆盖上下文取消、非法 hash 拒绝、
// URL 映射查询与删除后的映射失效。
func TestStoreCancellationInvalidHashAndLookupURL(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()
	ref, err := store.Put(ctx, []byte("url mapped"), Meta{MIME: "image/png", Name: "m.png", SourceURL: "https://cdn.example/m.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if stats := store.Stats(); stats.Entries != 1 || stats.Bytes != int64(len("url mapped")) {
		t.Fatalf("stats after Put = %+v", stats)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Put(canceled, []byte("canceled"), Meta{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled = %v, want context.Canceled", err)
	}
	if _, err := store.Stat(canceled, ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat canceled = %v, want context.Canceled", err)
	}
	if err := store.Delete(canceled, ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete canceled = %v, want context.Canceled", err)
	}
	if _, err := store.GC(canceled, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, context.Canceled) {
		t.Fatalf("GC canceled = %v, want context.Canceled", err)
	}
	if _, found := store.LookupURL(canceled, "https://cdn.example/m.png"); found {
		t.Fatal("LookupURL with canceled context must not find entry")
	}
	if _, found := store.LookupURL(ctx, ""); found {
		t.Fatal("LookupURL with empty URL must not find entry")
	}
	if stats := store.Stats(); stats.Entries != 1 {
		t.Fatalf("canceled operations changed entries: %+v", stats)
	}

	gotRef, found := store.LookupURL(ctx, "https://cdn.example/m.png")
	if !found || gotRef.Hash != ref.Hash || gotRef.MIME != "image/png" || gotRef.Name != "m.png" {
		t.Fatalf("LookupURL = %+v found=%t", gotRef, found)
	}
	if err := store.Delete(ctx, ref); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, found := store.LookupURL(ctx, "https://cdn.example/m.png"); found {
		t.Fatal("LookupURL must be invalidated by Delete")
	}

	invalid := Ref{Hash: "not-a-sha256"}
	if _, err := store.Get(ctx, invalid); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("Get invalid hash = %v, want ErrInvalidHash", err)
	}
	if _, err := store.Open(ctx, invalid); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("Open invalid hash = %v, want ErrInvalidHash", err)
	}
	if _, err := store.Stat(ctx, invalid); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("Stat invalid hash = %v, want ErrInvalidHash", err)
	}
	if err := store.Delete(ctx, invalid); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("Delete invalid hash = %v, want ErrInvalidHash", err)
	}
	if stats := store.Stats(); stats.Entries != 0 || stats.Bytes != 0 {
		t.Fatalf("invalid hash operations changed stats: %+v", stats)
	}
}

// TestStoreMissingObjectRemovesEntry 覆盖对象文件丢失时 Get 删除索引条目并记录
// miss/eviction，而不是返回陈旧条目。
func TestStoreMissingObjectRemovesEntry(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()
	ref, err := store.Put(ctx, []byte("object will vanish"), Meta{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := os.Remove(mustObjectPath907(t, store, ref.Hash)); err != nil {
		t.Fatalf("Remove object: %v", err)
	}
	if _, err := store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after object loss = %v, want ErrNotFound", err)
	}
	stats := store.Stats()
	if stats.Entries != 0 || stats.Bytes != 0 || stats.Misses == 0 || stats.Evictions == 0 {
		t.Fatalf("stats after object loss cleanup = %+v", stats)
	}
	if _, err := store.Stat(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after cleanup = %v, want ErrNotFound", err)
	}
}

// TestStoreCorruptEncryptedObjectReturnsExplicitError 覆盖加密对象截断与认证失败
// 的错误语义，并确认损坏对象不会静默删除索引条目。
func TestStoreCorruptEncryptedObjectReturnsExplicitError(t *testing.T) {
	key := bytes.Repeat([]byte{9}, 32)
	store, err := Open(Config{Dir: t.TempDir(), EncryptKey: key})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	ref, err := store.Put(ctx, []byte("top secret media"), Meta{MIME: "image/png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	objectPath := mustObjectPath907(t, store, ref.Hash)

	if err := os.WriteFile(objectPath, append([]byte(nil), encryptMagic...), 0o600); err != nil {
		t.Fatalf("WriteFile truncated: %v", err)
	}
	if _, err := store.Get(ctx, ref); err == nil || !strings.Contains(err.Error(), "encrypted object is truncated") {
		t.Fatalf("truncated object error = %v, want truncated message", err)
	}
	if stats := store.Stats(); stats.Entries != 1 || stats.Bytes != int64(len("top secret media")) {
		t.Fatalf("truncated object altered stats: %+v", stats)
	}

	corrupt := append([]byte(nil), encryptMagic...)
	corrupt = append(corrupt, make([]byte, 12+16)...)
	if err := os.WriteFile(objectPath, corrupt, 0o600); err != nil {
		t.Fatalf("WriteFile corrupt: %v", err)
	}
	if _, err := store.Get(ctx, ref); err == nil || !strings.Contains(err.Error(), "decrypt object") {
		t.Fatalf("corrupt ciphertext error = %v, want decrypt error", err)
	}
	if _, err := store.Open(ctx, ref); err == nil || !strings.Contains(err.Error(), "decrypt object") {
		t.Fatalf("corrupt ciphertext Open error = %v, want decrypt error", err)
	}
	if stats := store.Stats(); stats.Entries != 1 {
		t.Fatalf("corrupt ciphertext altered stats: %+v", stats)
	}
}

type failingObjectBackend struct {
	putErr    error
	getErr    error
	deleteErr error
	gets      int
	deletes   int
}

func (b *failingObjectBackend) Put(context.Context, Ref, []byte) error { return b.putErr }

func (b *failingObjectBackend) Get(context.Context, Ref) ([]byte, error) {
	b.gets++
	if b.getErr != nil {
		return nil, b.getErr
	}
	return nil, ErrNotFound
}

func (b *failingObjectBackend) Delete(context.Context, Ref) error {
	b.deletes++
	return b.deleteErr
}

// TestStoreObjectBackendFailureBranches 覆盖后端 Put 失败回滚本地对象、Delete
// 失败返回聚合错误仍移除索引、以及本地丢失且后端读取失败时的条目清理。
func TestStoreObjectBackendFailureBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("put failure removes local object", func(t *testing.T) {
		backend := &failingObjectBackend{putErr: errors.New("mirror down")}
		store := newTestStore(t, Config{ObjectStore: backend})
		data := []byte("mirror put fail")
		if _, err := store.Put(ctx, data, Meta{}); err == nil || !strings.Contains(err.Error(), "object store put") {
			t.Fatalf("Put with failing backend = %v, want object store put error", err)
		}
		objectPath := mustObjectPath907(t, store, HashBytes(data))
		if _, err := os.Stat(objectPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("local object left behind after backend failure: %v", err)
		}
		stats := store.Stats()
		if stats.Entries != 0 || stats.Bytes != 0 {
			t.Fatalf("failed Put entry leaked into index: %+v", stats)
		}
	})

	t.Run("delete failure removes entry and reports error", func(t *testing.T) {
		backend := &failingObjectBackend{}
		store := newTestStore(t, Config{ObjectStore: backend})
		ref, err := store.Put(ctx, []byte("mirror delete fail"), Meta{})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		deleteErr := errors.New("backend delete failed")
		backend.deleteErr = deleteErr
		err = store.Delete(ctx, ref)
		if !errors.Is(err, deleteErr) {
			t.Fatalf("Delete error = %v, want wrapped backend error", err)
		}
		if backend.deletes == 0 {
			t.Fatal("backend Delete was not called")
		}
		if stats := store.Stats(); stats.Entries != 0 || stats.Bytes != 0 {
			t.Fatalf("entry survived failed backend delete: %+v", stats)
		}
		if _, err := os.Stat(mustObjectPath907(t, store, ref.Hash)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("local object survived Delete: %v", err)
		}
	})

	t.Run("local missing and backend transient failure preserves entry and mirror", func(t *testing.T) {
		backend := &failingObjectBackend{}
		store := newTestStore(t, Config{ObjectStore: backend})
		data := []byte("local missing backend broken")
		ref, err := store.Put(ctx, data, Meta{})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		if err := os.Remove(mustObjectPath907(t, store, ref.Hash)); err != nil {
			t.Fatalf("Remove local object: %v", err)
		}
		backendErr := errors.New("backend read failed")
		backend.getErr = backendErr
		if _, err := store.Get(ctx, ref); !errors.Is(err, backendErr) || errors.Is(err, ErrNotFound) {
			t.Fatalf("Get with broken backend = %v, want wrapped transient error (not ErrNotFound)", err)
		}
		if backend.gets == 0 {
			t.Fatal("backend Get was not called")
		}
		if backend.deletes != 0 {
			t.Fatalf("read path called backend Delete %d times", backend.deletes)
		}
		if stats := store.Stats(); stats.Entries != 1 || stats.Bytes != int64(len(data)) {
			t.Fatalf("transient backend failure altered entry: %+v", stats)
		}
	})
}

// TestStoreRePutAfterExpiryRefreshesTTL 覆盖过期条目重新 Put 时刷新时间、大小
// 不重复计数。
func TestStoreRePutAfterExpiryRefreshesTTL(t *testing.T) {
	base := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	now := base
	store := newTestStore(t, Config{TTL: time.Hour, Now: func() time.Time { return now }})
	ctx := context.Background()
	data := []byte("refresh me")
	first, err := store.Put(ctx, data, Meta{Name: "first.txt"})
	if err != nil {
		t.Fatalf("Put first: %v", err)
	}
	now = base.Add(2 * time.Hour)
	second, err := store.Put(ctx, data, Meta{Name: "second.txt"})
	if err != nil {
		t.Fatalf("Put after expiry: %v", err)
	}
	if second.Hash != first.Hash || second.Name != "second.txt" {
		t.Fatalf("re-put ref = %+v, want same hash and new name", second)
	}
	entry, err := store.Stat(ctx, second)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if !entry.Created.Equal(now) || !entry.Expires.Equal(now.Add(time.Hour)) || entry.Name != "second.txt" {
		t.Fatalf("expired re-put entry = %+v", entry)
	}
	stats := store.Stats()
	if stats.Entries != 1 || stats.Bytes != int64(len(data)) {
		t.Fatalf("expired re-put stats = %+v", stats)
	}
}

// TestStoreIndexVersionAndEntryValidation 覆盖未来索引版本拒绝、非法/缺失条目
// 清理、零时间字段补全以及索引重写持久化。
func TestStoreIndexVersionAndEntryValidation(t *testing.T) {
	t.Run("future index version", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, indexFileName), []byte(`{"version":99,"entries":{}}`), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := Open(Config{Dir: dir}); err == nil || !strings.Contains(err.Error(), "unsupported index version 99") {
			t.Fatalf("Open future index = %v, want unsupported version", err)
		}
	})

	t.Run("invalid and missing entries removed", func(t *testing.T) {
		dir := t.TempDir()
		data := []byte("kept object")
		hash := HashBytes(data)
		writeShardObject(t, dir, hash, data)
		now := time.Date(2026, 12, 18, 1, 2, 3, 0, time.UTC)
		idx := indexFile{
			Version: indexVersion,
			Entries: map[string]Entry{
				"invalid-key": {Ref: Ref{Hash: "invalid-key"}},
				HashBytes([]byte("missing file")): {Ref: Ref{
					Hash: HashBytes([]byte("missing file")), Size: 12,
				}},
				hash: {Ref: Ref{Hash: hash, Size: int64(len(data)), MIME: "text/plain", Name: "kept.txt"}},
			},
		}
		rawIdx, err := jsonx.Marshal(idx)
		if err != nil {
			t.Fatalf("Marshal index: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, indexFileName), rawIdx, 0o600); err != nil {
			t.Fatalf("WriteFile index: %v", err)
		}
		store, err := Open(Config{Dir: dir, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		ctx := context.Background()
		entry, err := store.Stat(ctx, Ref{Hash: "SHA256:" + strings.ToUpper(hash)})
		if err != nil {
			t.Fatalf("Stat kept entry: %v", err)
		}
		if entry.Name != "kept.txt" || !entry.Created.Equal(now) || !entry.Accessed.Equal(now) {
			t.Fatalf("kept entry = %+v, want zero timestamps filled with %s", entry, now)
		}
		if stats := store.Stats(); stats.Entries != 1 || stats.Bytes != int64(len(data)) {
			t.Fatalf("stats after validation = %+v", stats)
		}
		persistedRaw, err := os.ReadFile(filepath.Join(dir, indexFileName))
		if err != nil {
			t.Fatalf("ReadFile persisted index: %v", err)
		}
		var persisted indexFile
		if err := jsonx.Unmarshal(persistedRaw, &persisted); err != nil {
			t.Fatalf("Unmarshal persisted index: %v", err)
		}
		if len(persisted.Entries) != 1 {
			t.Fatalf("persisted entries = %d, want 1 (invalid/missing removed)", len(persisted.Entries))
		}
		if _, ok := persisted.Entries[hash]; !ok {
			t.Fatalf("persisted entries missing kept hash: %+v", persisted.Entries)
		}
	})
}

// TestStoreRebuildIndexIgnoresWrongShardAndEncryptedObjects 覆盖索引损坏重建时的
// 分片目录校验与加密对象恢复。
func TestStoreRebuildIndexIgnoresWrongShardAndEncryptedObjects(t *testing.T) {
	t.Run("wrong shard object not indexed", func(t *testing.T) {
		dir := t.TempDir()
		data := []byte("valid shard data")
		hash := HashBytes(data)
		writeShardObject(t, dir, hash, data)

		wrongData := []byte("wrong shard data")
		wrongHash := HashBytes(wrongData)
		shardA := "00"
		if strings.HasPrefix(wrongHash, shardA) {
			shardA = "01"
		}
		shardB := "00"
		if wrongHash[2:4] == shardB {
			shardB = "01"
		}
		wrongPath := filepath.Join(dir, shardA, shardB, wrongHash)
		if err := os.MkdirAll(filepath.Dir(wrongPath), 0o700); err != nil {
			t.Fatalf("MkdirAll wrong shard: %v", err)
		}
		if err := os.WriteFile(wrongPath, wrongData, 0o600); err != nil {
			t.Fatalf("WriteFile wrong shard: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, indexFileName), []byte("{broken"), 0o600); err != nil {
			t.Fatalf("WriteFile corrupt index: %v", err)
		}
		store, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open rebuild: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		ctx := context.Background()
		got, err := store.Get(ctx, Ref{Hash: hash})
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("Get valid rebuilt object = %q, %v", got, err)
		}
		if _, err := store.Get(ctx, Ref{Hash: wrongHash}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("wrong shard object Get = %v, want ErrNotFound", err)
		}
		if stats := store.Stats(); stats.Entries != 1 || stats.Bytes != int64(len(data)) {
			t.Fatalf("rebuild stats = %+v, want only valid shard object", stats)
		}
	})

	t.Run("encrypted object restored after corrupt index", func(t *testing.T) {
		key := bytes.Repeat([]byte{5}, 32)
		dir := t.TempDir()
		original, err := Open(Config{Dir: dir, EncryptKey: key})
		if err != nil {
			t.Fatalf("Open original: %v", err)
		}
		ctx := context.Background()
		ref, err := original.Put(ctx, []byte("encrypted rebuild"), Meta{MIME: "image/png", Name: "e.png"})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		if err := original.Close(); err != nil {
			t.Fatalf("Close original: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, indexFileName), []byte("{broken"), 0o600); err != nil {
			t.Fatalf("WriteFile corrupt index: %v", err)
		}
		reopened, err := Open(Config{Dir: dir, EncryptKey: key})
		if err != nil {
			t.Fatalf("Open rebuild: %v", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		got, err := reopened.Get(ctx, ref)
		if err != nil || string(got) != "encrypted rebuild" {
			t.Fatalf("Get after encrypted rebuild = %q, %v", got, err)
		}
		entry, err := reopened.Stat(ctx, ref)
		if err != nil {
			t.Fatalf("Stat after encrypted rebuild: %v", err)
		}
		if entry.MIME != "" {
			t.Fatalf("encrypted rebuild must not sniff MIME, got %q", entry.MIME)
		}
	})
}

// TestStoreGCRemovesTempFilesPreservesNonObjects 覆盖 GC 清理临时残留文件并保留
// 非对象文件（如说明文件），不误删索引。
func TestStoreGCRemovesTempFilesPreservesNonObjects(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()
	dir := store.Dir()
	for _, name := range []string{".tmp-leftover", ".index-old", ".uploads-old", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", name, err)
		}
	}
	result, err := store.GC(ctx, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if result.Orphans != 3 || result.Removed != 3 {
		t.Fatalf("GC result = %+v, want 3 temp files removed", result)
	}
	for _, name := range []string{".tmp-leftover", ".index-old", ".uploads-old"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temp file %s survived GC: %v", name, err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "notes.txt")); err != nil || string(raw) != "x" {
		t.Fatalf("non-object file changed: %q, %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(dir, indexFileName)); err != nil {
		t.Fatalf("index file missing after GC: %v", err)
	}
}

// TestCacheNilSafeAndNewCacheLifecycle 覆盖 Cache 的 nil 安全、联合构造与幂等关闭。
func TestCacheNilSafeAndNewCacheLifecycle(t *testing.T) {
	ctx := context.Background()
	var nilCache *Cache
	if got := nilCache.Stats(); got != (Stats{}) {
		t.Fatalf("nil Cache.Stats = %+v", got)
	}
	if result, err := nilCache.GC(ctx, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil || result != (GCResult{}) {
		t.Fatalf("nil Cache.GC = %+v, %v", result, err)
	}
	if err := nilCache.Close(); err != nil {
		t.Fatalf("nil Cache.Close = %v", err)
	}

	dir := t.TempDir()
	cache, err := NewCache(Config{Dir: dir, UploadTTL: time.Hour})
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	ctxRef, err := cache.Store.Put(ctx, []byte("cache bytes"), Meta{Name: "c.bin"})
	if err != nil {
		t.Fatalf("Cache.Store.Put: %v", err)
	}
	hash := HashBytes([]byte("upload mapping"))
	if err := cache.Uploads.Remember("telegram", "acct", hash, "media-id"); err != nil {
		t.Fatalf("Cache.Uploads.Remember: %v", err)
	}
	if err := cache.Close(); err != nil {
		t.Fatalf("Cache.Close: %v", err)
	}
	if err := cache.Close(); err != nil {
		t.Fatalf("second Cache.Close: %v", err)
	}
	reopened, err := NewCache(Config{Dir: dir, UploadTTL: time.Hour})
	if err != nil {
		t.Fatalf("reopen NewCache: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got, err := reopened.Store.Get(ctx, ctxRef); err != nil || string(got) != "cache bytes" {
		t.Fatalf("reopened store bytes = %q, %v", got, err)
	}
	if entry, ok := reopened.Uploads.Lookup("telegram", "acct", hash); !ok || entry.MediaID != "media-id" {
		t.Fatalf("reopened uploads = %+v, %v", entry, ok)
	}

	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := NewCache(Config{Dir: blocker}); err == nil || !strings.Contains(err.Error(), "create cache dir") {
		t.Fatalf("NewCache with file dir = %v, want create cache dir error", err)
	}
}
