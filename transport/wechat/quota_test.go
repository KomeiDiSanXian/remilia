package wechat

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

// TestWebhookQuotaGuard533 回归 #533：WeChat webhook 直接 append 遇到
// GuardedSpool quota error 时返回 503 且不入队。
func TestWebhookQuotaGuard533(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"}
	fixed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1, Burst: 1}, qos.WithClock(func() time.Time { return fixed }))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	inner := spool.NewMemory()
	a, crypt := newWechatDurableAdapter(t, qos.Guard(inner, limiter, account))
	request := func(msgID string) *http.Request {
		payload := fmt.Sprintf(`{"msgid":%q,"create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"response_url":"http://example.invalid/hook","msgtype":"text","text":{"content":"/ping"}}`, msgID)
		enc, err := crypt.Encrypt(payload)
		if err != nil {
			t.Fatalf("Encrypt: %v", err)
		}
		env, err := jsonx.Marshal(map[string]string{"encrypt": enc})
		if err != nil {
			t.Fatalf("marshal envelope: %v", err)
		}
		q := url.Values{}
		q.Set("msg_signature", crypt.Signature("1700000001", "nonce", enc))
		q.Set("timestamp", "1700000001")
		q.Set("nonce", "nonce")
		return httptest.NewRequest(http.MethodPost, "/wechat/webhook?"+q.Encode(), bytes.NewReader(env))
	}
	rec := httptest.NewRecorder()
	a.handleWebhook(rec, request("m1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	a.handleWebhook(rec, request("m2"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("over-quota status = %d, want 503", rec.Code)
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
