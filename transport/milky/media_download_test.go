package milky

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func milkyMediaAdapter(t *testing.T, baseURL string, client *http.Client) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL:     baseURL,
		AccessToken: "milky-access-secret-557",
		HTTPClient:  client,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func milkyHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestDownloadInboundMediaTempURLResourceIDAndErrors557 覆盖 Milky temp_url 直接
// 下载、resource_id 经 get_resource_temp_url API 解析、认证/大小/超时/取消边界与脱敏。
func TestDownloadInboundMediaTempURLResourceIDAndErrors557(t *testing.T) {
	tempPayload := []byte("\x89PNG\r\n\x1a\nmilky-temp-557")
	resourcePayload := []byte("\xff\xd8\xff\xe0milky-resource-557")
	var apiCalls atomic.Int32
	var apiAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get_resource_temp_url" {
			apiCalls.Add(1)
			apiAuth.Store(r.Header.Get("Authorization"))
			var body struct {
				ResourceID string `json:"resource_id"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = jsonx.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			switch body.ResourceID {
			case "res-ok":
				_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"url":"http://` + r.Host + `/resource.jpg"}}`))
			case "res-auth":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"status":"failed","retcode":401,"message":"milky-access-secret-557 denied"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"status":"failed","retcode":1404,"message":"unsupported action"}`))
			}
			return
		}
		switch r.URL.Path {
		case "/temp.png":
			if r.Header.Get("Authorization") != "" {
				http.Error(w, "unexpected auth", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(tempPayload)
		case "/resource.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(resourcePayload)
		case "/forbidden.png":
			http.Error(w, "denied", http.StatusForbidden)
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

	a := milkyMediaAdapter(t, srv.URL, srv.Client())
	res, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL:     srv.URL + "/temp.png",
		Headers: map[string]string{"Authorization": "Bearer caller"},
	})
	if err != nil {
		t.Fatalf("temp_url DownloadInboundMedia: %v", err)
	}
	if res.Hash != milkyHash(tempPayload) || res.Size != int64(len(tempPayload)) || res.MIME != "image/png" || res.Filename != "temp.png" {
		t.Fatalf("temp_url result = %+v", res)
	}
	if apiCalls.Load() != 0 {
		t.Fatalf("direct temp_url called resolve API %d times", apiCalls.Load())
	}

	// event URL 位置携带 resource_id 时也走平台 API 解析。
	resolved, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: "res-ok"})
	if err != nil {
		t.Fatalf("resource DownloadInboundMedia: %v", err)
	}
	if resolved.Hash != milkyHash(resourcePayload) || resolved.MIME != "image/jpeg" || resolved.Filename != "resource.jpg" {
		t.Fatalf("resource result = %+v", resolved)
	}
	if got, _ := apiAuth.Load().(string); got != "Bearer milky-access-secret-557" {
		t.Fatalf("resolve API auth = %q", got)
	}

	// MediaID 解析同样工作（客户端 token 缓存复用无副作用）。
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "res-ok"}); err != nil {
		t.Fatalf("MediaID resolve: %v", err)
	}

	// API 认证失败：typed ErrMediaInvalid，不回显 token/message。
	_, err = a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "res-auth"})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("api auth err = %v, want ErrMediaInvalid", err)
	}
	if strings.Contains(err.Error(), "milky-access-secret-557") || strings.Contains(err.Error(), "denied") {
		t.Fatalf("api auth error leaked secret/body: %v", err)
	}

	// API 不支持：typed ErrNotSupported。
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "res-unknown"}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("api unsupported err = %v, want ErrNotSupported", err)
	}

	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/forbidden.png"}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("403 err = %v, want ErrMediaInvalid", err)
	}
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/big.png", MaxBytes: 8}); !errors.Is(err, transport.ErrMediaTooLarge) {
		t.Fatalf("oversize err = %v, want ErrMediaTooLarge", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{URL: srv.URL + "/temp.png"}); !errors.Is(err, transport.ErrMediaDownload) {
		t.Fatalf("canceled err = %v, want ErrMediaDownload", err)
	}
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL: srv.URL + "/slow", Timeout: 30 * time.Millisecond,
	}); !errors.Is(err, transport.ErrMediaDownload) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v, want ErrMediaDownload + DeadlineExceeded", err)
	}
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("empty err = %v, want ErrMediaInvalid", err)
	}
}
