package telegram

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

// TestWebhookQuotaGuard533 回归 #533：Telegram webhook 直接 append 遇到
// GuardedSpool quota error 时返回 503 且不进入内存队列。
func TestWebhookQuotaGuard533(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"}
	fixed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1, Burst: 1}, qos.WithClock(func() time.Time { return fixed }))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	inner := spool.NewMemory()
	a, err := New(Config{
		Account:    account,
		Token:      "TOKEN",
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
		Spool:      qos.Guard(inner, limiter, account),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	const body = `{"update_id":9,"message":{"message_id":44,"date":1700000000,"chat":{"id":1,"type":"private"},"from":{"id":2,"first_name":"Bob"},"text":"hi"}}`
	post := func(payload string) int {
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(payload)))
		return rec.Code
	}
	if code := post(body); code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", code)
	}
	if code := post(strings.Replace(body, `"update_id":9`, `"update_id":10`, 1)); code != http.StatusServiceUnavailable {
		t.Fatalf("over-quota status = %d, want 503", code)
	}
	if got := len(a.events); got != 1 {
		t.Fatalf("enqueued = %d, want 1", got)
	}
	if got := inner.Stats(); got.Appended != 1 || got.Pending != 1 {
		t.Fatalf("spool stats = %+v, want appended=1 pending=1", got)
	}
	stats := limiter.Stats(account)
	if stats.Throttled != 1 || stats.ByReason[qos.ReasonRate] != 1 {
		t.Fatalf("limiter stats = %+v, want throttled=1 rate=1", stats)
	}
}
