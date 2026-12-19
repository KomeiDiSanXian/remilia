package satori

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

// TestWebhookQuotaGuard533 回归 #533：Satori webhook 直接 append 遇到
// GuardedSpool quota error 时返回 503 且不入队。
func TestWebhookQuotaGuard533(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"}
	fixed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1, Burst: 1}, qos.WithClock(func() time.Time { return fixed }))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	inner := spool.NewMemory()
	sp := qos.Guard(inner, limiter, account)
	a := newSatoriDurableAdapter(t, sp)
	post := func(body string) int {
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, satoriDurableRequest(body))
		return rec.Code
	}
	if code := post(sampleEvent); code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", code)
	}
	second := strings.Replace(sampleEvent, `"sn": 11`, `"sn": 12`, 1)
	if second == sampleEvent {
		t.Fatal("failed to derive distinct sn")
	}
	if code := post(second); code != http.StatusServiceUnavailable {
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
