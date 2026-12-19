package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type satoriWiringSpool struct {
	*spool.Memory
	calls     atomic.Int32
	appendErr error
}

func (s *satoriWiringSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.calls.Add(1)
	if s.appendErr != nil {
		return spool.Stored{}, s.appendErr
	}
	return s.Memory.Append(ctx, d)
}

// TestBuildTransportWiresSpoolForSatoriWebhook 回归 #537：app 层必须把账号
// spool 传给 Satori webhook，使 2xx 前完成 durable Append，失败返回 503。
func TestBuildTransportWiresSpoolForSatoriWebhook(t *testing.T) {
	const body = `{"sn":7,"type":"message-created","timestamp":1700000000,"message":{"id":"m1","content":"hi","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"a"}}}`

	for _, tc := range []struct {
		name       string
		appendErr  error
		wantStatus int
		wantAppend uint64
	}{
		{name: "AppendBefore200", wantStatus: http.StatusOK, wantAppend: 1},
		{name: "AppendFailureReturns503", appendErr: errors.New("spool: disk full"), wantStatus: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := &satoriWiringSpool{Memory: spool.NewMemory(), appendErr: tc.appendErr}
			ac := AccountConfig{
				Tenant:   "t",
				Platform: "satori",
				Account:  "a",
				Satori: SatoriConfig{
					ServerURL: "http://127.0.0.1:1",
					Token:     "tok",
					Mode:      "webhook",
					Listen:    "127.0.0.1:0",
				},
			}
			source, _, _, err := buildTransportWithMediaAndSpool(ac, nil, sp)
			if err != nil {
				t.Fatalf("buildTransportWithMediaAndSpool: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := source.Connect(ctx); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			t.Cleanup(func() { _ = source.Close(context.Background()) })
			addressed, ok := source.(interface{ Addr() string })
			if !ok {
				t.Fatalf("source %T missing Addr", source)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost,
				"http://"+addressed.Addr()+"/satori/webhook", strings.NewReader(body))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("Satori-Opcode", "0")
			req.Header.Set("Authorization", "Bearer tok")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("POST webhook: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("webhook status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if got := sp.calls.Load(); got != 1 {
				t.Fatalf("Spool.Append calls = %d, want 1", got)
			}
			if got := sp.Stats().Appended; got != tc.wantAppend {
				t.Fatalf("spool appended = %d, want %d", got, tc.wantAppend)
			}
		})
	}
}
