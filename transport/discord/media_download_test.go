package discord

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func mediaHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func newMediaTestAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "discord-bot-secret-557",
		Mode:       "interactions",
		ListenAddr: "127.0.0.1:0",
		PublicKey:  strings.Repeat("0", 64),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestDownloadInboundMediaAttachmentURLAndPolicy557 验证 Discord 附件 URL 下载：
// 不透传调用方 Authorization、保留元数据、错误脱敏 token、大小/取消边界。
func TestDownloadInboundMediaAttachmentURLAndPolicy557(t *testing.T) {
	payload := []byte("\x89PNG\r\n\x1a\ndiscord-media-557")
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/attachments/1/pic.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(payload)
		case "/denied":
			http.Error(w, "denied discord-bot-secret-557", http.StatusForbidden)
		case "/big":
			w.Header().Set("Content-Length", "1024")
			_, _ = w.Write([]byte("x"))
		case "/slow":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	a := newMediaTestAdapter(t)
	res, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL: srv.URL + "/attachments/1/pic.png",
		Headers: map[string]string{
			"Authorization": "Bearer caller-secret",
			"X-Trace":       "ok",
		},
	})
	if err != nil {
		t.Fatalf("DownloadInboundMedia: %v", err)
	}
	if gotAuth != "" {
		t.Fatalf("attachment request leaked Authorization header: %q", gotAuth)
	}
	if res.Hash != mediaHash(payload) || res.Size != int64(len(payload)) || res.MIME != "image/png" || res.Filename != "pic.png" {
		t.Fatalf("result = %+v", res)
	}

	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/denied"}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("403 err = %v, want ErrMediaInvalid", err)
	} else if strings.Contains(err.Error(), "discord-bot-secret-557") || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("403 error leaked token or URL: %v", err)
	}
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/big", MaxBytes: 8}); !errors.Is(err, transport.ErrMediaTooLarge) {
		t.Fatalf("oversize err = %v, want ErrMediaTooLarge", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{URL: srv.URL + "/attachments/1/pic.png"}); !errors.Is(err, transport.ErrMediaDownload) {
		t.Fatalf("canceled err = %v, want ErrMediaDownload", err)
	}

	// 仅有平台媒体 ID 没有附件 URL：没有公开附件解析 API，必须返回 typed ErrNotSupported。
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "att-1"}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("media id err = %v, want ErrNotSupported", err)
	}
	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("empty err = %v, want ErrMediaInvalid", err)
	}

	// timeout 是总预算：阻塞响应在请求超时内返回 typed ErrMediaDownload。
	start := make(chan struct{}, 1)
	var hits atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		start <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(slow.Close)
	_, err = a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL:     slow.URL + "/slow",
		Timeout: 30 * time.Millisecond,
	})
	if !errors.Is(err, transport.ErrMediaDownload) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v, want ErrMediaDownload + DeadlineExceeded", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("slow request hits = %d, want 1", hits.Load())
	}
	select {
	case <-start:
	default:
		t.Fatal("slow handler was not invoked")
	}
}
