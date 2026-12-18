package webhook

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func FuzzWebhookBodyHandling(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"events":[1,2]}`),
		[]byte(`{"events":[]}`),
		[]byte(`null`),
		[]byte(`{}`),
		[]byte(`not json`),
		[]byte(``),
		[]byte("\x00\xff{\"events\":[true,null,\"x\"]}"),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 8<<10 {
			return
		}
		store := spool.NewMemory()
		parseCalls := 0
		r, err := New(Config{
			Account:      identity.AccountRef{Tenant: "t", Platform: "webhook", Account: "1"},
			Spool:        store,
			MaxBodyBytes: 1024,
			Path:         "/hook",
			Parse: func(_ *http.Request, body []byte) ([]transport.Delivery, error) {
				parseCalls++
				var raw jsonx.RawMessage
				if err := jsonx.Unmarshal(body, &raw); err != nil || !raw.IsValid() {
					return nil, errors.New("bad json")
				}
				sum := sha256.Sum256(append([]byte("receipt:"), body...))
				return []transport.Delivery{{
					Receipt: transport.Receipt(hex.EncodeToString(sum[:16])),
					Raw:     transport.RawEvent{Payload: append([]byte(nil), body...)},
				}}, nil
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/hook", bytes.NewReader(data))
		rec := httptest.NewRecorder()
		r.Handler().ServeHTTP(rec, req)
		status := rec.Code
		if len(data) > 1024 {
			if status != http.StatusRequestEntityTooLarge {
				t.Fatalf("oversized body status = %d, want 413 (body=%d)", status, len(data))
			}
			if parseCalls != 0 {
				t.Fatalf("Parse called %d times for oversized body", parseCalls)
			}
			return
		}
		if status != http.StatusOK && status != http.StatusBadRequest {
			t.Fatalf("unexpected status %d for body %q", status, data)
		}
		if status == http.StatusBadRequest && parseCalls == 0 {
			// JSON decode failed before invoking Parse? Parse is only skipped for
			// method/ready/oversize; oversized was handled above.
			t.Fatalf("400 response without Parse invocation for body %q", data)
		}
		if status == http.StatusOK && parseCalls != 1 {
			t.Fatalf("Parse called %d times on success", parseCalls)
		}
		read, err := store.Read(t.Context(), "")
		if err != nil {
			t.Fatalf("spool Read: %v", err)
		}
		if status == http.StatusOK && len(read) != 1 {
			t.Fatalf("spool entries = %d, want 1", len(read))
		}
		if status == http.StatusBadRequest && len(read) != 0 {
			t.Fatalf("spool entries = %d on rejected request, want 0", len(read))
		}
		if status == http.StatusOK && !bytes.Equal(read[0].Raw.Payload, data) {
			t.Fatalf("stored payload mismatch: got %q want %q", read[0].Raw.Payload, data)
		}
	})
}
