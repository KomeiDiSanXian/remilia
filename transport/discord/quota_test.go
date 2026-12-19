package discord

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

// TestInteractionsQuotaGuard533 回归 #533：Discord interactions 直接 append
// 遇到 GuardedSpool quota error 时返回 503（不返回 deferred ACK {"type":5}）
// 且不入队。
func TestInteractionsQuotaGuard533(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"}
	fixed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1, Burst: 1}, qos.WithClock(func() time.Time { return fixed }))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	inner := spool.NewMemory()
	a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 2, Spool: qos.Guard(inner, limiter, account)})
	rec := postSignedInteraction(t, a, priv, interactionQueueTestBody)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"type":5}` {
		t.Fatalf("first response = %d %q, want 200 deferred ACK", rec.Code, rec.Body.String())
	}
	second := strings.Replace(interactionQueueTestBody, `"id":"i1"`, `"id":"i2"`, 1)
	if second == interactionQueueTestBody {
		t.Fatal("failed to derive distinct interaction id")
	}
	rec = postSignedInteraction(t, a, priv, second)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("over-quota status = %d, want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"type":5`) {
		t.Fatalf("over-quota response must not include deferred ACK: %s", rec.Body.String())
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
