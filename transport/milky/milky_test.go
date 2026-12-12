package milky

import (
	"context"
	"io"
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

const messageEnvelope = `{
  "event_type":"message_receive",
  "time":1700000000,
  "data":{
    "message_scene":"group",
    "peer_id":20002,
    "message_seq":42,
    "sender_id":30003,
    "time":1700000000,
    "segments":[
      {"type":"text","data":{"text":"hello "}},
      {"type":"mention","data":{"user_id":10001}},
      {"type":"image","data":{"resource_id":"img-1"}}
    ],
    "group":{"group_name":"g"},
    "group_member":{"nickname":"alice","card":"alice-card","role":"admin"}
  }
}`

func TestMilkyDecodeAndSend(t *testing.T) {
	gotMethod := make(chan string, 1)
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(messageEnvelope))
		<-r.Context().Done()
	})
	mux.HandleFunc("/api/get_login_info", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":10001}}`))
	})
	mux.HandleFunc("/api/send_group_message", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		gotMethod <- "send_group_message"
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"message_seq":55}}`))
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "10001"},
		BaseURL: srv.URL,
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
	if ev.Kind != event.KindGroupMessage || ev.Chat.ID != "20002" || ev.Sender.ID != "30003" {
		t.Fatalf("event = %+v", ev)
	}
	if len(ev.Segments) != 3 || ev.Segments[2].Type != event.SegmentImage {
		t.Fatalf("segments = %+v", ev.Segments)
	}

	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(ctx, raw)
	if err != nil || receipt != "55" {
		t.Fatalf("Send = %q %v", receipt, err)
	}
	select {
	case method := <-gotMethod:
		if method != "send_group_message" {
			t.Fatalf("method = %q", method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive send")
	}
}

func TestMilkyURLDerivation(t *testing.T) {
	a, err := New(Config{Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"}, BaseURL: "https://example.com/", AccessToken: "tok"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := a.wsURL(); got != "wss://example.com/event?access_token=tok" {
		t.Fatalf("wsURL = %q", got)
	}
	if !strings.HasPrefix(a.wsURL(), "wss://") {
		t.Fatal("expected wss")
	}
}
