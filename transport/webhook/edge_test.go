package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newEdgeReceiver(t *testing.T, cfg Config) *Receiver {
	t.Helper()
	cfg.Account = identity.AccountRef{Tenant: "t", Platform: "webhook", Account: "edge"}
	if cfg.Spool == nil {
		cfg.Spool = spool.NewMemory()
	}
	if cfg.Parse == nil {
		cfg.Parse = func(_ *http.Request, body []byte) ([]transport.Delivery, error) {
			return []transport.Delivery{{Receipt: transport.Receipt(string(body)), Raw: transport.RawEvent{Payload: body}}}, nil
		}
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

func TestHandlerBodyLimitReturns413(t *testing.T) {
	r := newEdgeReceiver(t, Config{MaxBodyBytes: 4})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("12345"))
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", rec.Code)
	}
}

func TestHandlerRejectsZeroDeliveries(t *testing.T) {
	r := newEdgeReceiver(t, Config{
		Parse: func(*http.Request, []byte) ([]transport.Delivery, error) {
			return nil, nil
		},
	})
	rec := post(t, r.Handler(), "anything")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("zero deliveries status = %d, want 400", rec.Code)
	}
}

type failNthSpool struct {
	*spool.Memory
	failAt int
	calls  int
}

func (s *failNthSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.calls++
	if s.calls == s.failAt {
		return spool.Stored{}, errors.New("spool failed mid-batch")
	}
	return s.Memory.Append(ctx, d)
}

func TestHandlerPartialMultiDeliveryAppendFailure(t *testing.T) {
	s := &failNthSpool{Memory: spool.NewMemory(), failAt: 2}
	r := newEdgeReceiver(t, Config{
		Spool: s,
		Parse: func(*http.Request, []byte) ([]transport.Delivery, error) {
			return []transport.Delivery{
				{Receipt: "batch-1", Raw: transport.RawEvent{Payload: []byte("a")}},
				{Receipt: "batch-2", Raw: transport.RawEvent{Payload: []byte("b")}},
			}, nil
		},
	})
	rec := post(t, r.Handler(), "batch")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("partial append failure status = %d, want 503", rec.Code)
	}
	if s.calls != 2 {
		t.Fatalf("Append calls = %d, want 2", s.calls)
	}
	stats := s.Stats()
	if stats.Appended != 1 {
		t.Fatalf("persisted deliveries = %d, want 1 (first delivery must stay durable)", stats.Appended)
	}
	items, err := s.Read(context.Background(), "")
	if err != nil || len(items) != 1 || items[0].Receipt != "batch-1" {
		t.Fatalf("persisted items = %+v %v, want batch-1", items, err)
	}
}

func TestReceiverStartCloseLifecycleEdges(t *testing.T) {
	r := newEdgeReceiver(t, Config{Addr: "127.0.0.1:0"})
	if r.Addr() != "" {
		t.Fatalf("Addr before Start = %q, want empty", r.Addr())
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if r.Addr() == "" {
		t.Fatal("Addr after Start is empty")
	}
	if err := r.Start(ctx); err == nil {
		t.Fatal("second Start should fail")
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := r.Start(ctx); err == nil {
		t.Fatal("Start after Close should fail")
	}

	closedBeforeStart := newEdgeReceiver(t, Config{Addr: "127.0.0.1:0"})
	if err := closedBeforeStart.Close(context.Background()); err != nil {
		t.Fatalf("Close before Start: %v", err)
	}
	if err := closedBeforeStart.Start(ctx); err == nil {
		t.Fatal("Start after Close (before Start) should fail")
	}
}
