package telegram

// #902 安全回归：Telegram webhook 的 secret 校验与 body 上限先于请求体读取。

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
)

type telegramTrapBody struct{ read atomic.Bool }

func (b *telegramTrapBody) Read([]byte) (int, error) {
	b.read.Store(true)
	return 0, errors.New("body must not be read")
}
func (b *telegramTrapBody) Close() error { return nil }

func TestTelegramWebhookPreBodyRejectionAndLimits902(t *testing.T) {
	a, err := New(Config{
		Account:       identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:         "TOKEN",
		Mode:          "webhook",
		ListenAddr:    "127.0.0.1:0",
		WebhookSecret: "webhook-secret-902",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if a.cfg.ReadHeaderTimeout != inboundhttp.DefaultReadHeaderTimeout ||
		a.cfg.ReadTimeout != inboundhttp.DefaultReadTimeout ||
		a.cfg.IdleTimeout != inboundhttp.DefaultIdleTimeout {
		t.Fatalf("default timeouts = %v/%v/%v", a.cfg.ReadHeaderTimeout, a.cfg.ReadTimeout, a.cfg.IdleTimeout)
	}

	for _, secret := range []string{"", "wrong-secret"} {
		body := &telegramTrapBody{}
		req := httptest.NewRequest(http.MethodPost, "/telegram/webhook", body)
		req.ContentLength = 16
		if secret != "" {
			req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
		}
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("secret %q status = %d, want 401", secret, rec.Code)
		}
		if body.read.Load() {
			t.Fatalf("secret %q request body read before auth rejection", secret)
		}
	}

	body := &telegramTrapBody{}
	req := httptest.NewRequest(http.MethodPost, "/telegram/webhook", body)
	req.ContentLength = maxWebhookBody + 1
	req.Header.Set("X-Telegram-Bot-Api-Secret-Token", "webhook-secret-902")
	rec := httptest.NewRecorder()
	a.handleWebhook(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", rec.Code)
	}
	if body.read.Load() {
		t.Fatal("oversized request body read despite Content-Length precheck")
	}

	if _, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:       "TOKEN",
		Mode:        "webhook",
		ListenAddr:  "127.0.0.1:0",
		ReadTimeout: -time.Second,
	}); err == nil {
		t.Fatal("negative ReadTimeout accepted")
	}
}
