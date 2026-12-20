package qq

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

// TestWebhookQuotaGuard533 回归 #533：QQ webhook 直接 append 遇到
// GuardedSpool quota error 时返回 503（不返回 op=12 成功 ACK）且不入队。
func TestWebhookQuotaGuard533(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"}
	fixed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1, Burst: 1}, qos.WithClock(func() time.Time { return fixed }))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	inner := spool.NewMemory()
	sp := qos.Guard(inner, limiter, account)
	a, err := New(Config{
		Account:    account,
		AppID:      "app",
		AppSecret:  "secret",
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
		Now:        func() time.Time { return time.Unix(1700000000, 0) },
		Spool:      sp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	body := `{"op":0,"t":"GROUP_AT_MESSAGE_CREATE","id":"evt-1","d":{"id":"msg-1","content":"<@!bot> /ping","timestamp":"2023-11-15T06:13:20Z","group_openid":"g1","author":{"member_openid":"u1"}}}`
	post := func(payload []byte) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, qqDurableRequest(t, payload))
		return rec
	}
	if rec := post([]byte(body)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"op":12`) {
		t.Fatalf("first response = %d %q, want 200 op=12", rec.Code, rec.Body.String())
	}
	second := strings.Replace(strings.Replace(body, `"id":"evt-1"`, `"id":"evt-2"`, 1), `"id":"msg-1"`, `"id":"msg-2"`, 1)
	if second == body {
		t.Fatal("failed to derive distinct event/message id")
	}
	rec := post([]byte(second))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("over-quota status = %d, want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"op":12`) {
		t.Fatalf("over-quota response must not include op=12 ACK: %s", rec.Body.String())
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
