package telegram

import (
	"context"
	"errors"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type fakeAPI struct {
	mu        sync.Mutex
	offset    int64
	updates   []map[string]any
	method    string
	params    map[string]any
	rateLimit bool
}

func (f *fakeAPI) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = jsonx.Unmarshal(raw, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/getMe"):
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
	case strings.HasSuffix(r.URL.Path, "/getUpdates"):
		if v, ok := body["offset"].(float64); ok {
			f.offset = int64(v)
		}
		result, _ := jsonx.Marshal(f.updates)
		_, _ = w.Write([]byte(`{"ok":true,"result":` + string(result) + `}`))
	case strings.HasSuffix(r.URL.Path, "/sendMessage"):
		if f.rateLimit {
			f.rateLimit = false
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":2}}`))
			return
		}
		f.method = "sendMessage"
		f.params = body
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99}}`))
	case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
		f.method = "deleteMessage"
		f.params = body
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	default:
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}
}

func newAdapter(t *testing.T, api *fakeAPI) (*Adapter, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	a, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:       "TOKEN",
		BaseURL:     srv.URL,
		PollTimeout: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(srv.Close)
	return a, srv
}

func TestDecodeGroupMessageWithPhoto(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	payload := []byte(`{"update_id":7,"message":{"message_id":42,"date":1700000000,"chat":{"id":-1001,"type":"supergroup","title":"g"},"from":{"id":5,"first_name":"Alice","username":"alice"},"text":"hi","photo":[{"file_id":"small"},{"file_id":"big"}]}}`)
	e, err := a.Decode(transport.Delivery{Receipt: "tg:7", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if e.Kind != event.KindGroupMessage || e.Chat.ID != "-1001" || e.Sender.DisplayName != "alice" {
		t.Fatalf("event = %+v", e)
	}
	if len(e.Segments) != 2 || e.Segments[0].Text != "hi" || e.Segments[1].Type != event.SegmentImage {
		t.Fatalf("segments = %+v", e.Segments)
	}
}

func TestDecodeEditedAndCallback(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	edited := []byte(`{"update_id":8,"edited_message":{"message_id":43,"date":1700000001,"chat":{"id":7,"type":"private"},"from":{"id":5},"text":"new"}}`)
	e, err := a.Decode(transport.Delivery{Receipt: "tg:8", Raw: transport.RawEvent{Payload: edited}})
	if err != nil || e.Kind != event.KindMessageUpdate || !e.Caps.Edited {
		t.Fatalf("edited = %+v %v", e, err)
	}
	cb := []byte(`{"update_id":9,"callback_query":{"id":"cb","from":{"id":5},"message":{"message_id":44,"chat":{"id":7,"type":"private"}},"data":"yes"}}`)
	e, err = a.Decode(transport.Delivery{Receipt: "tg:9", Raw: transport.RawEvent{Payload: cb}})
	if err != nil || e.Kind != event.KindInteraction || len(e.Segments) != 1 || e.Segments[0].Text != "yes" {
		t.Fatalf("callback = %+v %v", e, err)
	}
}

func TestEncodeActionsAndSend(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "-1001", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "hello"},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(context.Background(), raw)
	if err != nil || receipt != "99" {
		t.Fatalf("Send = %q %v", receipt, err)
	}
	if api.method != "sendMessage" || api.params["text"] != "hello" {
		t.Fatalf("params = %+v", api.params)
	}

	raw, err = a.Encode(effect.Effect{
		Action:  effect.ActionDelete,
		Chat:    event.Chat{ID: "-1001"},
		Message: effect.Message{MessageID: "42"},
	})
	if err != nil {
		t.Fatalf("Encode delete: %v", err)
	}
	if _, err := a.Send(context.Background(), raw); err != nil {
		t.Fatalf("Send delete: %v", err)
	}
	if api.method != "deleteMessage" || api.params["message_id"] != "42" {
		t.Fatalf("delete params = %+v", api.params)
	}
}

func TestPollingOffsetAdvancesOnlyAfterAck(t *testing.T) {
	api := &fakeAPI{updates: []map[string]any{
		{"update_id": 11, "message": map[string]any{"message_id": 1, "date": 1, "chat": map[string]any{"id": 1, "type": "private"}, "from": map[string]any{"id": 2}, "text": "x"}},
	}}
	a, _ := newAdapter(t, api)
	ctx := context.Background()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}
	if items[0].Receipt != "tg:11" {
		t.Fatalf("receipt = %q", items[0].Receipt)
	}
	if _, err := a.Recv(ctx); err != nil {
		t.Fatalf("Recv2: %v", err)
	}
	if api.offset != 1 {
		t.Fatalf("offset before ack = %d", api.offset)
	}
	if err := a.Ack(ctx, items[0].Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if _, err := a.Recv(ctx); err != nil {
		t.Fatalf("Recv3: %v", err)
	}
	if api.offset != 12 {
		t.Fatalf("offset after ack = %d", api.offset)
	}
}

func TestRateLimitedResponse(t *testing.T) {
	api := &fakeAPI{rateLimit: true}
	a, _ := newAdapter(t, api)
	raw, _ := a.Encode(effect.Effect{Action: effect.ActionSend, Chat: event.Chat{ID: "1"}, Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}}})
	_, err := a.Send(context.Background(), raw)
	var limited *transport.RateLimitedError
	if !errors.As(err, &limited) || limited.After != 2*time.Second {
		t.Fatalf("err = %v", err)
	}
}

func TestSendLocalPhotoMultipart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.png")
	if err := os.WriteFile(path, []byte("png-data"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	var gotField bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendPhotoFile") {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("multipart: %v", err)
		}
		if _, _, err := r.FormFile("photo"); err == nil {
			gotField = true
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":77}}`))
	}))
	defer srv.Close()
	a, err := New(Config{Account: identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"}, Token: "TOKEN", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "1"},
		Message: effect.Message{Segments: []event.Segment{{
			Type:  event.SegmentImage,
			Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))},
		}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(context.Background(), raw)
	if err != nil || receipt != "77" {
		t.Fatalf("Send = %q %v", receipt, err)
	}
	if !gotField {
		t.Fatal("photo field missing")
	}
}
