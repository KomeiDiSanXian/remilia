package onebot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

// TestHTTPPostQuotaGuard533 回归 #533：OneBot http_post 直接 append 使用
// GuardedSpool 时，超配额请求返回可重试 503 且不进入内存队列或 spool；
// wait 模式在请求 context 取消时同样返回 503，不提前持久化。
func TestHTTPPostQuotaGuard533(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"}
	fixed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	newAdapter := func(t *testing.T, mode qos.OverQuota) (*Adapter, spool.Spool, *qos.Limiter) {
		t.Helper()
		limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1, Burst: 1}, qos.WithClock(func() time.Time { return fixed }))
		if err != nil {
			t.Fatalf("NewLimiter: %v", err)
		}
		inner := spool.NewMemory()
		guarded := qos.GuardWithMode(inner, limiter, account, mode)
		a, err := New(Config{
			Account:    account,
			Mode:       "http_post",
			ListenAddr: "127.0.0.1:0",
			APIURL:     "http://127.0.0.1:1",
			Spool:      guarded,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return a, inner, limiter
	}
	request := func(body string) *http.Request {
		return httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	}
	secondBody := strings.Replace(groupEvent, `"message_id":42`, `"message_id":43`, 1)
	if secondBody == groupEvent {
		t.Fatal("failed to derive distinct message id")
	}

	t.Run("reject_over_quota_returns_503_before_ack", func(t *testing.T) {
		a, inner, limiter := newAdapter(t, qos.OverQuotaReject)
		rec := httptest.NewRecorder()
		a.handleHTTPPost(rec, request(groupEvent))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("first status = %d, want 204", rec.Code)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("enqueued after first = %d, want 1", got)
		}
		rec = httptest.NewRecorder()
		a.handleHTTPPost(rec, request(secondBody))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("over-quota status = %d, want 503", rec.Code)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("enqueued after reject = %d, want 1", got)
		}
		if got := inner.Stats(); got.Appended != 1 || got.Pending != 1 {
			t.Fatalf("spool stats = %+v, want appended=1 pending=1", got)
		}
		stats := limiter.Stats(account)
		if stats.Allowed != 1 || stats.Throttled != 1 || stats.ByReason[qos.ReasonRate] != 1 {
			t.Fatalf("limiter stats = %+v, want allowed=1 throttled=1 rate=1", stats)
		}
	})

	t.Run("wait_mode_canceled_returns_503_without_persist", func(t *testing.T) {
		a, inner, limiter := newAdapter(t, qos.OverQuotaWait)
		rec := httptest.NewRecorder()
		a.handleHTTPPost(rec, request(groupEvent))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("first status = %d, want 204", rec.Code)
		}
		req := request(secondBody)
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		rec = httptest.NewRecorder()
		a.handleHTTPPost(rec, req.WithContext(ctx))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("canceled wait status = %d, want 503", rec.Code)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("enqueued after cancel = %d, want 1", got)
		}
		if got := inner.Stats(); got.Appended != 1 || got.Pending != 1 {
			t.Fatalf("spool stats = %+v, want appended=1 pending=1", got)
		}
		stats := limiter.Stats(account)
		if stats.Allowed != 1 || stats.Throttled != 1 {
			t.Fatalf("limiter stats = %+v, want allowed=1 throttled=1", stats)
		}
	})
}
