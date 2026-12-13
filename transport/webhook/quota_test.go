package webhook

import (
	"net/http"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// TestHandlerQuotaRejectedReturns503 验证 #241 的 503 契约：入口 spool 用
// qos.GuardedSpool 包装后，超配额的 Append 被映射为 HTTP 503。
func TestHandlerQuotaRejectedReturns503(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	limiter, err := qos.NewLimiter(qos.Config{PerSecond: 1, Burst: 1})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	s := spool.NewMemory()
	r, err := New(Config{
		Account: account,
		Spool:   qos.Guard(s, limiter, account),
		Parse: func(_ *http.Request, body []byte) ([]transport.Delivery, error) {
			return []transport.Delivery{{
				Receipt: transport.Receipt(string(body)),
				Raw:     transport.RawEvent{Payload: body},
			}}, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := r.Handler()
	if rec := post(t, h, "one"); rec.Code != http.StatusOK {
		t.Fatalf("first post = %d, want 200", rec.Code)
	}
	if rec := post(t, h, "two"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("over-quota post = %d, want 503", rec.Code)
	}
	if stats := s.Stats(); stats.Appended != 1 {
		t.Fatalf("stats = %+v, want appended=1", stats)
	}
}
