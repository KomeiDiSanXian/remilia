package satori

// #902 安全回归：Satori webhook 的 Token/opcode 校验与 body 上限先于请求体读取。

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

type satoriTrapBody struct{ read atomic.Bool }

func (b *satoriTrapBody) Read([]byte) (int, error) {
	b.read.Store(true)
	return 0, errors.New("body must not be read")
}
func (b *satoriTrapBody) Close() error { return nil }

func TestSatoriWebhookPreBodyRejectionAndLimits902(t *testing.T) {
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL:  "http://127.0.0.1:1",
		Token:      "satori-token-902",
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if a.cfg.ReadHeaderTimeout != inboundhttp.DefaultReadHeaderTimeout ||
		a.cfg.ReadTimeout != inboundhttp.DefaultReadTimeout ||
		a.cfg.IdleTimeout != inboundhttp.DefaultIdleTimeout {
		t.Fatalf("default timeouts = %v/%v/%v", a.cfg.ReadHeaderTimeout, a.cfg.ReadTimeout, a.cfg.IdleTimeout)
	}

	body := &satoriTrapBody{}
	req := httptest.NewRequest(http.MethodPost, "/satori/webhook", body)
	req.ContentLength = 16
	req.Header.Set("Satori-Opcode", "0")
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	a.handleWebhook(rec, req)
	if rec.Code != http.StatusUnauthorized || body.read.Load() {
		t.Fatalf("wrong token status=%d read=%v, want 401 without read", rec.Code, body.read.Load())
	}

	body = &satoriTrapBody{}
	req = httptest.NewRequest(http.MethodPost, "/satori/webhook", body)
	req.ContentLength = 16
	req.Header.Set("Authorization", "Bearer satori-token-902")
	req.Header.Set("Satori-Opcode", "not-int")
	rec = httptest.NewRecorder()
	a.handleWebhook(rec, req)
	if rec.Code != http.StatusBadRequest || body.read.Load() {
		t.Fatalf("bad opcode status=%d read=%v, want 400 without read", rec.Code, body.read.Load())
	}

	body = &satoriTrapBody{}
	req = httptest.NewRequest(http.MethodPost, "/satori/webhook", body)
	req.ContentLength = maxWebhookBody + 1
	req.Header.Set("Authorization", "Bearer satori-token-902")
	req.Header.Set("Satori-Opcode", "0")
	rec = httptest.NewRecorder()
	a.handleWebhook(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || body.read.Load() {
		t.Fatalf("oversized status=%d read=%v, want 413 without read", rec.Code, body.read.Load())
	}

	if _, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL:   "http://127.0.0.1:1",
		Mode:        "webhook",
		ListenAddr:  "127.0.0.1:0",
		IdleTimeout: -time.Second,
	}); err == nil {
		t.Fatal("negative IdleTimeout accepted")
	}
}
