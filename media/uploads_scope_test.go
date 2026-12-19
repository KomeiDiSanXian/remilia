package media

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type scopedFakeUploader struct {
	mu    sync.Mutex
	calls map[string]int
}

func (u *scopedFakeUploader) UploadMedia(_ context.Context, m transport.Media) (string, error) {
	kind := "file"
	if strings.HasPrefix(m.MIME, "image/") {
		kind = "image"
	}
	u.mu.Lock()
	if u.calls == nil {
		u.calls = make(map[string]int)
	}
	key := kind + ":" + m.Name
	u.calls[key]++
	n := u.calls[key]
	u.mu.Unlock()
	return kind + "-media-" + m.Name + "-" + strconv.Itoa(n), nil
}

func (u *scopedFakeUploader) count(key string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls[key]
}

// TestUploadCacheScopedEntriesIsolateAndPersist594 回归 #594：
// 带适配器作用域的缓存条目按 scope 隔离、持久化 kind/name 元数据，旧的无
// 元数据条目仍可读取但不会冒充其他维度。
func TestUploadCacheScopedEntriesIsolateAndPersist594(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	cache, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("OpenUploadCache: %v", err)
	}
	hash := HashBytes([]byte("same bytes"))
	if cache.KeyScoped("wechat", "1", hash, "") != cache.Key("wechat", "1", hash) {
		t.Fatal("empty scope must preserve legacy key")
	}
	if cache.KeyScoped("wechat", "1", hash, "image\x00a.png") == cache.KeyScoped("wechat", "1", hash, "file\x00a.pdf") {
		t.Fatal("different scopes share cache key")
	}

	imgEntry := UploadEntry{MediaID: "image-media-id", Kind: "image", Name: "a.png"}
	fileEntry := UploadEntry{MediaID: "file-media-id", Kind: "file", Name: "document.pdf"}
	if err := cache.RememberEntryScopedContext(context.Background(), "wechat", "1", hash, "image\x00a.png", imgEntry); err != nil {
		t.Fatalf("remember image: %v", err)
	}
	if err := cache.RememberEntryScopedContext(context.Background(), "wechat", "1", hash, "file\x00document.pdf", fileEntry); err != nil {
		t.Fatalf("remember file: %v", err)
	}
	legacy := UploadEntry{MediaID: "legacy-media-id"}
	if err := cache.RememberEntry("wechat", "1", hash, legacy); err != nil {
		t.Fatalf("remember legacy: %v", err)
	}

	gotImg, ok := cache.LookupScoped("wechat", "1", hash, "image\x00a.png")
	if !ok || gotImg.MediaID != "image-media-id" || gotImg.Kind != "image" || gotImg.Name != "a.png" {
		t.Fatalf("scoped image lookup = %+v, %v", gotImg, ok)
	}
	gotFile, ok := cache.LookupScoped("wechat", "1", hash, "file\x00document.pdf")
	if !ok || gotFile.MediaID != "file-media-id" || gotFile.Kind != "file" || gotFile.Name != "document.pdf" {
		t.Fatalf("scoped file lookup = %+v, %v", gotFile, ok)
	}
	if got, ok := cache.Lookup("wechat", "1", hash); !ok || got.MediaID != "legacy-media-id" || got.Kind != "" || got.Name != "" {
		t.Fatalf("legacy lookup = %+v, %v", got, ok)
	}
	if got, ok := cache.LookupScoped("wechat", "1", hash, "image\x00other.png"); ok {
		t.Fatalf("missing scope unexpectedly hit: %+v", got)
	}
	if err := cache.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	gotImg, ok = reopened.LookupScoped("wechat", "1", hash, "image\x00a.png")
	if !ok || gotImg.MediaID != "image-media-id" || gotImg.Kind != "image" || gotImg.Name != "a.png" {
		t.Fatalf("reopened image lookup = %+v, %v", gotImg, ok)
	}
	gotFile, ok = reopened.LookupScoped("wechat", "1", hash, "file\x00document.pdf")
	if !ok || gotFile.MediaID != "file-media-id" || gotFile.Kind != "file" || gotFile.Name != "document.pdf" {
		t.Fatalf("reopened file lookup = %+v, %v", gotFile, ok)
	}
	gotLegacy, ok := reopened.Lookup("wechat", "1", hash)
	if !ok || gotLegacy.MediaID != "legacy-media-id" {
		t.Fatalf("reopened legacy lookup = %+v, %v", gotLegacy, ok)
	}
	now = now.Add(2 * time.Hour)
	if removed := reopened.GC(time.Time{}); removed != 3 {
		t.Fatalf("GC removed %d, want 3 scoped+legacy entries", removed)
	}
	if reopened.Len() != 0 {
		t.Fatalf("entries after GC = %d", reopened.Len())
	}
}

// TestUploaderCacheMetaSeparatesKindsAndNames594 验证 media.Uploader 的
// CacheMeta 扩展：同字节不同 kind/filename 触发新上传并返回对应 ID；
// 相同维度复用缓存；旧/缺元数据条目按未命中重新上传；并发无串用。
func TestUploaderCacheMetaSeparatesKindsAndNames594(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	cache, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("OpenUploadCache: %v", err)
	}
	store := newTestStore(t, Config{})
	adapter := &scopedFakeUploader{}
	cacheMeta := func(_ string, m transport.Media) UploadCacheMeta {
		kind := "file"
		if strings.HasPrefix(m.MIME, "image/") {
			kind = "image"
		}
		return UploadCacheMeta{Scope: kind + "\x00" + m.Name, Kind: kind, Name: m.Name}
	}
	uploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: adapter, CacheMeta: cacheMeta})
	if err != nil {
		t.Fatalf("NewUploader: %v", err)
	}

	data := []byte("identical bytes 594")
	image := transport.Media{Data: data, MIME: "image/png", Name: "a.png"}
	file := transport.Media{Data: data, MIME: "application/pdf", Name: "document.pdf"}
	first, err := uploader.Upload(ctx, "wechat", "1", image)
	if err != nil || first != "image-media-a.png-1" {
		t.Fatalf("image upload = %q %v", first, err)
	}
	again, err := uploader.Upload(ctx, "wechat", "1", image)
	if err != nil || again != first || adapter.count("image:a.png") != 1 {
		t.Fatalf("repeat image upload = %q %v count=%d, want cached hit", again, err, adapter.count("image:a.png"))
	}
	gotFile, err := uploader.Upload(ctx, "wechat", "1", file)
	if err != nil || gotFile == first || gotFile != "file-media-document.pdf-1" {
		t.Fatalf("file upload = %q %v, want distinct upload id", gotFile, err)
	}
	if adapter.count("image:a.png") != 1 || adapter.count("file:document.pdf") != 1 {
		t.Fatalf("uploader calls image=%d file=%d, want 1/1", adapter.count("image:a.png"), adapter.count("file:document.pdf"))
	}
	renamed, err := uploader.Upload(ctx, "wechat", "1", transport.Media{Data: data, MIME: "image/png", Name: "b.png"})
	if err != nil || renamed == first || renamed != "image-media-b.png-1" {
		t.Fatalf("renamed image upload = %q %v", renamed, err)
	}

	hash := HashBytes(data)
	entry, ok := cache.LookupScoped("wechat", "1", hash, "image\x00a.png")
	if !ok || entry.Kind != "image" || entry.Name != "a.png" || entry.MediaID != first {
		t.Fatalf("stored scoped metadata = %+v, %v", entry, ok)
	}

	// 旧缓存条目标识缺失元数据：即使人为写入同 scope 键也必须视为未命中。
	if err := cache.RememberEntryScopedContext(ctx, "wechat", "1", hash, "image\x00a.png", UploadEntry{MediaID: "stale-without-meta"}); err != nil {
		t.Fatalf("seed stale entry: %v", err)
	}
	fresh, err := uploader.Upload(ctx, "wechat", "1", image)
	if err != nil || fresh == "stale-without-meta" || fresh != "image-media-a.png-2" {
		t.Fatalf("upload over stale metadata = %q %v, want fresh upload", fresh, err)
	}
	entry, ok = cache.LookupScoped("wechat", "1", hash, "image\x00a.png")
	if !ok || entry.Kind != "image" || entry.Name != "a.png" || entry.MediaID != fresh {
		t.Fatalf("stale entry not replaced: %+v, %v", entry, ok)
	}

	// 旧版仅 hash 条目与 scoped 键分离，不被误用。
	if err := cache.Remember("wechat", "1", hash, "legacy-hash-only"); err != nil {
		t.Fatalf("seed legacy hash entry: %v", err)
	}
	file2, err := uploader.Upload(ctx, "wechat", "1", file)
	if err != nil || file2 != gotFile || file2 == "legacy-hash-only" {
		t.Fatalf("file upload reused legacy hash entry: %q %v", file2, err)
	}

	// 取消请求不得写入缓存或调用上传器。
	before := adapter.count("file:document.pdf")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := uploader.Upload(canceled, "wechat", "1", transport.Media{Data: data, MIME: "application/pdf", Name: "cancel.pdf"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled upload err = %v, want context.Canceled", err)
	}
	if adapter.count("file:cancel.pdf") != 0 || before != adapter.count("file:document.pdf") {
		t.Fatal("canceled upload invoked uploader")
	}

	// 并发上传相同字节的不同维度，返回值必须与请求维度匹配且不互相覆盖。
	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var m transport.Media
			var wantKind string
			switch i % 3 {
			case 0:
				m = transport.Media{Data: data, MIME: "image/png", Name: "concurrent.png"}
				wantKind = "image-media-concurrent.png"
			case 1:
				m = transport.Media{Data: data, MIME: "application/pdf", Name: "concurrent.pdf"}
				wantKind = "file-media-concurrent.pdf"
			default:
				m = transport.Media{Data: data, MIME: "image/png", Name: "concurrent.png"}
				wantKind = "image-media-concurrent.png"
			}
			id, uploadErr := uploader.Upload(ctx, "wechat", "1", m)
			if uploadErr != nil {
				errs <- uploadErr
				return
			}
			if !strings.HasPrefix(id, wantKind+"-") {
				errs <- errors.New("cross-kind cache id: " + id + " for " + wantKind)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent upload error: %v", err)
		}
	}
	imgConcurrent, ok := cache.LookupScoped("wechat", "1", hash, "image\x00concurrent.png")
	if !ok || !strings.HasPrefix(imgConcurrent.MediaID, "image-media-concurrent.png-") || imgConcurrent.Kind != "image" {
		t.Fatalf("concurrent image cache = %+v, %v", imgConcurrent, ok)
	}
	fileConcurrent, ok := cache.LookupScoped("wechat", "1", hash, "file\x00concurrent.pdf")
	if !ok || !strings.HasPrefix(fileConcurrent.MediaID, "file-media-concurrent.pdf-") || fileConcurrent.Kind != "file" {
		t.Fatalf("concurrent file cache = %+v, %v", fileConcurrent, ok)
	}

	if err := cache.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopenedUploader, err := NewUploader(UploaderConfig{Cache: reopened, Uploader: adapter, CacheMeta: cacheMeta})
	if err != nil {
		t.Fatalf("NewUploader reopened: %v", err)
	}
	beforeImage := adapter.count("image:a.png")
	afterRestart, err := reopenedUploader.Upload(ctx, "wechat", "1", image)
	if err != nil || afterRestart != fresh || adapter.count("image:a.png") != beforeImage {
		t.Fatalf("reopened scoped cache miss: %q %v calls=%d want=%d", afterRestart, err, adapter.count("image:a.png"), beforeImage)
	}
}
