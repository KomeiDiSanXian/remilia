package media

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type errReadCloser struct {
	err error
}

func (r *errReadCloser) Read([]byte) (int, error) { return 0, r.err }
func (r *errReadCloser) Close() error             { return nil }

type stubResolver struct {
	url   string
	err   error
	gotID string
}

func (r *stubResolver) ResolveMedia(_ context.Context, mediaID string) (string, error) {
	r.gotID = mediaID
	if r.err != nil {
		return "", r.err
	}
	return r.url, nil
}

// TestFetcherRejectsInvalidInputsAndCancellation 覆盖 #394：空 store、非法 URL、
// 非 http(s) scheme 与取消上下文都必须在写入缓存前失败且不留下条目。
func TestFetcherRejectsInvalidInputsAndCancellation(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()

	var nilFetcher *Fetcher
	if _, err := nilFetcher.Fetch(ctx, "http://example.test/a", Meta{}); err == nil || !strings.Contains(err.Error(), "requires a store") {
		t.Fatalf("nil fetcher error = %v", err)
	}
	if _, err := (&Fetcher{}).Fetch(ctx, "http://example.test/a", Meta{}); err == nil || !strings.Contains(err.Error(), "requires a store") {
		t.Fatalf("fetcher without store error = %v", err)
	}

	cases := []struct {
		name    string
		rawURL  string
		wantMsg string
	}{
		{"parse error missing bracket", "http://[::1", "media: parse url"},
		{"parse error escape", "http://%zz", "media: parse url"},
		{"ftp scheme", "ftp://example.test/a", "unsupported url scheme"},
		{"file scheme", "file:///tmp/a", "unsupported url scheme"},
		{"data scheme", "data:text/plain,hi", "unsupported url scheme"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := &Fetcher{Store: store, Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatalf("transport must not be called for invalid URL %q", tc.rawURL)
				return nil, nil
			})}}
			if _, err := fetcher.Fetch(ctx, tc.rawURL, Meta{}); err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("Fetch(%q) error = %v, want %q", tc.rawURL, err, tc.wantMsg)
			}
		})
	}
	if stats := store.Stats(); stats.Entries != 0 || stats.Bytes != 0 {
		t.Fatalf("invalid fetches wrote cache entries: %+v", stats)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	fetcher := &Fetcher{Store: store, Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, req.Context().Err()
	})}}
	if _, err := fetcher.Fetch(canceled, "http://example.test/canceled", Meta{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled fetch error = %v, want context.Canceled", err)
	}
	if stats := store.Stats(); stats.Entries != 0 {
		t.Fatalf("canceled fetch wrote cache entries: %+v", stats)
	}
}

// TestFetcherMetadataDefaultsAndHTTPFailures 覆盖 User-Agent 透传、Content-Type
// 参数归一化、路径文件名默认值、SourceURL 记录、自定义元数据覆盖、非 2xx 状态、
// 传输错误与响应体读取错误的确定性边界。
func TestFetcherMetadataDefaultsAndHTTPFailures(t *testing.T) {
	data := []byte("image body bytes")
	var gotUA atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA.Store(r.Header.Get("User-Agent"))
		switch r.URL.Path {
		case "/missing.png":
			http.NotFound(w, r)
		case "/error.png":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		default:
			w.Header().Set("Content-Type", "image/png; charset=binary")
			_, _ = w.Write(data)
		}
	}))
	t.Cleanup(server.Close)

	store := newTestStore(t, Config{})
	ctx := context.Background()
	fetcher := &Fetcher{Store: store, UserAgent: "remilia-test/1.0"}
	rawURL := server.URL + "/dir/photo.png?size=2"
	ref, err := fetcher.Fetch(ctx, rawURL, Meta{})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got, _ := gotUA.Load().(string); got != "remilia-test/1.0" {
		t.Fatalf("User-Agent = %q, want remilia-test/1.0", got)
	}
	if ref.Hash != HashBytes(data) || ref.Size != int64(len(data)) || ref.MIME != "image/png" || ref.Name != "photo.png" {
		t.Fatalf("unexpected default metadata ref: %+v", ref)
	}
	entry, err := store.Stat(ctx, ref)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if entry.SourceURL != rawURL {
		t.Fatalf("SourceURL = %q, want %q", entry.SourceURL, rawURL)
	}

	override, err := fetcher.Fetch(ctx, server.URL+"/other.jpg", Meta{MIME: "application/x-custom", Name: "override.bin"})
	if err != nil {
		t.Fatalf("Fetch override: %v", err)
	}
	if override.MIME != "application/x-custom" || override.Name != "override.bin" {
		t.Fatalf("explicit metadata was overwritten: %+v", override)
	}

	beforeEntries := store.Stats().Entries
	for _, tc := range []struct {
		path    string
		wantErr string
	}{
		{"/missing.png", "download status 404"},
		{"/error.png", "download status 500"},
	} {
		if _, err := fetcher.Fetch(ctx, server.URL+tc.path, Meta{}); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("Fetch %s error = %v, want %q", tc.path, err, tc.wantErr)
		}
	}
	if store.Stats().Entries != beforeEntries {
		t.Fatalf("non-2xx fetches changed cache entries: before=%d after=%d", beforeEntries, store.Stats().Entries)
	}

	transportFetcher := &Fetcher{Store: store, Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}}
	if _, err := transportFetcher.Fetch(ctx, "http://example.test/a", Meta{}); err == nil ||
		!strings.Contains(err.Error(), "media: download") || !strings.Contains(err.Error(), "dial failed") {
		t.Fatalf("transport failure error = %v", err)
	}

	readFetcher := &Fetcher{Store: store, Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       &errReadCloser{err: errors.New("body exploded")},
		}, nil
	})}}
	if _, err := readFetcher.Fetch(ctx, "http://example.test/read-error", Meta{}); err == nil || !strings.Contains(err.Error(), "media: read download: body exploded") {
		t.Fatalf("read failure error = %v", err)
	}
}

// TestResolverValidationAndMaxBytes 覆盖 Resolver 的 nil 配置、解析错误传播、
// 缺少 store 以及把 MaxBytes 传给下载器的行为。
func TestResolverValidationAndMaxBytes(t *testing.T) {
	store := newTestStore(t, Config{})
	ctx := context.Background()
	var nilResolver *Resolver
	if _, err := nilResolver.Resolve(ctx, "id", Meta{}); err == nil || !strings.Contains(err.Error(), "resolver is required") {
		t.Fatalf("nil resolver error = %v", err)
	}
	if _, err := (&Resolver{Store: store}).Resolve(ctx, "id", Meta{}); err == nil || !strings.Contains(err.Error(), "resolver is required") {
		t.Fatalf("resolver without Resolver error = %v", err)
	}

	sentinel := errors.New("platform lookup failed")
	stub := &stubResolver{err: sentinel}
	if _, err := (&Resolver{Store: store, Resolver: stub}).Resolve(ctx, "media-42", Meta{}); !errors.Is(err, sentinel) {
		t.Fatalf("resolver error = %v, want sentinel", err)
	}
	if stub.gotID != "media-42" {
		t.Fatalf("resolver received id %q, want media-42", stub.gotID)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("resolved-media"))
	}))
	t.Cleanup(server.Close)

	noStore := &Resolver{Resolver: &stubResolver{url: server.URL + "/a.png"}}
	if _, err := noStore.Resolve(ctx, "id", Meta{}); err == nil || !strings.Contains(err.Error(), "requires a store") {
		t.Fatalf("resolver without store error = %v", err)
	}

	limited := &Resolver{Store: store, Resolver: &stubResolver{url: server.URL + "/a.png"}, MaxBytes: 3}
	if _, err := limited.Resolve(ctx, "id", Meta{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("resolver max bytes error = %v, want ErrTooLarge", err)
	}
	if stats := store.Stats(); stats.Entries != 0 {
		t.Fatalf("oversize resolve wrote cache entries: %+v", stats)
	}

	okResolver := &Resolver{Store: store, Resolver: &stubResolver{url: server.URL + "/a.png"}, MaxBytes: 64}
	ref, err := okResolver.Resolve(ctx, "media-7", Meta{MIME: "image/png"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if ref.Hash != HashBytes([]byte("resolved-media")) || ref.MIME != "image/png" {
		t.Fatalf("resolved ref = %+v", ref)
	}
	if got, err := store.Get(ctx, ref); err != nil || !bytes.Equal(got, []byte("resolved-media")) {
		t.Fatalf("resolved bytes = %q, %v", got, err)
	}
}
