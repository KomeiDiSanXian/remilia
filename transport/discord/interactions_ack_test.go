package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newInteractionTestAdapter(t *testing.T, cfg Config) (*Adapter, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	cfg.Account = identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"}
	cfg.Token = "tok"
	cfg.Mode = "interactions"
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.PublicKey = hex.EncodeToString(pub)
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Unix(1700000000, 0) }
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a, priv
}

func signedInteractionRequest(t *testing.T, priv ed25519.PrivateKey, body string) *http.Request {
	t.Helper()
	const ts = "1700000000"
	req := httptest.NewRequest(http.MethodPost, "/discord/interactions", strings.NewReader(body))
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(priv, []byte(ts+body))))
	req.Header.Set("X-Signature-Timestamp", ts)
	return req
}

func postSignedInteraction(t *testing.T, a *Adapter, priv ed25519.PrivateKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	a.handleInteraction(rec, signedInteractionRequest(t, priv, body))
	return rec
}

const interactionQueueTestBody = `{"id":"i1","type":2,"token":"itok","channel_id":"c1","guild_id":"g1","member":{"user":{"id":"u1","username":"alice"}},"data":{"id":"cmd","name":"ping","type":1}}`

// TestDiscordInteractionQueueFullReturns503 回归 #376：交互事件必须在返回
// HTTP 200 {"type":5} deferred ACK 之前成功入队；队列满或适配器关闭时返回
// 可重试的 503，绝不能 ACK 成功后静默丢弃事件。
func TestDiscordInteractionQueueFullReturns503(t *testing.T) {
	t.Run("QueueFull", func(t *testing.T) {
		a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 1})
		prefill := transport.Delivery{Receipt: "prefill"}
		a.events <- prefill

		rec := postSignedInteraction(t, a, priv, interactionQueueTestBody)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("queue full status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), `"type":5`) {
			t.Fatalf("queue full must not write deferred ACK: %s", rec.Body.String())
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("queue length = %d, want 1 (prefilled item untouched)", got)
		}
		if got := <-a.events; got.Receipt != "prefill" {
			t.Fatalf("queue head = %q, want prefill", got.Receipt)
		}
	})

	t.Run("ShutdownClosedQueue", func(t *testing.T) {
		a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 2})
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		rec := postSignedInteraction(t, a, priv, interactionQueueTestBody)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("closed adapter status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), `"type":5`) {
			t.Fatalf("closed adapter must not write deferred ACK: %s", rec.Body.String())
		}
		if got := len(a.events); got != 0 {
			t.Fatalf("closed adapter enqueued %d event(s)", got)
		}
	})

	t.Run("AcceptedBeforeAck", func(t *testing.T) {
		a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 2})
		rec := postSignedInteraction(t, a, priv, interactionQueueTestBody)
		if rec.Code != http.StatusOK {
			t.Fatalf("success status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != `{"type":5}` {
			t.Fatalf("success body = %q, want deferred ACK", got)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("queue length after ACK = %d, want 1 (event must be accepted before ACK)", got)
		}
		d := <-a.events
		ev, err := a.Decode(d)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if ev.Kind != event.KindInteraction || ev.NativeID != "i1" || ev.Chat.ID != "c1" || ev.Chat.ParentID != "g1" || ev.Sender.ID != "u1" {
			t.Fatalf("decoded interaction = %+v", ev)
		}
		if len(ev.Segments) != 1 || ev.Segments[0].Text != "/ping" {
			t.Fatalf("segments = %+v", ev.Segments)
		}
	})
}
