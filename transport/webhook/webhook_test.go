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

func newReceiver(t *testing.T, s *spool.Memory, verify func(*http.Request, []byte) error) *Receiver {
	t.Helper()
	r, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
		Spool:   s,
		Parse: func(_ *http.Request, body []byte) ([]transport.Delivery, error) {
			return []transport.Delivery{{
				Receipt: transport.Receipt(string(body)),
				Raw:     transport.RawEvent{Payload: body},
			}}, nil
		},
		Verify: verify,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

func post(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHandlerAppendAndDedup(t *testing.T) {
	s := spool.NewMemory()
	r := newReceiver(t, s, nil)
	h := r.Handler()

	if rec := post(t, h, "one"); rec.Code != http.StatusOK {
		t.Fatalf("first post = %d, want 200", rec.Code)
	}
	if rec := post(t, h, "one"); rec.Code != http.StatusOK {
		t.Fatalf("duplicate post = %d, want 200", rec.Code)
	}
	stats := s.Stats()
	if stats.Appended != 1 || stats.Deduped != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestHandlerErrors(t *testing.T) {
	s := spool.NewMemory()
	r := newReceiver(t, s, func(_ *http.Request, body []byte) error {
		if string(body) == "bad" {
			return errors.New("bad signature")
		}
		return nil
	})
	h := r.Handler()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", rec.Code)
	}

	if rec := post(t, h, "bad"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d, want 401", rec.Code)
	}

	r.cfg.Parse = func(*http.Request, []byte) ([]transport.Delivery, error) {
		return nil, errors.New("bad payload")
	}
	if rec := post(t, h, "x"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad payload = %d, want 400", rec.Code)
	}
}

func TestHandlerNotReady(t *testing.T) {
	s := spool.NewMemory()
	r := newReceiver(t, s, nil)
	r.cfg.Ready = func() bool { return false }
	if rec := post(t, r.Handler(), "x"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("not ready = %d, want 503", rec.Code)
	}
}

func TestStartAndClose(t *testing.T) {
	s := spool.NewMemory()
	r := newReceiver(t, s, nil)
	r.cfg.Addr = "127.0.0.1:0"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if r.Addr() == "" {
		t.Fatal("Addr is empty")
	}
	if err := r.Start(ctx); err == nil {
		t.Fatal("second Start should fail")
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

type failSpool struct{}

func (failSpool) Append(context.Context, transport.Delivery) (spool.Stored, error) {
	return spool.Stored{}, errors.New("spool down")
}
func (failSpool) Read(context.Context, transport.Pos) ([]transport.Delivery, error) { return nil, nil }
func (failSpool) Commit(context.Context, transport.Receipt) error                   { return nil }
func (failSpool) Replay(context.Context) (<-chan transport.Delivery, error)         { return nil, nil }
func (failSpool) Stats() spool.Stats                                                { return spool.Stats{} }

func TestHandlerAppendFailureReturns503(t *testing.T) {
	r, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
		Spool:   failSpool{},
		Parse: func(_ *http.Request, body []byte) ([]transport.Delivery, error) {
			return []transport.Delivery{{Receipt: transport.Receipt(string(body))}}, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if rec := post(t, r.Handler(), "x"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("append failure = %d, want 503", rec.Code)
	}
}

func TestHandlerDuplicateThreeTimes(t *testing.T) {
	s := spool.NewMemory()
	r := newReceiver(t, s, nil)
	h := r.Handler()
	for i := 0; i < 3; i++ {
		if rec := post(t, h, "same"); rec.Code != http.StatusOK {
			t.Fatalf("post %d = %d", i, rec.Code)
		}
	}
	stats := s.Stats()
	if stats.Appended != 1 || stats.Deduped != 2 {
		t.Fatalf("stats = %+v, want appended=1 deduped=2", stats)
	}
}
