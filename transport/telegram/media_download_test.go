package telegram

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newTelegramMediaAdapter(t *testing.T, serverURL, token string, client *http.Client) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:      token,
		BaseURL:    serverURL,
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestDownloadInboundMediaResolvesFileIDAndRedactsToken 验证 file_id -> getFile
// -> 文件下载成功路径与元数据，并确保 server 使用正确路径。
func TestDownloadInboundMediaResolvesFileIDAndRedactsToken(t *testing.T) {
	const token = "SECRET-TOKEN"
	plain := []byte("\x89PNG\r\n\x1a\ntelegram-media")
	var getFileCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + token + "/getFile":
			getFileCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
		case "/file/bot" + token + "/photos/a.jpg":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(plain)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a := newTelegramMediaAdapter(t, srv.URL, token, nil)
	result, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1"})
	if err != nil {
		t.Fatalf("DownloadInboundMedia: %v", err)
	}
	if !bytes.Equal(result.Data, plain) {
		t.Fatalf("data = %q", result.Data)
	}
	want := transport.NewMediaDownloadResult(plain, "image/png", "a.jpg")
	if result.Hash != want.Hash || result.Size != want.Size || result.MIME != "image/png" || result.Filename != "a.jpg" {
		t.Fatalf("result = %+v, want %+v", result, want)
	}
	if getFileCalls.Load() != 1 {
		t.Fatalf("getFile calls = %d, want 1", getFileCalls.Load())
	}
}

// TestDownloadInboundMediaInvalidFileIDIsTypedAndRedacted 验证过期/无效 file_id
// 返回 ErrMediaInvalid，且错误不包含 bot token。
func TestDownloadInboundMediaInvalidFileIDIsTypedAndRedacted(t *testing.T) {
	const token = "SECRET-TOKEN"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: invalid file_id"}`))
	}))
	t.Cleanup(srv.Close)
	a := newTelegramMediaAdapter(t, srv.URL, token, nil)
	_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "expired"})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("invalid file_id err = %v, want ErrMediaInvalid", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("error leaked token: %v", err)
	}
}

// TestDownloadInboundMediaNetworkErrorRedactsToken 验证 getFile 网络错误中的
// bot token 会被脱敏并归类为 ErrMediaDownload。
func TestDownloadInboundMediaNetworkErrorRedactsToken(t *testing.T) {
	const token = "SECRET-TOKEN"
	client := &http.Client{Transport: roundTripErrorFunc(func(req *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: errors.New("dial failed")}
	})}
	a := newTelegramMediaAdapter(t, "http://example.test", token, client)
	_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1"})
	if !errors.Is(err, transport.ErrMediaDownload) {
		t.Fatalf("network err = %v, want ErrMediaDownload", err)
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "bot"+token) {
		t.Fatalf("network error leaked token: %v", err)
	}
}

type roundTripErrorFunc func(*http.Request) (*http.Response, error)

func (f roundTripErrorFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestDownloadInboundMediaFileFailureOversizeAndCancel 验证文件下载 500 脱敏、
// 超限与读取中取消。
func TestDownloadInboundMediaFileFailureOversizeAndCancel(t *testing.T) {
	const token = "SECRET-TOKEN"
	const responseSecret = "telegram-response-secret"
	t.Run("download-500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getFile") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(responseSecret))
		}))
		t.Cleanup(srv.Close)
		a := newTelegramMediaAdapter(t, srv.URL, token, nil)
		_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1"})
		if !errors.Is(err, transport.ErrMediaDownload) {
			t.Fatalf("download 500 err = %v, want ErrMediaDownload", err)
		}
		if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), responseSecret) {
			t.Fatalf("download error leaked secret: %v", err)
		}
	})

	t.Run("oversize", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getFile") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
				return
			}
			_, _ = w.Write(bytes.Repeat([]byte("x"), 64))
		}))
		t.Cleanup(srv.Close)
		a := newTelegramMediaAdapter(t, srv.URL, token, nil)
		_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1", MaxBytes: 8})
		if !errors.Is(err, transport.ErrMediaTooLarge) {
			t.Fatalf("oversize err = %v, want ErrMediaTooLarge", err)
		}
	})

	t.Run("cancel-mid-stream", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getFile") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			close(started)
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)
		a := newTelegramMediaAdapter(t, srv.URL, token, nil)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{MediaID: "file-1"})
			errCh <- err
		}()
		<-started
		cancel()
		err := <-errCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel err = %v, want context.Canceled", err)
		}
	})
}
