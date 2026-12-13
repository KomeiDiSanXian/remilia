package media

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type fakeUploader struct {
	mu    sync.Mutex
	calls int
	last  transport.Media
	fail  error
}

func (f *fakeUploader) UploadMedia(_ context.Context, m transport.Media) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.last = m
	if f.fail != nil {
		return "", f.fail
	}
	return "media-" + HashBytes(m.Data), nil
}

func (f *fakeUploader) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func newTestUploadCache(t *testing.T, dir string, now *time.Time) *UploadCache {
	t.Helper()
	cache, err := OpenUploadCache(UploadCacheConfig{
		Dir: dir,
		TTL: time.Hour,
		Now: func() time.Time { return *now },
	})
	if err != nil {
		t.Fatalf("OpenUploadCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	return cache
}

func TestUploadCachePersistsAndInvalidates(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hash := HashBytes([]byte("image"))
	cache := newTestUploadCache(t, dir, &now)
	if err := cache.Remember("telegram", "bot-1", hash, "file-id-1"); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	entry, ok := cache.Lookup("telegram", "bot-1", hash)
	if !ok || entry.Value() != "file-id-1" {
		t.Fatalf("Lookup = %+v, %v", entry, ok)
	}
	if err := cache.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := OpenUploadCache(UploadCacheConfig{
		Dir: dir,
		TTL: time.Hour,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	entry, ok = reopened.Lookup("telegram", "bot-1", hash)
	if !ok || entry.Value() != "file-id-1" {
		t.Fatalf("Lookup after restart = %+v, %v", entry, ok)
	}
	if err := reopened.Invalidate("telegram", "bot-1", hash); err != nil {
		t.Fatalf("Invalidate: %v", err)
	}
	if _, ok := reopened.Lookup("telegram", "bot-1", hash); ok {
		t.Fatal("entry still present after Invalidate")
	}
}

func TestUploadCacheTTLExpiry(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newTestUploadCache(t, t.TempDir(), &now)
	hash := HashBytes([]byte("image"))
	if err := cache.Remember("discord", "acct", hash, "https://cdn.example/1.png"); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	now = now.Add(2 * time.Hour)
	if entry, ok := cache.Lookup("discord", "acct", hash); ok {
		t.Fatalf("expired entry returned: %+v", entry)
	}
	if cache.Len() != 0 {
		t.Fatalf("expired entry not pruned: len=%d", cache.Len())
	}
}

func TestCacheGCPrunesUploadCache(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newTestUploadCache(t, t.TempDir(), &now)
	hash := HashBytes([]byte("image"))
	if err := cache.Remember("telegram", "bot", hash, "file-id"); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	now = now.Add(2 * time.Hour)
	bundle := &Cache{Store: newTestStore(t, Config{}), Uploads: cache}
	if _, err := bundle.GC(context.Background(), now); err != nil {
		t.Fatalf("GC: %v", err)
	}
	if cache.Len() != 0 {
		t.Fatalf("upload cache entries after GC = %d", cache.Len())
	}
}

func TestUploaderUploadsSameImageOnce(t *testing.T) {
	store := newTestStore(t, Config{})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newTestUploadCache(t, t.TempDir(), &now)
	adapter := &fakeUploader{}
	uploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: adapter})
	if err != nil {
		t.Fatalf("NewUploader: %v", err)
	}
	data := []byte("the same image bytes")
	m := transport.Media{Data: data, MIME: "image/png", Name: "a.png"}
	first, err := uploader.Upload(context.Background(), "telegram", "bot-1", m)
	if err != nil {
		t.Fatalf("Upload first: %v", err)
	}
	second, err := uploader.Upload(context.Background(), "telegram", "bot-1", m)
	if err != nil {
		t.Fatalf("Upload second: %v", err)
	}
	if first != second {
		t.Fatalf("ids = %q vs %q", first, second)
	}
	if adapter.callCount() != 1 {
		t.Fatalf("adapter calls = %d, want 1", adapter.callCount())
	}
	if stats := store.Stats(); stats.Entries != 1 {
		t.Fatalf("store entries = %d, want 1", stats.Entries)
	}
}

func TestUploaderSeparatesPlatformAndAccount(t *testing.T) {
	store := newTestStore(t, Config{})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newTestUploadCache(t, t.TempDir(), &now)
	adapter := &fakeUploader{}
	uploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: adapter})
	if err != nil {
		t.Fatalf("NewUploader: %v", err)
	}
	m := transport.Media{Data: []byte("cross platform image")}
	for _, target := range []struct{ platform, account string }{
		{"telegram", "bot-1"},
		{"telegram", "bot-1"},
		{"telegram", "bot-2"},
		{"discord", "bot-1"},
	} {
		if _, err := uploader.Upload(context.Background(), target.platform, target.account, m); err != nil {
			t.Fatalf("Upload %+v: %v", target, err)
		}
	}
	if adapter.callCount() != 3 {
		t.Fatalf("adapter calls = %d, want 3", adapter.callCount())
	}
}

func TestUploaderTTLExpiryReuploads(t *testing.T) {
	store := newTestStore(t, Config{})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newTestUploadCache(t, t.TempDir(), &now)
	adapter := &fakeUploader{}
	uploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: adapter})
	if err != nil {
		t.Fatalf("NewUploader: %v", err)
	}
	m := transport.Media{Data: []byte("ttl image")}
	if _, err := uploader.Upload(context.Background(), "satori", "acct", m); err != nil {
		t.Fatalf("first Upload: %v", err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := uploader.Upload(context.Background(), "satori", "acct", m); err != nil {
		t.Fatalf("second Upload: %v", err)
	}
	if adapter.callCount() != 2 {
		t.Fatalf("adapter calls = %d, want 2 after TTL", adapter.callCount())
	}
}

func TestUploaderReusesStoredBytesAcrossPlatforms(t *testing.T) {
	var downloads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("downloaded image"))
	}))
	defer server.Close()

	store := newTestStore(t, Config{})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newTestUploadCache(t, t.TempDir(), &now)
	fetcher := NewFetcher(store)
	ref, err := fetcher.Fetch(context.Background(), server.URL+"/a.png", Meta{})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if downloads.Load() != 1 {
		t.Fatalf("downloads = %d", downloads.Load())
	}
	telegramAdapter := &fakeUploader{}
	discordAdapter := &fakeUploader{}
	telegramUploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: telegramAdapter, Fetcher: fetcher})
	if err != nil {
		t.Fatalf("NewUploader telegram: %v", err)
	}
	discordUploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: discordAdapter, Fetcher: fetcher})
	if err != nil {
		t.Fatalf("NewUploader discord: %v", err)
	}
	// 模拟平台 URL 已过期：只有 hash 是可信引用。
	m := transport.Media{Hash: ref.Hash, URL: server.URL + "/expired.png", MIME: "image/png"}
	if _, err := telegramUploader.Upload(context.Background(), "telegram", "bot-1", m); err != nil {
		t.Fatalf("telegram Upload: %v", err)
	}
	if _, err := discordUploader.Upload(context.Background(), "discord", "bot-1", m); err != nil {
		t.Fatalf("discord Upload: %v", err)
	}
	if downloads.Load() != 1 {
		t.Fatalf("cache reuse re-downloaded media: downloads=%d", downloads.Load())
	}
	for name, adapter := range map[string]*fakeUploader{"telegram": telegramAdapter, "discord": discordAdapter} {
		adapter.mu.Lock()
		data := append([]byte(nil), adapter.last.Data...)
		adapter.mu.Unlock()
		if !bytes.Equal(data, []byte("downloaded image")) {
			t.Fatalf("%s adapter data = %q", name, data)
		}
	}
}

func TestUploaderReusesURLMapping(t *testing.T) {
	var downloads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		_, _ = w.Write([]byte("url image"))
	}))
	defer server.Close()

	store := newTestStore(t, Config{})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newTestUploadCache(t, t.TempDir(), &now)
	first := &fakeUploader{}
	second := &fakeUploader{}
	firstUploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: first})
	if err != nil {
		t.Fatalf("NewUploader first: %v", err)
	}
	secondUploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: second})
	if err != nil {
		t.Fatalf("NewUploader second: %v", err)
	}
	m := transport.Media{URL: server.URL + "/a.png", MIME: "image/png"}
	if _, err := firstUploader.Upload(context.Background(), "telegram", "bot-1", m); err != nil {
		t.Fatalf("first Upload: %v", err)
	}
	if _, err := secondUploader.Upload(context.Background(), "discord", "bot-1", m); err != nil {
		t.Fatalf("second Upload: %v", err)
	}
	if downloads.Load() != 1 {
		t.Fatalf("downloads = %d, want 1 (URL should map to cached hash)", downloads.Load())
	}
	if first.callCount() != 1 || second.callCount() != 1 {
		t.Fatalf("adapter calls = %d/%d", first.callCount(), second.callCount())
	}
}

func TestUploaderPropagatesAdapterErrorWithoutCaching(t *testing.T) {
	store := newTestStore(t, Config{})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newTestUploadCache(t, t.TempDir(), &now)
	adapter := &fakeUploader{fail: errors.New("boom")}
	uploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: adapter})
	if err != nil {
		t.Fatalf("NewUploader: %v", err)
	}
	m := transport.Media{Data: []byte("failing image")}
	if _, err := uploader.Upload(context.Background(), "qq", "app", m); err == nil {
		t.Fatal("Upload error = nil")
	}
	if cache.Len() != 0 {
		t.Fatalf("failed upload was cached: len=%d", cache.Len())
	}
}

func TestFetcherRejectsOversizeDownload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer server.Close()
	store := newTestStore(t, Config{})
	fetcher := &Fetcher{Store: store, MaxBytes: 4}
	if _, err := fetcher.Fetch(context.Background(), server.URL, Meta{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Fetch oversize = %v", err)
	}
	if stats := store.Stats(); stats.Entries != 0 {
		t.Fatalf("oversize download was stored: %+v", stats)
	}
}
