package media

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type mediaPolicyUploader struct {
	calls atomic.Int32
}

func (u *mediaPolicyUploader) UploadMedia(context.Context, transport.Media) (string, error) {
	u.calls.Add(1)
	return "uploaded", nil
}

// TestMediaURLDownloadEntryPointsShareHardenedRedirectPolicy628 回归 #628：
// media.Fetcher / Resolver / Uploader 与 transport.HTTPMediaDownload 对
// HTTPS→HTTP 降级重定向必须一致拒绝，不写缓存/不触发上传，并脱敏 URL/密钥。
func TestMediaURLDownloadEntryPointsShareHardenedRedirectPolicy628(t *testing.T) {
	const secret = "SECRET-628-REDIRECT"
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte("should not be fetched"))
	}))
	t.Cleanup(target.Close)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/next", http.StatusFound)
	}))
	t.Cleanup(tlsSrv.Close)
	rawURL := tlsSrv.URL + "/start?token=" + secret
	client := tlsSrv.Client()

	type entry struct {
		name string
		run  func(store Store, up *mediaPolicyUploader) error
	}
	entries := []entry{
		{
			name: "transport.HTTPMediaDownload",
			run: func(Store, *mediaPolicyUploader) error {
				_, err := transport.HTTPMediaDownload(context.Background(), transport.HTTPMediaDownloadOptions{
					Client: client, URL: rawURL, Redact: []string{secret},
				})
				return err
			},
		},
		{
			name: "media.Fetcher",
			run: func(store Store, _ *mediaPolicyUploader) error {
				_, err := (&Fetcher{Store: store, Client: client}).Fetch(context.Background(), rawURL, Meta{})
				return err
			},
		},
		{
			name: "media.Resolver",
			run: func(store Store, _ *mediaPolicyUploader) error {
				_, err := (&Resolver{Store: store, Resolver: &stubResolver{url: rawURL}, Client: client}).Resolve(context.Background(), "media-id", Meta{})
				return err
			},
		},
		{
			name: "media.Uploader",
			run: func(store Store, up *mediaPolicyUploader) error {
				u, err := NewUploader(UploaderConfig{
					Store: store, Uploader: up,
					Fetcher: &Fetcher{Store: store, Client: client},
				})
				if err != nil {
					return err
				}
				_, err = u.Upload(context.Background(), "platform", "account", transport.Media{URL: rawURL, Name: "x.png"})
				return err
			},
		},
	}
	for _, tc := range entries {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t, Config{})
			up := &mediaPolicyUploader{}
			err := tc.run(store, up)
			if !errors.Is(err, transport.ErrMediaDownload) {
				t.Fatalf("error = %v, want transport.ErrMediaDownload", err)
			}
			if hits := targetHits.Load(); hits != 0 {
				t.Fatalf("http downgrade target hit %d times", hits)
			}
			if stats := store.Stats(); stats.Entries != 0 {
				t.Fatalf("rejected redirect wrote cache entries: %+v", stats)
			}
			if up.calls.Load() != 0 {
				t.Fatalf("rejected redirect invoked uploader %d times", up.calls.Load())
			}
			if msg := err.Error(); strings.Contains(msg, secret) || strings.Contains(msg, tlsSrv.URL) {
				t.Fatalf("error leaked URL/secret: %v", err)
			}
		})
	}
}

// TestFetcherSizeLimitUsesSharedHardenedErrors628 验证 legacy Fetcher 的大小
// 上限与共享下载器一致，返回 ErrTooLarge + transport.ErrMediaTooLarge 且不写缓存。
func TestFetcherSizeLimitUsesSharedHardenedErrors628(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	t.Cleanup(server.Close)
	store := newTestStore(t, Config{})
	_, err := (&Fetcher{Store: store, MaxBytes: 4}).Fetch(context.Background(), server.URL+"/a?token=SECRET628SIZE", Meta{})
	if !errors.Is(err, ErrTooLarge) || !errors.Is(err, transport.ErrMediaTooLarge) {
		t.Fatalf("oversize error = %v, want ErrTooLarge + transport.ErrMediaTooLarge", err)
	}
	if strings.Contains(err.Error(), "SECRET628SIZE") {
		t.Fatalf("oversize error leaked URL secret: %v", err)
	}
	if stats := store.Stats(); stats.Entries != 0 {
		t.Fatalf("oversize fetch wrote cache: %+v", stats)
	}
}

// TestCacheDownloadInboundReusesPersistentWrapper628 验证 Cache.DownloadInbound
// 不再为每次调用创建一次性 InboundDownloader 包装器。
func TestCacheDownloadInboundReusesPersistentWrapper628(t *testing.T) {
	store := newTestStore(t, Config{})
	cache := &Cache{Store: store}
	data := []byte("dedup-media")
	var calls atomic.Int32
	dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		calls.Add(1)
		return transport.NewMediaDownloadResult(data, "image/png", "a.png"), nil
	})
	if _, err := cache.DownloadInbound(context.Background(), dl, InboundRequest{
		Platform: "satori", Account: "1", URL: "https://cdn.example/a.png",
	}); err != nil {
		t.Fatalf("first DownloadInbound: %v", err)
	}
	first := cache.inbound
	if first == nil {
		t.Fatal("cache did not retain InboundDownloader")
	}
	ref, err := cache.DownloadInbound(context.Background(), dl, InboundRequest{
		Platform: "satori", Account: "1", URL: "https://cdn.example/a.png",
	})
	if err != nil {
		t.Fatalf("second DownloadInbound: %v", err)
	}
	if cache.inbound != first {
		t.Fatal("Cache.DownloadInbound created a throwaway wrapper on second call")
	}
	if calls.Load() != 1 {
		t.Fatalf("downloader calls = %d, want 1 (source cache reuse)", calls.Load())
	}
	if ref.Hash != HashBytes(data) {
		t.Fatalf("ref hash = %s, want %s", ref.Hash, HashBytes(data))
	}
}
