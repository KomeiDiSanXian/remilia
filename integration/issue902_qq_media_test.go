package integration

// #902 集成回归：QQ 转发消息解析出的攻击者可控 Segment.URL 进入媒体缓存
// 管线时，必须在请求 token/媒体之前被拒绝且不产生缓存；可信官方/白名单
// 主机保持下载 -> 内容寻址缓存 -> ref 流程。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
)

func TestQQInboundMediaUntrustedForwardURLRejectedBeforeCache902(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var requests atomic.Int32
	var authHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		authHeader.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"qq-integration-token-902","expires_in":3600}`))
		case "/forward.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nuntrusted-forward-902"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	account := identity.AccountRef{Tenant: "t", Platform: "qq", Account: "902"}
	// 默认配置不信任 httptest 主机；BaseURL/TokenURL 指向同一测试服务，确保
	// 拒绝发生在 access token 与媒体请求之前。
	untrusted, err := qq.New(qq.Config{
		Account: account, AppID: "app-902", AppSecret: "secret-902", Mode: "ws",
		BaseURL: srv.URL, TokenURL: srv.URL + "/token",
	})
	if err != nil {
		t.Fatalf("qq.New untrusted: %v", err)
	}
	forwardedURL := srv.URL + "/forward.png"
	content := fmt.Sprintf("[聊天记录]\n=== 消息 1 ===\n[消息内容] 看附件\n[发送者] 攻击者\n[附件1] 类型:图片 文件名:a.png 尺寸:10x20 大小:1KB URL:%s", forwardedURL)
	payload := []byte(fmt.Sprintf(`{"id":"evt-fwd-902","message_type":102,"content":%q,"timestamp":"2026-12-31T00:00:00Z","author":{"user_openid":"u1"}}`, content))
	ev, err := untrusted.Decode(transport.Delivery{
		Receipt: "r-fwd-902",
		Raw:     transport.RawEvent{Payload: payload, Headers: map[string]string{"t": "C2C_MESSAGE_CREATE", "id": "evt-fwd-902"}},
	})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	var forwardURL string
	for _, seg := range ev.Segments {
		if seg.Type != event.SegmentForward {
			continue
		}
		var rec qq.ForwardRecord
		if err := jsonx.Unmarshal(seg.Extra[event.SegmentExtraForwardNodes], &rec); err != nil {
			t.Fatalf("unmarshal forward_nodes: %v", err)
		}
		for _, node := range rec.Nodes {
			for _, nodeSeg := range node.Segments {
				if nodeSeg.URL != "" {
					forwardURL = nodeSeg.URL
				}
			}
		}
	}
	if forwardURL != forwardedURL {
		t.Fatalf("forward URL = %q, want %q", forwardURL, forwardedURL)
	}

	cache, err := media.NewCache(media.Config{Dir: t.TempDir(), MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("media.NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	inbound, err := media.NewInboundDownloader(cache.Store, untrusted)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	if _, err := inbound.Download(ctx, media.InboundRequest{
		Platform: "qq", Account: account.Account, URL: forwardURL, Filename: "a.png", MIME: "image/png",
	}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("untrusted forward Download err = %v, want ErrMediaInvalid", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("untrusted forward requests = %d, want 0 (token/media must not be requested)", got)
	}
	if got, _ := authHeader.Load().(string); got != "" {
		t.Fatalf("untrusted forward received Authorization %q", got)
	}
	if stats := cache.Store.Stats(); stats.Entries != 0 || stats.InboundSuccess != 0 || stats.InboundFailures == 0 {
		t.Fatalf("cache stats after untrusted reject = %+v, want failure and no entry", stats)
	}

	// 显式把测试主机加入白名单后，同一事件/URL 仍能完成下载并写入内容缓存。
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	trusted, err := qq.New(qq.Config{
		Account: account, AppID: "app-902", AppSecret: "secret-902", Mode: "ws",
		BaseURL: srv.URL, TokenURL: srv.URL + "/token",
		TrustedMediaHosts: []string{parsed.Hostname()},
	})
	if err != nil {
		t.Fatalf("qq.New trusted: %v", err)
	}
	trustedInbound, err := media.NewInboundDownloader(cache.Store, trusted)
	if err != nil {
		t.Fatalf("NewInboundDownloader trusted: %v", err)
	}
	ref, err := trustedInbound.Download(ctx, media.InboundRequest{
		Platform: "qq", Account: account.Account, URL: forwardURL, Filename: "a.png", MIME: "image/png",
	})
	if err != nil {
		t.Fatalf("trusted forward Download: %v", err)
	}
	if ref.Hash == "" || ref.Size == 0 {
		t.Fatalf("trusted ref = %+v, want cached content", ref)
	}
	if got := requests.Load(); got < 2 {
		t.Fatalf("trusted requests = %d, want token + media", got)
	}
}
