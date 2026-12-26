package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newObjectTestCache(t *testing.T, f *fakeS3, prefix string, tweak func(*Config)) *Cache {
	t.Helper()
	cfg := Config{
		Backend:           "object",
		MaxBytes:          1 << 20,
		MaxEntries:        100,
		TTL:               time.Hour,
		UploadTTL:         time.Hour,
		ObjectStoreConfig: f.objectConfig(prefix),
	}
	if tweak != nil {
		tweak(&cfg)
	}
	cache, err := NewCache(cfg)
	if err != nil {
		t.Fatalf("NewCache(object): %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	return cache
}

func recordFullKey(prefix, hash string) string {
	return normalizeObjectPrefix(prefix) + "records/" + hash[:2] + "/" + hash[2:4] + "/" + hash
}

func uploadFullKey(prefix, key string) string {
	return normalizeObjectPrefix(prefix) + uploadObjectKey(key)
}

func TestObjectStoreTwoNodesRestartAndSharedUploadMapping(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	clock := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	f.setNow(func() time.Time { return clock })
	tweak := func(c *Config) {
		c.Now = func() time.Time { return clock }
		c.TTL = time.Hour
		c.UploadTTL = time.Hour
	}
	cacheA := newObjectTestCache(t, f, "shared", tweak)
	cacheB := newObjectTestCache(t, f, "shared", tweak)

	data := []byte("multi node media payload")
	meta := Meta{MIME: "image/png", Name: "cat.png", SourceURL: "https://cdn.example/cat.png", SourceKey: "in:demo-source"}
	ref, err := cacheA.Store.Put(ctx, data, meta)
	if err != nil {
		t.Fatalf("Put A: %v", err)
	}
	if ref.Hash != HashBytes(data) || ref.Size != int64(len(data)) {
		t.Fatalf("ref = %+v", ref)
	}
	if f.rawCount(normalizeObjectPrefix("shared")+"records/") != 1 {
		t.Fatalf("records = %v", f.rawKeys(normalizeObjectPrefix("shared")))
	}
	// 两节点读取同一 hash 映射同一对象。
	got, err := cacheB.Store.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get B = %q, %v", got, err)
	}
	entry, err := cacheB.Store.Stat(ctx, ref)
	if err != nil || entry.MIME != "image/png" || entry.Name != "cat.png" || entry.SourceURL != meta.SourceURL || entry.SourceKey != meta.SourceKey {
		t.Fatalf("Stat B = %+v, %v", entry, err)
	}
	if found, ok := cacheB.Store.(interface {
		LookupURL(context.Context, string) (Ref, bool)
	}).LookupURL(ctx, meta.SourceURL); !ok || found.Hash != ref.Hash {
		t.Fatalf("LookupURL B = %+v, %v", found, ok)
	}
	if found, ok := cacheB.Store.(interface {
		LookupKey(context.Context, string) (Ref, bool)
	}).LookupKey(ctx, meta.SourceKey); !ok || found.Hash != ref.Hash {
		t.Fatalf("LookupKey B = %+v, %v", found, ok)
	}
	open, err := cacheB.Store.Open(ctx, ref)
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	opened, err := io.ReadAll(open)
	_ = open.Close()
	if err != nil || !bytes.Equal(opened, data) {
		t.Fatalf("Open B read = %q, %v", opened, err)
	}

	// 上传映射跨节点共享：A 上传一次，B 命中缓存不再调用适配器。
	adapterA := &fakeUploader{}
	uploaderA := cacheA.Uploader(adapterA)
	platformID, err := uploaderA.Upload(ctx, "satori", "acct-1", transport.Media{Hash: ref.Hash})
	if err != nil {
		t.Fatalf("Upload A: %v", err)
	}
	if adapterA.callCount() != 1 {
		t.Fatalf("adapter A calls = %d, want 1", adapterA.callCount())
	}
	adapterB := &fakeUploader{}
	uploaderB := cacheB.Uploader(adapterB)
	reused, err := uploaderB.Upload(ctx, "satori", "acct-1", transport.Media{Hash: ref.Hash})
	if err != nil {
		t.Fatalf("Upload B reuse: %v", err)
	}
	if reused != platformID || adapterB.callCount() != 0 {
		t.Fatalf("B reuse = %q, calls=%d; want %q, 0", reused, adapterB.callCount(), platformID)
	}
	if f.rawCount(normalizeObjectPrefix("shared")+"uploads/") != 1 {
		t.Fatalf("upload objects = %v", f.rawKeys(normalizeObjectPrefix("shared")))
	}
	if cacheB.Stats().UploadHits == 0 {
		t.Fatalf("upload hits not counted: %+v", cacheB.Stats())
	}

	// 重启后（新进程/新缓存实例）仍可读取内容与上传映射。
	if err := cacheA.Close(); err != nil {
		t.Fatalf("Close A: %v", err)
	}
	if err := cacheB.Close(); err != nil {
		t.Fatalf("Close B: %v", err)
	}
	cacheC := newObjectTestCache(t, f, "shared", tweak)
	got, err = cacheC.Store.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get after restart = %q, %v", got, err)
	}
	entryB, ok := cacheC.Uploads.Lookup("satori", "acct-1", ref.Hash)
	if !ok || entryB.MediaID != platformID {
		t.Fatalf("upload after restart = %+v, %v", entryB, ok)
	}
	stats := cacheC.Stats()
	if stats.Backend != "object" || stats.Entries != 1 || stats.Bytes != int64(len(data)) {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestObjectStoreEncryptionAndNoKey(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	key := bytes.Repeat([]byte{7}, 32)
	locked := newObjectTestCache(t, f, "enc", func(c *Config) { c.EncryptKey = key })
	plain := []byte("top secret object-store media bytes")
	ref, err := locked.Store.Put(ctx, plain, Meta{MIME: "image/png", Name: "secret.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	obj, ok := f.rawObject(recordFullKey("enc", ref.Hash))
	if !ok {
		t.Fatal("record not stored")
	}
	if bytes.Contains(obj.data, plain) {
		t.Fatal("plaintext found in encrypted object record")
	}
	got, err := locked.Store.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("Get = %q, %v", got, err)
	}
	noKey := newObjectTestCache(t, f, "enc", nil)
	if _, err := noKey.Store.Get(ctx, ref); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Get without key = %v, want ErrNoKey", err)
	}
	if _, err := noKey.Store.Open(ctx, ref); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Open without key = %v, want ErrNoKey", err)
	}
}

func TestObjectStorePartialUploadInvisibleAndIdempotentPut(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	cache := newObjectTestCache(t, f, "partial", func(c *Config) { c.ObjectStoreConfig.MaxRetries = 0 })

	data := []byte("atomic object record bytes")
	hash := HashBytes(data)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.setBeforeStorePut(func(key string) int {
		if strings.Contains(key, "/records/") {
			once.Do(func() {
				close(started)
				<-release
			})
		}
		return 0
	})
	putResult := make(chan error, 1)
	go func() {
		_, err := cache.Store.Put(ctx, data, Meta{MIME: "text/plain"})
		putResult <- err
	}()
	<-started
	if _, err := cache.Store.Get(ctx, Ref{Hash: hash}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get while PUT in flight = %v, want ErrNotFound", err)
	}
	if _, err := cache.Store.Stat(ctx, Ref{Hash: hash}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat while PUT in flight = %v, want ErrNotFound", err)
	}
	close(release)
	if err := <-putResult; err != nil {
		t.Fatalf("Put after release: %v", err)
	}
	got, err := cache.Store.Get(ctx, Ref{Hash: hash})
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get after commit = %q, %v", got, err)
	}
	f.setBeforeStorePut(nil)

	// 提交前失败（500）：不留下可见对象；重试可恢复。
	failData := []byte("failed upload bytes")
	failHash := HashBytes(failData)
	var failOnce sync.Once
	f.setBeforeStorePut(func(key string) int {
		if strings.Contains(key, "/records/") {
			failed := false
			failOnce.Do(func() { failed = true })
			if failed {
				return http.StatusInternalServerError
			}
		}
		return 0
	})
	if _, err := cache.Store.Put(ctx, failData, Meta{}); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("failing Put = %v, want ErrBackendUnavailable", err)
	}
	if _, err := cache.Store.Get(ctx, Ref{Hash: failHash}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get failed upload = %v, want ErrNotFound", err)
	}
	if f.rawCount(normalizeObjectPrefix("partial")+"records/") != 1 {
		t.Fatalf("records after failed put = %v", f.rawKeys(normalizeObjectPrefix("partial")))
	}
	if _, err := cache.Store.Put(ctx, failData, Meta{}); err != nil {
		t.Fatalf("retry Put: %v", err)
	}
	if _, err := cache.Store.Get(ctx, Ref{Hash: failHash}); err != nil {
		t.Fatalf("Get retried upload: %v", err)
	}
	f.setBeforeStorePut(nil)

	// 并发 Put 相同 hash 幂等。
	cacheB := newObjectTestCache(t, f, "partial", nil)
	concurrentData := []byte("concurrent same hash")
	concurrentHash := HashBytes(concurrentData)
	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			target := cache
			if i%2 == 1 {
				target = cacheB
			}
			ref, err := target.Store.Put(ctx, concurrentData, Meta{MIME: "application/octet-stream", Name: "w"})
			if err == nil && (ref.Hash != concurrentHash || ref.Size != int64(len(concurrentData))) {
				err = errors.New("unexpected ref")
			}
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Put: %v", err)
		}
	}
	if n := f.rawCount(""); n == 0 {
		t.Fatal("no objects after concurrent Put")
	}
	recordKey := recordFullKey("partial", concurrentHash)
	if _, ok := f.rawObject(recordKey); !ok {
		t.Fatal("concurrent record missing")
	}
	got, err = cacheB.Store.Get(ctx, Ref{Hash: concurrentHash})
	if err != nil || !bytes.Equal(got, concurrentData) {
		t.Fatalf("Get concurrent = %q, %v", got, err)
	}
}

func TestObjectStoreCorruptionMissingAndCacheMiss(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	cache := newObjectTestCache(t, f, "corrupt", nil)

	data := []byte("verify my hash")
	ref, err := cache.Store.Put(ctx, data, Meta{MIME: "text/plain", Name: "a.txt", SourceURL: "https://cdn.example/a.txt"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	fullKey := recordFullKey("corrupt", ref.Hash)
	f.setCorrupt(fullKey, []byte("tampered bytes"))
	if _, err := cache.Store.Get(ctx, ref); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Get corrupt header = %v, want ErrCorrupt", err)
	}
	if cache.Stats().BackendErrors == 0 {
		t.Fatalf("backend errors not recorded: %+v", cache.Stats())
	}
	// 损坏记录被隔离删除，下一次访问按缺失/未命中处理。
	if _, err := cache.Store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after corrupt quarantine = %v, want ErrNotFound", err)
	}
	f.clearCorrupt(fullKey)
	if _, ok := f.rawObject(fullKey); ok {
		t.Fatal("corrupt record was not quarantined")
	}

	// 仅篡改记录内容字节（保留合法 header）：读取必须校验 sha256 并返回 ErrCorrupt，
	// 不能把损坏字节当作有效内容返回。
	bodyData := []byte("content bytes with valid header")
	bodyData = append(bodyData, 0x5a)
	bodyRef, err := cache.Store.Put(ctx, bodyData, Meta{MIME: "application/octet-stream"})
	if err != nil {
		t.Fatalf("Put body corruption target: %v", err)
	}
	bodyKey := recordFullKey("corrupt", bodyRef.Hash)
	rawObj, ok := f.rawObject(bodyKey)
	if !ok || len(rawObj.data) < 2 {
		t.Fatal("stored record missing")
	}
	rawObj.data[len(rawObj.data)-1] ^= 0xff
	f.rawPut(bodyKey, rawObj.data, rawObj.meta)
	if _, err := cache.Store.Get(ctx, bodyRef); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Get content-corrupted record = %v, want ErrCorrupt", err)
	}
	if _, ok := f.rawObject(bodyKey); ok {
		t.Fatal("content-corrupted record was not quarantined")
	}

	// 缺失对象（记录被外部删除）：typed ErrNotFound，清理本地条目并计数 miss。
	missingData := []byte("delete record externally")
	missingRef, err := cache.Store.Put(ctx, missingData, Meta{SourceKey: "in:missing"})
	if err != nil {
		t.Fatalf("Put missing: %v", err)
	}
	f.rawDelete(recordFullKey("corrupt", missingRef.Hash))
	beforeMiss := cache.Stats().Misses
	if _, err := cache.Store.Get(ctx, missingRef); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing record = %v, want ErrNotFound", err)
	}
	if cache.Stats().Misses <= beforeMiss {
		t.Fatalf("miss not counted: %+v", cache.Stats())
	}
	if _, err := cache.Store.Stat(ctx, missingRef); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing record = %v, want ErrNotFound", err)
	}
	if _, ok := cache.Store.(interface {
		LookupKey(context.Context, string) (Ref, bool)
	}).LookupKey(ctx, "in:missing"); ok {
		t.Fatal("missing record still resolved by lookup index")
	}

	// 超限与非法 hash。
	small := newObjectTestCache(t, f, "limits", func(c *Config) { c.MaxBytes = 4 })
	if _, err := small.Store.Put(ctx, []byte("12345"), Meta{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Put oversize = %v, want ErrTooLarge", err)
	}
	if _, err := small.Store.Get(ctx, Ref{Hash: "bad"}); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("Get invalid hash = %v", err)
	}
	if err := small.Store.Delete(ctx, Ref{Hash: HashBytes([]byte("absent"))}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete missing = %v, want ErrNotFound", err)
	}

	// 正常删除清理记录/索引/上传后不可见。
	deleteData := []byte("delete me")
	deleteRef, err := cache.Store.Put(ctx, deleteData, Meta{SourceURL: "https://cdn.example/del.png", SourceKey: "in:del"})
	if err != nil {
		t.Fatalf("Put delete: %v", err)
	}
	if err := cache.Uploads.Remember("telegram", "bot", deleteRef.Hash, "file-id"); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if err := cache.Store.Delete(ctx, deleteRef); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := cache.Store.Get(ctx, deleteRef); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete = %v", err)
	}
	if _, ok := cache.Store.(interface {
		LookupURL(context.Context, string) (Ref, bool)
	}).LookupURL(ctx, "https://cdn.example/del.png"); ok {
		t.Fatal("URL lookup survived Delete")
	}
	if _, err := cache.Store.(*ObjectStore).backend.getKey(ctx, lookupIndexKey("source", "in:del"), 1<<10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("source lookup index survived Delete: %v", err)
	}
}

func TestObjectStoreTTLLRUAndGCStats(t *testing.T) {
	ctx := context.Background()

	t.Run("write path LRU by size", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		clock := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
		f.setNow(func() time.Time { return clock })
		cache := newObjectTestCache(t, f, "lru", func(c *Config) {
			c.MaxBytes = 6
			c.TTL = 0
			c.Now = func() time.Time { return clock }
		})
		first, err := cache.Store.Put(ctx, []byte("aaaa"), Meta{})
		if err != nil {
			t.Fatalf("Put first: %v", err)
		}
		clock = clock.Add(time.Minute)
		second, err := cache.Store.Put(ctx, []byte("bbbb"), Meta{})
		if err != nil {
			t.Fatalf("Put second: %v", err)
		}
		if _, err := cache.Store.Get(ctx, first); !errors.Is(err, ErrNotFound) {
			t.Fatalf("oldest not evicted: %v", err)
		}
		if got, err := cache.Store.Get(ctx, second); err != nil || string(got) != "bbbb" {
			t.Fatalf("newest Get = %q, %v", got, err)
		}
		stats := cache.Stats()
		if stats.Evictions == 0 || stats.Entries != 1 || stats.Bytes != 4 {
			t.Fatalf("stats after LRU = %+v", stats)
		}
	})

	t.Run("GC expires TTL and upload mapping with stats", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		clock := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
		f.setNow(func() time.Time { return clock })
		cache := newObjectTestCache(t, f, "gc", func(c *Config) {
			c.MaxBytes = 1 << 20
			c.TTL = time.Hour
			c.UploadTTL = time.Hour
			c.Now = func() time.Time { return clock }
		})
		expiredData := []byte("expired content")
		expiredRef, err := cache.Store.Put(ctx, expiredData, Meta{MIME: "text/plain"})
		if err != nil {
			t.Fatalf("Put expired: %v", err)
		}
		if err := cache.Uploads.Remember("telegram", "bot", expiredRef.Hash, "expired-media-id"); err != nil {
			t.Fatalf("Remember expired: %v", err)
		}
		clock = clock.Add(90 * time.Minute)
		liveData := []byte("live content longer")
		liveRef, err := cache.Store.Put(ctx, liveData, Meta{})
		if err != nil {
			t.Fatalf("Put live: %v", err)
		}
		clock = clock.Add(30 * time.Minute) // 120m：expired 已过期，live 仍在 60m 窗口内
		result, err := cache.GC(ctx, clock)
		if err != nil {
			t.Fatalf("GC: %v", err)
		}
		if result.Expired != 1 || result.Bytes < int64(len(expiredData)) || result.UploadRemoved != 1 || result.Removed < 2 {
			t.Fatalf("GC result = %+v", result)
		}
		if _, err := cache.Store.Get(ctx, expiredRef); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expired content survived: %v", err)
		}
		if _, ok := f.rawObject(recordFullKey("gc", expiredRef.Hash)); ok {
			t.Fatal("expired record still in object store")
		}
		if got, err := cache.Store.Get(ctx, liveRef); err != nil || !bytes.Equal(got, liveData) {
			t.Fatalf("live content lost: %q, %v", got, err)
		}
		if _, ok := cache.Uploads.Lookup("telegram", "bot", expiredRef.Hash); ok {
			t.Fatal("expired upload mapping survived GC")
		}
		stats := cache.Stats()
		if stats.GCRuns != 1 || stats.GCExpired != 1 || stats.GCRemoved == 0 || stats.GCBytes == 0 || stats.Backend != "object" {
			t.Fatalf("GC stats = %+v", stats)
		}
		// 第二次 GC 无操作（幂等）。
		second, err := cache.GC(ctx, clock)
		if err != nil || second.Removed != 0 {
			t.Fatalf("second GC = %+v, %v", second, err)
		}
	})

	t.Run("GC enforces LRU after config change", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		clock := time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)
		f.setNow(func() time.Time { return clock })
		tweak := func(c *Config) {
			c.TTL = 0
			c.MaxEntries = 0
			c.Now = func() time.Time { return clock }
		}
		first := newObjectTestCache(t, f, "gclru", tweak)
		var refs []Ref
		for _, value := range []string{"one", "two", "three"} {
			ref, err := first.Store.Put(ctx, []byte(value), Meta{})
			if err != nil {
				t.Fatalf("Put %s: %v", value, err)
			}
			refs = append(refs, ref)
			clock = clock.Add(time.Minute)
		}
		if err := first.Close(); err != nil {
			t.Fatalf("Close first: %v", err)
		}
		reopened := newObjectTestCache(t, f, "gclru", func(c *Config) {
			c.TTL = 0
			c.MaxEntries = 2
			c.Now = func() time.Time { return clock }
		})
		result, err := reopened.GC(ctx, clock)
		if err != nil {
			t.Fatalf("GC: %v", err)
		}
		if result.Evicted != 1 || result.Removed != 1 {
			t.Fatalf("GC result = %+v", result)
		}
		if _, err := reopened.Store.Get(ctx, refs[0]); !errors.Is(err, ErrNotFound) {
			t.Fatalf("oldest should be evicted: %v", err)
		}
		for _, ref := range refs[1:] {
			if _, err := reopened.Store.Get(ctx, ref); err != nil {
				t.Fatalf("kept ref %s: %v", ref.Hash, err)
			}
		}
		stats := reopened.Stats()
		if stats.GCRuns != 1 || stats.GCEvicted != 1 || stats.Entries != 2 {
			t.Fatalf("stats = %+v", stats)
		}
	})

	t.Run("GC cleans orphan access and lookup indexes", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		cache := newObjectTestCache(t, f, "orph", func(c *Config) { c.TTL = 0 })
		keepRef, err := cache.Store.Put(ctx, []byte("keep"), Meta{})
		if err != nil {
			t.Fatalf("Put keep: %v", err)
		}
		missingHash := HashBytes([]byte("gone"))
		orphanAccess := normalizeObjectPrefix("orph") + accessKeyForHash(missingHash)
		f.rawPut(orphanAccess, []byte(`{"accessed":1,"hits":1}`), nil)
		orphanLookup := normalizeObjectPrefix("orph") + lookupIndexKey("url", "https://gone.example/x.png")
		lookupRaw, _ := jsonx.Marshal(lookupRef{Hash: missingHash})
		f.rawPut(orphanLookup, lookupRaw, nil)

		result, err := cache.GC(ctx, time.Now())
		if err != nil {
			t.Fatalf("GC: %v", err)
		}
		if result.Orphans != 2 || result.Removed != 2 {
			t.Fatalf("GC result = %+v", result)
		}
		if _, ok := f.rawObject(orphanAccess); ok {
			t.Fatal("orphan access index survived GC")
		}
		if _, ok := f.rawObject(orphanLookup); ok {
			t.Fatal("orphan lookup index survived GC")
		}
		if got, err := cache.Store.Get(ctx, keepRef); err != nil || string(got) != "keep" {
			t.Fatalf("kept object lost: %q, %v", got, err)
		}
	})
}

func TestObjectStoreGCSafeWithConcurrentWriterAndUploadReuse(t *testing.T) {
	ctx := context.Background()

	t.Run("GC conditional delete protects fresh Put", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		clock := time.Date(2026, 12, 19, 4, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		now := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return clock
		}
		f.setNow(now)
		tweak := func(c *Config) {
			c.TTL = time.Hour
			c.Now = now
		}
		cacheA := newObjectTestCache(t, f, "race", tweak)
		data := []byte("raced record")
		ref, err := cacheA.Store.Put(ctx, data, Meta{})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		clockMu.Lock()
		clock = clock.Add(2 * time.Hour)
		clockMu.Unlock()

		hookHit := make(chan struct{})
		hookRelease := make(chan struct{})
		var once sync.Once
		recordKey := recordFullKey("race", ref.Hash)
		f.setBeforeDelete(func(key string) {
			if strings.HasSuffix(key, "/"+recordKey) || key == recordKey {
				once.Do(func() {
					close(hookHit)
					<-hookRelease
				})
			}
		})
		cacheB := newObjectTestCache(t, f, "race", tweak)
		gcDone := make(chan struct {
			result GCResult
			err    error
		}, 1)
		go func() {
			res, gcErr := cacheA.GC(ctx, now())
			gcDone <- struct {
				result GCResult
				err    error
			}{res, gcErr}
		}()
		<-hookHit
		// 并发写入者刷新同一 hash：新对象 ETag 变化，过期 GC 的条件删除必须跳过。
		if _, err := cacheB.Store.Put(ctx, data, Meta{}); err != nil {
			close(hookRelease)
			t.Fatalf("concurrent fresh Put: %v", err)
		}
		close(hookRelease)
		out := <-gcDone
		if out.err != nil {
			t.Fatalf("GC: %v", out.err)
		}
		if _, ok := f.rawObject(recordKey); !ok {
			t.Fatal("GC deleted fresh record written concurrently")
		}
		if got, err := cacheB.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("fresh record unreadable after GC race: %q, %v", got, err)
		}
	})

	t.Run("GC conditional delete protects refreshed upload mapping", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		clock := time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		now := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return clock
		}
		cache := newObjectTestCache(t, f, "upr", func(c *Config) {
			c.UploadTTL = time.Hour
			c.Now = now
		})
		hash := HashBytes([]byte("upload payload"))
		if err := cache.Uploads.RememberContext(ctx, "telegram", "bot", hash, "old-id"); err != nil {
			t.Fatalf("Remember: %v", err)
		}
		clockMu.Lock()
		clock = clock.Add(2 * time.Hour)
		clockMu.Unlock()

		fullKey := uploadFullKey("upr", cache.Uploads.Key("telegram", "bot", hash))
		hookHit := make(chan struct{})
		hookRelease := make(chan struct{})
		var once sync.Once
		f.setBeforeDelete(func(key string) {
			if key == fullKey {
				once.Do(func() {
					close(hookHit)
					<-hookRelease
				})
			}
		})
		gcDone := make(chan struct {
			removed int
			err     error
		}, 1)
		go func() {
			removed, gcErr := cache.Uploads.GCContext(ctx, now())
			gcDone <- struct {
				removed int
				err     error
			}{removed, gcErr}
		}()
		<-hookHit
		if err := cache.Uploads.RememberContext(ctx, "telegram", "bot", hash, "fresh-id"); err != nil {
			close(hookRelease)
			t.Fatalf("concurrent Remember: %v", err)
		}
		close(hookRelease)
		out := <-gcDone
		if out.err != nil {
			t.Fatalf("upload GC: %v", out.err)
		}
		if out.removed != 0 {
			t.Fatalf("upload GC removed %d, want 0 (ETag changed)", out.removed)
		}
		entry, ok := cache.Uploads.Lookup("telegram", "bot", hash)
		if !ok || entry.MediaID != "fresh-id" {
			t.Fatalf("fresh upload mapping lost: %+v, %v", entry, ok)
		}
	})
}

func TestObjectStoreUploaderAndInboundReuseAcrossNodes(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	clock := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	f.setNow(func() time.Time { return clock })
	tweak := func(c *Config) {
		c.TTL = time.Hour
		c.UploadTTL = 24 * time.Hour
		c.Now = func() time.Time { return clock }
	}
	cacheA := newObjectTestCache(t, f, "reuse", tweak)
	cacheB := newObjectTestCache(t, f, "reuse", tweak)

	// 内容缓存 + 上传缓存：内容过期但 upload_ttl 内仍复用平台 media id。
	data := []byte("upload reuse object bytes")
	ref, err := cacheA.Store.Put(ctx, data, Meta{MIME: "image/png", Name: "a.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	adapterA := &fakeUploader{}
	uploaderA := cacheA.Uploader(adapterA)
	id, err := uploaderA.Upload(ctx, "wechat", "bot-1", transport.Media{Hash: ref.Hash})
	if err != nil {
		t.Fatalf("Upload A: %v", err)
	}
	clock = clock.Add(2 * time.Hour)
	if _, err := cacheA.GC(ctx, clock); err != nil {
		t.Fatalf("GC: %v", err)
	}
	if _, err := cacheA.Store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("content should expire: %v", err)
	}
	if _, ok := cacheA.Uploads.Lookup("wechat", "bot-1", ref.Hash); !ok {
		t.Fatal("upload mapping should outlive content within upload_ttl")
	}
	adapterB := &fakeUploader{}
	reused, err := cacheB.Uploader(adapterB).Upload(ctx, "wechat", "bot-1", transport.Media{Hash: ref.Hash})
	if err != nil || reused != id || adapterB.callCount() != 0 {
		t.Fatalf("reuse after eviction = %q, %v, calls=%d; want %q", reused, err, adapterB.callCount(), id)
	}

	// 入站来源键跨节点命中：B 不触发 downloader。
	inboundData := []byte("inbound decrypted media bytes")
	downloader := &fakeMediaDownloader{result: transport.NewMediaDownloadResult(inboundData, "image/png", "in.png")}
	inboundA, err := NewInboundDownloader(cacheA.Store, downloader)
	if err != nil {
		t.Fatalf("NewInboundDownloader A: %v", err)
	}
	refIn, err := inboundA.Download(ctx, InboundRequest{Platform: "wechat", Account: "bot-1", URL: "https://cdn.example/in.png", AESKey: "aes-key"})
	if err != nil {
		t.Fatalf("inbound A: %v", err)
	}
	if downloader.calls.Load() != 1 {
		t.Fatalf("downloader calls = %d, want 1", downloader.calls.Load())
	}
	inboundB, err := NewInboundDownloader(cacheB.Store, downloader)
	if err != nil {
		t.Fatalf("NewInboundDownloader B: %v", err)
	}
	refB, err := inboundB.Download(ctx, InboundRequest{Platform: "wechat", Account: "bot-1", URL: "https://cdn.example/in.png", AESKey: "aes-key"})
	if err != nil {
		t.Fatalf("inbound B: %v", err)
	}
	if refB.Hash != refIn.Hash || downloader.calls.Load() != 1 {
		t.Fatalf("inbound B = %+v, calls=%d; want cached %s", refB, downloader.calls.Load(), refIn.Hash)
	}
	if cacheB.Stats().InboundCacheHits == 0 {
		t.Fatalf("inbound cache hit metric missing: %+v", cacheB.Stats())
	}
	got, err := cacheB.Store.Get(ctx, refB)
	if err != nil || !bytes.Equal(got, inboundData) {
		t.Fatalf("inbound content B = %q, %v", got, err)
	}

	// Fetch + PrepareEffect 复用共享对象缓存中的 URL/hash 引用。
	mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("remote image bytes"))
	}))
	defer mediaServer.Close()
	fetchURL := mediaServer.URL + "/remote.png"
	fetched, err := Fetch(ctx, cacheA.Store, fetchURL, Meta{})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	localPath := filepath.Join(t.TempDir(), "local.bin")
	if err := os.WriteFile(localPath, []byte("local effect media"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	e := effect.Effect{Message: effect.Message{Segments: []event.Segment{{
		Type: event.SegmentImage,
		URL:  fetchURL,
	}, {
		Type: event.SegmentImage,
		Extra: map[string]jsonx.RawMessage{
			"file_path": jsonx.RawMessage(`"` + filepath.ToSlash(localPath) + `"`),
		},
	}}}}
	prepared, err := PrepareEffect(ctx, cacheB.Store, e)
	if err != nil {
		t.Fatalf("PrepareEffect: %v", err)
	}
	if prepared.Message.Segments[0].MediaHash != fetched.Hash {
		t.Fatalf("URL segment hash = %q, want %q", prepared.Message.Segments[0].MediaHash, fetched.Hash)
	}
	localHash := HashBytes([]byte("local effect media"))
	if prepared.Message.Segments[1].MediaHash != localHash {
		t.Fatalf("local segment hash = %q, want %q", prepared.Message.Segments[1].MediaHash, localHash)
	}
	if got, err := cacheB.Store.Get(ctx, Ref{Hash: localHash}); err != nil || string(got) != "local effect media" {
		t.Fatalf("prepared local media in B = %q, %v", got, err)
	}
}

type fakeMediaDownloader struct {
	calls  atomic.Int64
	result transport.MediaDownloadResult
}

func (f *fakeMediaDownloader) DownloadInboundMedia(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	f.calls.Add(1)
	return f.result, nil
}

func TestObjectStoreCancellationFaultRecoveryAndLifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("init has no network side effects and close is idempotent", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		cache := newObjectTestCache(t, f, "init", nil)
		if f.requestCount() != 0 {
			t.Fatalf("NewCache performed %d network requests", f.requestCount())
		}
		if err := cache.Health(ctx); err != nil {
			t.Fatalf("Health: %v", err)
		}
		if err := cache.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := cache.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if _, err := cache.Store.Put(ctx, []byte("x"), Meta{}); !errors.Is(err, ErrClosed) {
			t.Fatalf("Put after close = %v", err)
		}
		if _, err := cache.Store.Get(ctx, Ref{Hash: HashBytes([]byte("x"))}); !errors.Is(err, ErrClosed) {
			t.Fatalf("Get after close = %v", err)
		}
		if err := cache.Uploads.Remember("p", "a", HashBytes([]byte("x")), "id"); !errors.Is(err, ErrClosed) {
			t.Fatalf("Remember after close = %v", err)
		}
		if err := cache.Health(ctx); !errors.Is(err, ErrClosed) {
			t.Fatalf("Health after close = %v", err)
		}
	})

	t.Run("put cancellation returns promptly and late completion stays consistent", func(t *testing.T) {
		// 回归 #726：取消时已被服务端接受的 PUT 仍可能在释放后完成，断言不能与
		// fake S3 handler 的完成时序竞争；验证本地缓存未提前发布且晚完成对象保持一致。
		f := newFakeS3(t, "media-bucket")
		cache := newObjectTestCache(t, f, "cancel", func(c *Config) { c.ObjectStoreConfig.MaxRetries = 0 })
		started := make(chan struct{})
		release := make(chan struct{})
		stored := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseNow()
		var once sync.Once
		f.setBeforeStorePut(func(key string) int {
			if strings.Contains(key, "/records/") {
				once.Do(func() {
					close(started)
					<-release
				})
			}
			return 0
		})
		f.mu.Lock()
		f.afterStorePut = func(string) { close(stored) }
		f.mu.Unlock()
		reqCtx, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		data := []byte("cancel object put")
		go func() {
			_, err := cache.Store.Put(reqCtx, data, Meta{})
			result <- err
		}()
		<-started
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled Put = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancelled Put did not return promptly")
		}
		if stats := cache.Stats(); stats.Entries != 0 || stats.BackendErrors != 0 {
			t.Fatalf("cancelled Put published local state before backend completion: %+v", stats)
		}
		releaseNow()
		select {
		case <-stored:
		case <-time.After(5 * time.Second):
			t.Fatal("accepted PUT did not finish after release")
		}
		got, err := cache.Store.Get(ctx, Ref{Hash: HashBytes(data)})
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("late completed object = %q, %v; want intact payload", got, err)
		}
	})

	t.Run("gc cancellation leaves consistent state", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		cache := newObjectTestCache(t, f, "gc cancel", nil)
		ref, err := cache.Store.Put(ctx, []byte("keep during gc cancel"), Meta{})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		f.setIntercept(func(method, key string, r *http.Request) (int, bool) {
			if method == http.MethodGet && key == "" {
				once.Do(func() {
					close(started)
					<-release
				})
			}
			return 0, false
		})
		reqCtx, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() {
			_, err := cache.GC(reqCtx, time.Now())
			result <- err
		}()
		<-started
		cancel()
		select {
		case err := <-result:
			close(release)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled GC = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("cancelled GC did not return promptly")
		}
		f.setIntercept(nil)
		if got, err := cache.Store.Get(ctx, ref); err != nil || string(got) != "keep during gc cancel" {
			t.Fatalf("state after cancelled GC = %q, %v", got, err)
		}
	})

	t.Run("transient backend failure recovers without corrupting cache", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		cache := newObjectTestCache(t, f, "recover", func(c *Config) {
			c.ObjectStoreConfig.MaxRetries = 1
			c.ObjectStoreConfig.RetryBackoff = time.Millisecond
			c.ObjectStoreConfig.MaxBackoff = time.Millisecond
			c.ObjectStoreConfig.Sleep = func(context.Context, time.Duration) error { return nil }
		})
		data := []byte("recoverable object")
		ref, err := cache.Store.Put(ctx, data, Meta{})
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		fullKey := recordFullKey("recover", ref.Hash)
		var fail atomic.Bool
		fail.Store(true)
		f.setIntercept(func(method, key string, r *http.Request) (int, bool) {
			if method == http.MethodGet && strings.HasSuffix(key, fullKey) && fail.Load() {
				return http.StatusServiceUnavailable, true
			}
			return 0, false
		})
		_, err = cache.Store.Get(ctx, ref)
		if !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("Get during outage = %v, want ErrBackendUnavailable", err)
		}
		if cache.Stats().BackendErrors == 0 {
			t.Fatalf("backend errors not counted: %+v", cache.Stats())
		}
		assertNoSecretLeak(t, err, f.server.URL, "media-bucket", "test-access-key", "test-secret-key")
		fail.Store(false)
		f.setIntercept(nil)
		if got, err := cache.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("Get after recovery = %q, %v", got, err)
		}
	})

	t.Run("health propagates typed errors and recovers", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		cache := newObjectTestCache(t, f, "health", func(c *Config) { c.ObjectStoreConfig.MaxRetries = 0 })
		var fail atomic.Bool
		fail.Store(true)
		f.setIntercept(func(method, key string, r *http.Request) (int, bool) {
			if fail.Load() && method == http.MethodHead && key == "" {
				return http.StatusServiceUnavailable, true
			}
			return 0, false
		})
		err := cache.Health(ctx)
		if !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("Health during outage = %v, want ErrBackendUnavailable", err)
		}
		assertNoSecretLeak(t, err, f.server.URL, "media-bucket", "test-access-key", "test-secret-key")
		fail.Store(false)
		f.setIntercept(nil)
		if err := cache.Health(ctx); err != nil {
			t.Fatalf("Health after recovery: %v", err)
		}
	})

	t.Run("repeated init close no goroutine leak", func(t *testing.T) {
		baseline := runtime.NumGoroutine()
		cfg := ObjectStoreConfig{
			Endpoint:  "https://127.0.0.1:1",
			Bucket:    "media-bucket",
			AccessKey: "access",
			SecretKey: "secret",
		}
		for range 32 {
			b, err := NewS3Backend(cfg)
			if err != nil {
				t.Fatalf("NewS3Backend: %v", err)
			}
			if err := b.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := b.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
		}
		if after := runtime.NumGoroutine(); after > baseline+2 {
			t.Fatalf("goroutines grew: before=%d after=%d", baseline, after)
		}
	})
}

// TestObjectStoreEncryptedAuthFailureTypedAndNonDestructive 验证密文损坏/密钥
// 不一致返回 typed ErrCorrupt，但不会把可能仍有效的共享对象隔离删除。
func TestObjectStoreEncryptedAuthFailureTypedAndNonDestructive(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	key := bytes.Repeat([]byte{0x11}, 32)
	wrongKey := bytes.Repeat([]byte{0x22}, 32)
	cache := newObjectTestCache(t, f, "encfail", func(c *Config) { c.EncryptKey = key })
	data := []byte("encrypted typed corruption payload")
	ref, err := cache.Store.Put(ctx, data, Meta{MIME: "application/octet-stream"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	fullKey := recordFullKey("encfail", ref.Hash)

	wrong := newObjectTestCache(t, f, "encfail", func(c *Config) { c.EncryptKey = wrongKey })
	if _, err := wrong.Store.Get(ctx, ref); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Get with wrong key = %v, want ErrCorrupt", err)
	}
	if _, ok := f.rawObject(fullKey); !ok {
		t.Fatal("wrong-key read destructively quarantined shared object")
	}

	obj, ok := f.rawObject(fullKey)
	if !ok || len(obj.data) == 0 {
		t.Fatal("encrypted record missing")
	}
	obj.data[len(obj.data)-1] ^= 0xff
	f.rawPut(fullKey, obj.data, obj.meta)
	if _, err := cache.Store.Get(ctx, ref); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Get corrupted ciphertext = %v, want ErrCorrupt", err)
	}
	if _, ok := f.rawObject(fullKey); !ok {
		t.Fatal("corrupted ciphertext was destructively quarantined")
	}
	if cache.Stats().BackendErrors == 0 {
		t.Fatalf("backend errors not counted: %+v", cache.Stats())
	}
}

// TestNewCacheBackendSelection 验证公开构造入口对 backend 的大小写/空值/
// 未知值处理与向后兼容。
func TestNewCacheBackendSelection(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	objectCfg := func() Config {
		return Config{
			Backend:           " OBJECT ",
			MaxBytes:          1 << 20,
			ObjectStoreConfig: f.objectConfig("norm"),
		}
	}
	cache, err := NewCache(objectCfg())
	if err != nil {
		t.Fatalf("NewCache(object): %v", err)
	}
	defer func() { _ = cache.Close() }()
	if kind, ok := cache.Store.(interface{ BackendKind() string }); !ok || kind.BackendKind() != "object" {
		t.Fatalf("object backend kind missing: %T", cache.Store)
	}
	data := []byte("normalized backend bytes")
	ref, err := cache.Store.Put(ctx, data, Meta{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got, err := cache.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get = %q, %v", got, err)
	}

	emptyBackend, err := NewCache(Config{MaxBytes: 1 << 20, ObjectStoreConfig: f.objectConfig("norm2")})
	if err != nil {
		t.Fatalf("NewCache(empty backend + object config): %v", err)
	}
	_ = emptyBackend.Close()

	local, err := NewCache(Config{Backend: " LOCAL ", Dir: t.TempDir(), MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("NewCache(local): %v", err)
	}
	if kind, ok := local.Store.(interface{ BackendKind() string }); !ok || kind.BackendKind() != "local" {
		t.Fatalf("local backend kind missing: %T", local.Store)
	}
	_ = local.Close()

	if _, err := NewCache(Config{Backend: "cloud", Dir: t.TempDir()}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewCache(unknown backend) = %v, want ErrInvalidConfig", err)
	}
}
