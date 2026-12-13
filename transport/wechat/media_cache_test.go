package wechat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// newUploadWSServer 模拟长连接素材上传，只统计 aibot_upload_media_init 次数。
func newUploadWSServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(frame Frame) {
			data, _ := jsonx.Marshal(frame)
			_ = conn.WriteMessage(websocket.TextMessage, data)
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame Frame
			if err := jsonx.Unmarshal(data, &frame); err != nil {
				continue
			}
			switch frame.Cmd {
			case cmdSubscribe:
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}})
			case cmdUploadInit:
				calls.Add(1)
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}, Body: jsonx.RawMessage(`{"upload_id":"up-1"}`)})
			case cmdUploadChunk:
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}})
			case cmdUploadFinish:
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}, Body: jsonx.RawMessage(`{"media_id":"med-1"}`)})
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func connectUploadAdapter(t *testing.T, serverURL, platform, account string, cache *media.Cache) (*Adapter, context.Context) {
	t.Helper()
	adapter, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: platform, Account: account},
		BotID:      "bot",
		Mode:       ModeWS,
		Secret:     "secret",
		Endpoint:   "ws" + strings.TrimPrefix(serverURL, "http") + "/ws",
		MediaCache: cache,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := adapter.Connect(ctx); err != nil {
		cancel()
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		_ = adapter.Close(context.Background())
		cancel()
	})
	return adapter, ctx
}

// TestUploadMediaCacheReusesPerPlatformAccount 对应 #238：企业微信相同图片
// 在同一 (platform, account) 只上传一次，不重复执行分片上传。
func TestUploadMediaCacheReusesPerPlatformAccount(t *testing.T) {
	cache, err := media.NewCache(media.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("media.NewCache: %v", err)
	}
	defer cache.Close()
	srv, calls := newUploadWSServer(t)
	adapter, ctx := connectUploadAdapter(t, srv.URL, "wechat", "1", cache)

	m := transport.Media{Data: []byte("same image bytes"), MIME: "image/png", Name: "a.png"}
	first, err := adapter.UploadMedia(ctx, m)
	if err != nil {
		t.Fatalf("first UploadMedia: %v", err)
	}
	second, err := adapter.UploadMedia(ctx, m)
	if err != nil {
		t.Fatalf("second UploadMedia: %v", err)
	}
	if first != "med-1" || second != "med-1" {
		t.Fatalf("media ids = %q / %q", first, second)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upload init calls = %d, want 1", got)
	}

	otherAccount, otherCtx := connectUploadAdapter(t, srv.URL, "wechat", "2", cache)
	if _, err := otherAccount.UploadMedia(otherCtx, m); err != nil {
		t.Fatalf("other account UploadMedia: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls after other account = %d, want 2", got)
	}

	otherPlatform, platformCtx := connectUploadAdapter(t, srv.URL, "wechat-alt", "1", cache)
	if _, err := otherPlatform.UploadMedia(platformCtx, m); err != nil {
		t.Fatalf("other platform UploadMedia: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("calls after other platform = %d, want 3", got)
	}
}

// TestUploadMediaWithoutCacheUploadsEveryTime 验证 cache=nil 时行为不变。
func TestUploadMediaWithoutCacheUploadsEveryTime(t *testing.T) {
	srv, calls := newUploadWSServer(t)
	adapter, ctx := connectUploadAdapter(t, srv.URL, "wechat", "1", nil)
	m := transport.Media{Data: []byte("same image bytes"), MIME: "image/png", Name: "a.png"}
	for range 2 {
		if _, err := adapter.UploadMedia(ctx, m); err != nil {
			t.Fatalf("UploadMedia: %v", err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upload init calls = %d, want 2 without cache", got)
	}
}
