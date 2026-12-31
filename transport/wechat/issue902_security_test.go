package wechat

// #902 安全回归：WeChat webhook 在读取请求体前拒绝过期时间戳与缺失签名/
// nonce，并在读取前拒绝超限 Content-Length。

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
)

type wechatTrapBody struct{ read atomic.Bool }

func (b *wechatTrapBody) Read([]byte) (int, error) {
	b.read.Store(true)
	return 0, errors.New("body must not be read")
}
func (b *wechatTrapBody) Close() error { return nil }

func TestWeChatWebhookPreBodyRejectionAndLimits902(t *testing.T) {
	now := time.Unix(1700000000, 0)
	aesKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	a, err := New(Config{
		Account:        identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:          "bot",
		Mode:           ModeWebhook,
		Token:          "token",
		EncodingAESKey: aesKey,
		ListenAddr:     "127.0.0.1:0",
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if a.cfg.ReadHeaderTimeout != inboundhttp.DefaultReadHeaderTimeout ||
		a.cfg.ReadTimeout != inboundhttp.DefaultReadTimeout ||
		a.cfg.IdleTimeout != inboundhttp.DefaultIdleTimeout {
		t.Fatalf("default timeouts = %v/%v/%v", a.cfg.ReadHeaderTimeout, a.cfg.ReadTimeout, a.cfg.IdleTimeout)
	}

	sig := strings.Repeat("0", 40)
	cases := []struct {
		name  string
		query string
	}{
		{"missing-timestamp", "nonce=nonce&msg_signature=" + sig},
		{"stale-timestamp", "timestamp=1600000000&nonce=nonce&msg_signature=" + sig},
		{"missing-signature", "timestamp=1700000000&nonce=nonce"},
		{"missing-nonce", "timestamp=1700000000&msg_signature=" + sig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := &wechatTrapBody{}
			req := httptest.NewRequest(http.MethodPost, "/wechat/webhook?"+tc.query, body)
			req.ContentLength = 16
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d body=%q, want 403", rec.Code, rec.Body.String())
			}
			if body.read.Load() {
				t.Fatal("request body read before pre-body rejection")
			}
		})
	}

	body := &wechatTrapBody{}
	req := httptest.NewRequest(http.MethodPost, "/wechat/webhook?timestamp=1700000000&nonce=nonce&msg_signature="+sig, body)
	req.ContentLength = (4 << 20) + 1
	rec := httptest.NewRecorder()
	a.handleWebhook(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || body.read.Load() {
		t.Fatalf("oversized status=%d read=%v, want 413 without read", rec.Code, body.read.Load())
	}

	if _, err := New(Config{
		Account:        identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:          "bot",
		Mode:           ModeWebhook,
		Token:          "token",
		EncodingAESKey: aesKey,
		ListenAddr:     "127.0.0.1:0",
		ReadTimeout:    -time.Second,
	}); err == nil {
		t.Fatal("negative ReadTimeout accepted")
	}
}
