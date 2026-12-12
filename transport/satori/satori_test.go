package satori

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const sampleEvent = `{
  "sn": 11,
  "type": "message-created",
  "timestamp": 1700000000,
  "message": {
    "id": "m1",
    "content": "<at id=\"10001\"/> hello <img src=\"https://example.com/a.png\"/>",
    "channel": {"id": "c1", "type": 0, "name": "general"},
    "guild": {"id": "g1", "name": "guild"},
    "user": {"id": "u1", "name": "alice"}
  }
}`

func TestSatoriConnectDecodeSend(t *testing.T) {
	gotMethod := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/events", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var identify map[string]any
		_ = conn.ReadJSON(&identify)
		_ = conn.WriteJSON(map[string]any{"op": 4, "body": map[string]any{}})
		_ = conn.WriteJSON(map[string]any{"op": 0, "body": jsonx.RawMessage([]byte(sampleEvent))})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/v1/message.create", func(w http.ResponseWriter, r *http.Request) {
		gotMethod <- "message.create"
		_, _ = w.Write([]byte(`{"id":"m2"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: srv.URL,
		Token:     "tok",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())

	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}
	ev, err := a.Decode(items[0])
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Kind != event.KindGroupMessage || ev.Chat.ID != "c1" || ev.Chat.ParentID != "g1" || ev.Sender.ID != "u1" {
		t.Fatalf("event = %+v", ev)
	}
	if len(ev.Segments) != 3 || ev.Segments[0].Type != event.SegmentMention || ev.Segments[2].Type != event.SegmentImage {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	if err := a.Ack(ctx, items[0].Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if a.lastSN != 11 {
		t.Fatalf("lastSN = %d", a.lastSN)
	}

	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(ctx, raw)
	if err != nil || receipt != "m2" {
		t.Fatalf("Send = %q %v", receipt, err)
	}
	select {
	case method := <-gotMethod:
		if method != "message.create" {
			t.Fatalf("method = %q", method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive message.create")
	}
}

func TestSatoriEncodeContent(t *testing.T) {
	got := encodeContent([]event.Segment{
		{Type: event.SegmentText, Text: "a<b"},
		{Type: event.SegmentMention, UserID: "1"},
		{Type: event.SegmentReply, ReplyToID: "m0"},
	})
	for _, want := range []string{"a&lt;b", `<at id="1"/>`, `<quote id="m0"/>`} {
		if !strings.Contains(got, want) {
			t.Fatalf("content %q missing %q", got, want)
		}
	}
}
