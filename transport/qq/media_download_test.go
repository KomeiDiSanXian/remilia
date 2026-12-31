package qq

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func qqMediaAdapter(t *testing.T, baseURL string, client *http.Client) *Adapter {
	t.Helper()
	var trusted []string
	if parsed, err := url.Parse(baseURL); err == nil && parsed.Hostname() != "" {
		// 测试夹具显式把本地 httptest 主机加入可信媒体主机；默认配置仍拒绝
		// 任意第三方 URL（见 #902 回归测试）。
		trusted = []string{parsed.Hostname()}
	}
	a, err := New(Config{
		Account:           identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:             "qq-app-557",
		AppSecret:         "qq-app-secret-557",
		Mode:              "ws",
		BaseURL:           baseURL,
		TokenURL:          baseURL + "/token",
		TrustedMediaHosts: trusted,
		HTTPClient:        client,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func qqHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestDownloadInboundMediaAttachmentAuthAndErrors557 覆盖 QQ 附件 URL + QQBot
// access token 下载、token 认证失败、下载 403、超限/超时/取消与凭据脱敏。
func TestDownloadInboundMediaAttachmentAuthAndErrors557(t *testing.T) {
	payload := []byte("\xff\xd8\xff\xe0qq-attachment-557")
	var tokenCalls atomic.Int32
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokenCalls.Add(1)
			if r.Header.Get("Content-Type") != "application/json" {
				http.Error(w, "bad content type", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"qq-media-token-557","expires_in":3600}`))
		case "/token-denied":
			http.Error(w, "qq-app-secret-557 forbidden", http.StatusForbidden)
		case "/attachment.png":
			auth := r.Header.Get("Authorization")
			gotAuth.Store(auth)
			if auth != "QQBot qq-media-token-557" {
				http.Error(w, "qq-media-token-557 rejected", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(payload)
		case "/forbidden.png":
			http.Error(w, "denied qq-media-token-557", http.StatusForbidden)
		case "/big.png":
			w.Header().Set("Content-Length", "4096")
			_, _ = w.Write([]byte("x"))
		case "/slow":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	a := qqMediaAdapter(t, srv.URL, srv.Client())
	res, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL:     srv.URL + "/attachment.png",
		Headers: map[string]string{"Authorization": "Bearer caller", "X-Trace": "ok"},
	})
	if err != nil {
		t.Fatalf("attachment DownloadInboundMedia: %v", err)
	}
	if res.Hash != qqHash(payload) || res.Size != int64(len(payload)) || res.MIME != "image/jpeg" || res.Filename != "attachment.png" {
		t.Fatalf("result = %+v", res)
	}
	if got, _ := gotAuth.Load().(string); got != "QQBot qq-media-token-557" {
		t.Fatalf("attachment Authorization = %q", got)
	}

	// token 被缓存复用：同一适配器再次下载不再请求 token 端点。
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/attachment.png"}); err != nil {
		t.Fatalf("second download: %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", tokenCalls.Load())
	}

	// 下载 403：typed ErrMediaInvalid，错误不含 token/app secret。
	_, err = a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/forbidden.png"})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("download 403 err = %v, want ErrMediaInvalid", err)
	}
	for _, secret := range []string{"qq-media-token-557", "qq-app-secret-557", srv.URL} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("download 403 error leaked %q: %v", secret, err)
		}
	}

	// token 端点 403：typed ErrMediaInvalid，不回显响应正文/secret。
	denied := qqMediaAdapter(t, srv.URL, srv.Client())
	// 指向返回 403 的 token 路径。
	denied.cfg.TokenURL = srv.URL + "/token-denied"
	_, err = denied.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/attachment.png"})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("token 403 err = %v, want ErrMediaInvalid", err)
	}
	if strings.Contains(err.Error(), "qq-app-secret-557") || strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("token 403 error leaked secret/body: %v", err)
	}

	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/big.png", MaxBytes: 8}); !errors.Is(err, transport.ErrMediaTooLarge) {
		t.Fatalf("oversize err = %v, want ErrMediaTooLarge", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{URL: srv.URL + "/attachment.png"}); !errors.Is(err, transport.ErrMediaDownload) {
		t.Fatalf("canceled err = %v, want ErrMediaDownload", err)
	}

	// 总超时覆盖 token + 下载；阻塞端点不产生成功结果。
	slowAdapter := qqMediaAdapter(t, srv.URL, srv.Client())
	_, err = slowAdapter.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL: srv.URL + "/slow", Timeout: 30 * time.Millisecond,
	})
	if !errors.Is(err, transport.ErrMediaDownload) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v, want ErrMediaDownload + DeadlineExceeded", err)
	}

	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "att-1"}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("media id err = %v, want ErrNotSupported", err)
	}
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("empty err = %v, want ErrMediaInvalid", err)
	}
}
