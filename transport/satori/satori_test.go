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
	"github.com/KomeiDiSanXian/remilia/v2/transport"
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

// TestParseContentFormattingAndLinks 回归 #212：Satori 内容中的成对格式标签、
// 结束标签和 <a> 内层文本都必须正确消费，不能把标记泄漏到正文。
func TestParseContentFormattingAndLinks(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bold", "hello <b>bold</b> world", "hello bold world"},
		{"italic", "<i>italic</i>", "italic"},
		{"code", "<code>x</code>", "x"},
		{"link-inner-text", `<a href="https://e.com">link</a>`, "link"},
		{"link-self-closing", `<a href="https://e.com"/>`, "https://e.com"},
		{"link-nested-format", `<a href="u"><b>link</b></a>`, "link"},
		{"mixed", `<b>bold</b> <i>it</i> <code>c</code> <a href="u">l</a>`, "bold it c l"},
		{"paragraph-and-break", `<p>one</p><br/><p>two</p>`, "one\ntwo"},
		{"command-in-markup", "<b>/ping</b>", "/ping"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			segments := parseContent(tc.in)
			var text strings.Builder
			for _, seg := range segments {
				if seg.Type == event.SegmentText {
					text.WriteString(seg.Text)
				}
			}
			got := text.String()
			if got != tc.want {
				t.Fatalf("parseContent(%q) = %q, want %q (segments %+v)", tc.in, got, tc.want, segments)
			}
			if strings.ContainsAny(got, "<>") {
				t.Fatalf("parseContent(%q) leaked markup: %q", tc.in, got)
			}
		})
	}

	// 格式化标签内部的 mention 仍需保留为独立段。
	segments := parseContent(`<b>hi</b> <at id="10001"/>`)
	if len(segments) != 3 ||
		segments[0].Type != event.SegmentText || segments[0].Text != "hi" ||
		segments[1].Type != event.SegmentText || segments[1].Text != " " ||
		segments[2].Type != event.SegmentMention || segments[2].UserID != "10001" {
		t.Fatalf("segments = %+v", segments)
	}
}

func TestWebhookModeAuthAndDispatch(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"m2"}`))
	}))
	defer api.Close()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL:  api.URL,
		Token:      "tok",
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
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
	url := "http://" + a.Addr() + a.cfg.Path
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(sampleEvent))
	req.Header.Set("Satori-Opcode", "0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPost, url, strings.NewReader(sampleEvent))
	req.Header.Set("Satori-Opcode", "0")
	req.Header.Set("Authorization", "Bearer tok")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 || items[0].Receipt != "satori:11" {
		t.Fatalf("Recv = %+v %v", items, err)
	}
	ev, err := a.Decode(items[0])
	if err != nil || ev.Chat.ID != "c1" || ev.Sender.ID != "u1" {
		t.Fatalf("event = %+v %v", ev, err)
	}
}

func TestMentionAllFaceRoundTrip(t *testing.T) {
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ev, err := a.Decode(transport.Delivery{Raw: transport.RawEvent{Payload: []byte(`{"sn":1,"type":"message-created","message":{"id":"m","content":"<at type=\"all\"/> <emoji id=\"178\"/>","channel":{"id":"c1","type":0}}}`)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(ev.Segments) < 3 {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	mentionAll, face := false, false
	for _, seg := range ev.Segments {
		if seg.Type == event.SegmentMentionAll {
			mentionAll = true
		}
		if seg.Type == event.SegmentFace && seg.FaceID == "178" {
			face = true
		}
	}
	if !mentionAll || !face {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1"},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentMentionAll},
			{Type: event.SegmentFace, FaceID: "178"},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Params struct {
			Content string `json:"content"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(call.Params.Content, `<at type="all"/>`) || !strings.Contains(call.Params.Content, `<emoji id="178"/>`) {
		t.Fatalf("content = %q", call.Params.Content)
	}
}

func TestUploadMedia(t *testing.T) {
	var gotName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
		}
		f, h, err := r.FormFile("file")
		if err != nil {
			t.Errorf("FormFile: %v", err)
		} else {
			_ = f.Close()
			gotName = h.Filename
		}
		_, _ = w.Write([]byte(`{"file":"https://cdn.example.com/x"}`))
	}))
	defer srv.Close()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: srv.URL,
		Token:     "tok",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	url, err := a.UploadMedia(context.Background(), transport.Media{Data: []byte("abc"), Name: "a.txt"})
	if err != nil || url != "https://cdn.example.com/x" || gotName != "a.txt" {
		t.Fatalf("UploadMedia = %q %v name=%q", url, err, gotName)
	}
}

func TestEncodeButtonsAndEmbeds(t *testing.T) {
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "c1"},
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}},
			Embeds:   []effect.Embed{{Title: "T", Description: "D"}},
			Buttons: []effect.Button{
				{ID: "b1", Label: "one"},
				{Label: "link", URL: "https://example.com", Style: effect.ButtonLink},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Params struct {
			Content string `json:"content"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode: %v", err)
	}
	content := call.Params.Content
	if !strings.Contains(content, "<b>T</b>") || !strings.Contains(content, `<button type="action" id="b1">one</button>`) || !strings.Contains(content, `<button type="link" href="https://example.com">link</button>`) {
		t.Fatalf("content = %q", content)
	}
}

func TestSatoriManagement(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		switch r.URL.Path {
		case "/v1/guild.get":
			_, _ = w.Write([]byte(`{"id":"g1","name":"G"}`))
		case "/v1/guild.member.list":
			_, _ = w.Write([]byte(`{"data":[{"user":{"id":"u1","name":"alice"},"nick":"A"}]}`))
		case "/v1/user.get":
			_, _ = w.Write([]byte(`{"id":"u1","name":"alice"}`))
		case "/v1/message.list":
			_, _ = w.Write([]byte(`{"data":[{"id":"m1","content":"hi","channel":{"id":"c1","type":0}}]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	gi, err := a.GetGroupInfo(ctx, "g1")
	if err != nil || gi.Name != "G" {
		t.Fatalf("group = %+v %v", gi, err)
	}
	members, err := a.GetGroupMemberList(ctx, "g1")
	if err != nil || len(members) != 1 || members[0].DisplayName != "A" {
		t.Fatalf("members = %+v %v", members, err)
	}
	up, err := a.GetUserInfo(ctx, "u1")
	if err != nil || up.DisplayName != "alice" {
		t.Fatalf("user = %+v %v", up, err)
	}
	history, err := a.GetHistory(ctx, "c1", "", 10)
	if err != nil || len(history) != 1 || history[0].Segments[0].Text != "hi" {
		t.Fatalf("history = %+v %v", history, err)
	}
	if err := a.NotifyGroup(ctx, "c1", effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if len(calls) < 5 {
		t.Fatalf("calls = %+v", calls)
	}
}
