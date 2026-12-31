package qq

// #902 安全回归：QQ webhook 在读取请求体前拒绝过期时间戳与缺失/畸形签名头，
// 并在读取前拒绝超限 Content-Length。

import (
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

type qqTrapBody struct{ read atomic.Bool }

func (b *qqTrapBody) Read([]byte) (int, error) {
	b.read.Store(true)
	return 0, errors.New("body must not be read")
}
func (b *qqTrapBody) Close() error { return nil }

func TestQQWebhookPreBodyRejectionAndLimits902(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if a.cfg.ReadHeaderTimeout != inboundhttp.DefaultReadHeaderTimeout ||
		a.cfg.ReadTimeout != inboundhttp.DefaultReadTimeout ||
		a.cfg.IdleTimeout != inboundhttp.DefaultIdleTimeout {
		t.Fatalf("default timeouts = %v/%v/%v", a.cfg.ReadHeaderTimeout, a.cfg.ReadTimeout, a.cfg.IdleTimeout)
	}

	validSigFormat := strings.Repeat("0", 128)
	cases := []struct {
		name string
		ts   string
		sig  string
		want int
	}{
		{"missing-timestamp", "", validSigFormat, http.StatusUnauthorized},
		{"stale-timestamp", "1600000000", validSigFormat, http.StatusUnauthorized},
		{"missing-signature", "1700000000", "", http.StatusUnauthorized},
		{"malformed-signature", "1700000000", "deadbeef", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := &qqTrapBody{}
			req := httptest.NewRequest(http.MethodPost, "/qq/webhook", body)
			req.ContentLength = 16
			if tc.ts != "" {
				req.Header.Set(headerTimestamp, tc.ts)
			}
			if tc.sig != "" {
				req.Header.Set(headerSignature, tc.sig)
			}
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d body=%q, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if body.read.Load() {
				t.Fatal("request body read before pre-body rejection")
			}
		})
	}

	body := &qqTrapBody{}
	req := httptest.NewRequest(http.MethodPost, "/qq/webhook", body)
	req.ContentLength = maxQQWebhookBody + 1
	req.Header.Set(headerTimestamp, "1700000000")
	req.Header.Set(headerSignature, validSigFormat)
	rec := httptest.NewRecorder()
	a.handleWebhook(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || body.read.Load() {
		t.Fatalf("oversized status=%d read=%v, want 413 without read", rec.Code, body.read.Load())
	}

	if _, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:       "app",
		AppSecret:   "secret",
		Mode:        "webhook",
		ListenAddr:  "127.0.0.1:0",
		ReadTimeout: -time.Second,
	}); err == nil {
		t.Fatal("negative ReadTimeout accepted")
	}
}
