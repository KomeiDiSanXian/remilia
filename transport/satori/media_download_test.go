package satori

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newSatoriMediaAdapter(t *testing.T, serverURL, token string) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: serverURL,
		Token:     token,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestDownloadInboundMediaViaProxyWithAdapterAuth 验证通过 Satori proxy 路由下载，
// Authorization 始终由适配器 token 决定，调用方不能覆盖，且 Cookie 不透传。
func TestDownloadInboundMediaViaProxyWithAdapterAuth(t *testing.T) {
	const token = "satori-token"
	plain := []byte("\x89PNG\r\n\x1a\nsatori-media")
	var gotAuth, gotCookie, gotTrace atomic.Value
	var proxyPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyPath.Store(r.URL.Path)
		gotAuth.Store(r.Header.Get("Authorization"))
		gotCookie.Store(r.Header.Get("Cookie"))
		gotTrace.Store(r.Header.Get("X-Trace"))
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(plain)
	}))
	t.Cleanup(srv.Close)
	a := newSatoriMediaAdapter(t, srv.URL, token)
	result, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL: "https://cdn.example/a.png",
		Headers: map[string]string{
			"Authorization": "Bearer evil",
			"Cookie":        "session=secret",
			"X-Trace":       "trace-1",
		},
	})
	if err != nil {
		t.Fatalf("DownloadInboundMedia: %v", err)
	}
	if !bytes.Equal(result.Data, plain) {
		t.Fatalf("data = %q", result.Data)
	}
	want := transport.NewMediaDownloadResult(plain, "image/png", "a.png")
	if result.Hash != want.Hash || result.Size != want.Size || result.MIME != "image/png" || result.Filename != "a.png" {
		t.Fatalf("result = %+v, want %+v", result, want)
	}
	if got, _ := gotAuth.Load().(string); got != "Bearer "+token {
		t.Fatalf("proxy Authorization = %q, want adapter token", got)
	}
	if got, _ := gotCookie.Load().(string); got != "" {
		t.Fatalf("proxy Cookie leaked: %q", got)
	}
	if got, _ := gotTrace.Load().(string); got != "trace-1" {
		t.Fatalf("proxy X-Trace = %q", got)
	}
	if path, _ := proxyPath.Load().(string); !strings.HasPrefix(path, "/v1/proxy/") {
		t.Fatalf("proxy path = %q", path)
	}
}

// TestDownloadInboundMediaErrorsRedactTokenAndBody 验证 404/500 的分类与错误脱敏。
func TestDownloadInboundMediaErrorsRedactTokenAndBody(t *testing.T) {
	const token = "satori-token"
	const bodySecret = "satori-response-secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "missing") {
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
		_, _ = w.Write([]byte(bodySecret))
	}))
	t.Cleanup(srv.Close)
	a := newSatoriMediaAdapter(t, srv.URL, token)

	_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: "https://cdn.example/missing.png"})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("404 err = %v, want ErrMediaInvalid", err)
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), bodySecret) {
		t.Fatalf("404 error leaked secret: %v", err)
	}
	_, err = a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: "https://cdn.example/boom.png"})
	if !errors.Is(err, transport.ErrMediaDownload) {
		t.Fatalf("500 err = %v, want ErrMediaDownload", err)
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), bodySecret) {
		t.Fatalf("500 error leaked secret: %v", err)
	}
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("empty request err = %v, want ErrMediaInvalid", err)
	}
}

// TestDownloadInboundMediaCancelMidStream 验证读取中取消及时返回。
func TestDownloadInboundMediaCancelMidStream(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	a := newSatoriMediaAdapter(t, srv.URL, "tok")
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{URL: "https://cdn.example/stream.png"})
		errCh <- err
	}()
	<-started
	cancel()
	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel err = %v, want context.Canceled", err)
	}
}
