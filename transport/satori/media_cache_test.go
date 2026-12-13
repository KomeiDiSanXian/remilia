package satori

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newUploadCountServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"file":"https://cdn.example.com/x"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func newCachedUploadAdapter(t *testing.T, serverURL, platform, account string, cache *media.Cache) *Adapter {
	t.Helper()
	adapter, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: platform, Account: account},
		ServerURL:  serverURL,
		Token:      "tok",
		MediaCache: cache,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return adapter
}

// TestUploadMediaCacheReusesPerPlatformAccount 对应 #238：相同图片在同一
// (platform, account) 只请求一次 upload.create；不同账号/平台各自上传。
func TestUploadMediaCacheReusesPerPlatformAccount(t *testing.T) {
	cache, err := media.NewCache(media.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("media.NewCache: %v", err)
	}
	defer cache.Close()
	srv, calls := newUploadCountServer(t)

	first := newCachedUploadAdapter(t, srv.URL, "satori", "1", cache)
	m := transport.Media{Data: []byte("same image bytes"), MIME: "image/png", Name: "a.png"}
	url1, err := first.UploadMedia(context.Background(), m)
	if err != nil {
		t.Fatalf("first UploadMedia: %v", err)
	}
	url2, err := first.UploadMedia(context.Background(), m)
	if err != nil {
		t.Fatalf("second UploadMedia: %v", err)
	}
	if url1 != url2 || url1 != "https://cdn.example.com/x" {
		t.Fatalf("urls = %q / %q", url1, url2)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upload.create calls = %d, want 1", got)
	}

	otherAccount := newCachedUploadAdapter(t, srv.URL, "satori", "2", cache)
	if _, err := otherAccount.UploadMedia(context.Background(), m); err != nil {
		t.Fatalf("other account UploadMedia: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls after other account = %d, want 2", got)
	}

	otherPlatform := newCachedUploadAdapter(t, srv.URL, "satori-alt", "1", cache)
	if _, err := otherPlatform.UploadMedia(context.Background(), m); err != nil {
		t.Fatalf("other platform UploadMedia: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("calls after other platform = %d, want 3", got)
	}
}

// TestUploadMediaWithoutCacheUploadsEveryTime 验证 cache=nil 时行为不变。
func TestUploadMediaWithoutCacheUploadsEveryTime(t *testing.T) {
	srv, calls := newUploadCountServer(t)
	adapter := newCachedUploadAdapter(t, srv.URL, "satori", "1", nil)
	for range 2 {
		if _, err := adapter.UploadMedia(context.Background(), transport.Media{
			Data: []byte("same image bytes"), MIME: "image/png", Name: "a.png",
		}); err != nil {
			t.Fatalf("UploadMedia: %v", err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upload.create calls = %d, want 2 without cache", got)
	}
}
