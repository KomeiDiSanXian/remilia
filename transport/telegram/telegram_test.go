package telegram

import (
	"context"
	"errors"
	"fmt"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/ttlmap"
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
	// getUpdatesFailures 让前 N 次 getUpdates 返回 500，用于重试测试（#218）。
	getUpdatesFailures int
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
		if f.getUpdatesFailures > 0 {
			f.getUpdatesFailures--
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":500,"description":"Internal Server Error"}`))
			return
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
	case strings.HasSuffix(r.URL.Path, "/getFile"):
		_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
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

func TestDecodeAudioVideoAndReply(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	payload := []byte(`{"update_id":8,"message":{"message_id":43,"date":1700000000,"chat":{"id":-1001,"type":"supergroup"},"from":{"id":5,"first_name":"Alice"},"caption":"clip","reply_to_message":{"message_id":41},"audio":{"file_id":"au1","duration":3,"mime_type":"audio/mpeg"},"video":{"file_id":"vi1","width":640,"height":360,"duration":4,"mime_type":"video/mp4"}}}`)
	e, err := a.Decode(transport.Delivery{Receipt: "tg:8", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(e.Segments) != 4 || e.Segments[0].Type != event.SegmentReply || e.Segments[0].ReplyToID != "41" ||
		e.Segments[1].Text != "clip" || e.Segments[2].Type != event.SegmentAudio || e.Segments[3].Type != event.SegmentVideo {
		t.Fatalf("segments = %+v", e.Segments)
	}
}

func TestEncodeAudioVideoAndReply(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	for _, tc := range []struct {
		seg  event.Segment
		want string
		key  string
	}{
		{event.Segment{Type: event.SegmentAudio, URL: "https://example.com/a.mp3"}, "sendAudio", "audio"},
		{event.Segment{Type: event.SegmentVideo, URL: "https://example.com/a.mp4"}, "sendVideo", "video"},
		{event.Segment{Type: event.SegmentFile, URL: "https://example.com/a.zip"}, "sendDocument", "document"},
	} {
		cmd, err := a.Encode(effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "-1001", IsGroup: true},
			Message: effect.Message{Segments: []event.Segment{
				{Type: event.SegmentReply, ReplyToID: "41"},
				tc.seg,
			}},
		})
		if err != nil {
			t.Fatalf("Encode %s: %v", tc.want, err)
		}
		var call struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if call.Method != tc.want || call.Params[tc.key] != tc.seg.URL {
			t.Fatalf("%s: method=%s params=%+v", tc.want, call.Method, call.Params)
		}
		if call.Params["reply_to_message_id"] != float64(41) {
			t.Fatalf("%s reply = %+v", tc.want, call.Params["reply_to_message_id"])
		}
	}
}

func TestWebhookModeAuthAndDispatch(t *testing.T) {
	api := &fakeAPI{}
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	a, err := New(Config{
		Account:       identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:         "TOKEN",
		BaseURL:       srv.URL,
		Mode:          "webhook",
		ListenAddr:    "127.0.0.1:0",
		WebhookSecret: "s3cret",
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
	payload := `{"update_id":9,"message":{"message_id":44,"date":1700000000,"chat":{"id":1,"type":"private"},"from":{"id":2,"first_name":"Bob"},"text":"hi"}}`
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(payload))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing secret status = %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPost, url, strings.NewReader(payload))
	req.Header.Set("X-Telegram-Bot-Api-Secret-Token", "s3cret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}
	e, err := a.Decode(items[0])
	if err != nil || e.Kind != event.KindPrivateMessage || e.Chat.ID != "1" {
		t.Fatalf("event = %+v %v", e, err)
	}
}

func TestBotCommandSuffixAndMentionEntity(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	a.botUsername = "bot"
	a.botID = 1
	payload := []byte(`{"update_id":10,"message":{"message_id":45,"date":1700000000,"chat":{"id":-1001,"type":"supergroup"},"from":{"id":5,"first_name":"Alice"},"text":"/ping@bot now","entities":[{"type":"mention","offset":5,"length":4}]}}`)
	e, err := a.Decode(transport.Delivery{Receipt: "tg:10", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(e.Segments) != 1 || e.Segments[0].Text != "/ping now" {
		t.Fatalf("segments = %+v", e.Segments)
	}
	if !e.Caps.DirectedAtBot || len(e.Caps.Mentions) != 1 || !e.Caps.Mentions[0].IsSelf {
		t.Fatalf("caps = %+v", e.Caps)
	}
}

func TestEncodeButtonsEmbedsAndCallback(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	a.putTicket("cb-receipt", "cb-1")
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "cb-receipt",
		Chat:    event.Chat{ID: "1", IsDM: true},
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}},
			Embeds:   []effect.Embed{{Title: "T", Description: "D"}},
			Buttons: []effect.Button{
				{ID: "b1", Label: "one"},
				{ID: "b2", Label: "two", Row: 1},
				{Label: "link", URL: "https://example.com", Row: 1},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if call.Method != "sendMessage" || call.Params["callback_query_id"] != "cb-1" {
		t.Fatalf("call = %+v", call)
	}
	if !strings.Contains(call.Params["text"].(string), "T") || !strings.Contains(call.Params["text"].(string), "D") {
		t.Fatalf("text = %v", call.Params["text"])
	}
	markup, ok := call.Params["reply_markup"].(map[string]any)
	if !ok {
		t.Fatalf("markup = %+v", call.Params["reply_markup"])
	}
	rows, _ := markup["inline_keyboard"].([]any)
	if len(rows) != 2 || len(rows[0].([]any)) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	first := rows[0].([]any)[0].(map[string]any)
	secondRow := rows[1].([]any)
	if first["callback_data"] != "b1" || secondRow[1].(map[string]any)["url"] != "https://example.com" {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestResolveMedia(t *testing.T) {
	api := &fakeAPI{}
	a, srv := newAdapter(t, api)
	url, err := a.ResolveMedia(context.Background(), "f1")
	if err != nil {
		t.Fatalf("ResolveMedia: %v", err)
	}
	want := srv.URL + "/file/botTOKEN/photos/a.jpg"
	if url != want {
		t.Fatalf("url = %q want %q", url, want)
	}
}

func TestUserInfoAvatarAndTyping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"type":"private","username":"alice","photo":{"big_file_id":"p1"}}}`))
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:   "TOKEN", BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	profile, err := a.GetUserInfo(context.Background(), "1")
	if err != nil || profile.DisplayName != "alice" {
		t.Fatalf("profile = %+v %v", profile, err)
	}
	url, err := a.GetUserAvatarURL(context.Background(), "1")
	if err != nil || url != srv.URL+"/file/botTOKEN/photos/a.jpg" {
		t.Fatalf("avatar = %q %v", url, err)
	}
	if err := a.SendTyping(context.Background(), "1"); err != nil {
		t.Fatalf("SendTyping: %v", err)
	}
}

// TestPollingRetriesTransientGetUpdatesError 对应 #218：getUpdates 偶发 5xx 后
// Recv 必须在内部按退避重试并继续返回更新，而不是让轮询永久停止。
func TestPollingRetriesTransientGetUpdatesError(t *testing.T) {
	api := &fakeAPI{
		getUpdatesFailures: 1,
		updates: []map[string]any{
			{"update_id": 21, "message": map[string]any{"message_id": 1, "date": 1, "chat": map[string]any{"id": 1, "type": "private"}, "from": map[string]any{"id": 2}, "text": "after retry"}},
		},
	}
	a, _ := newAdapter(t, api)
	a.retryBase = time.Millisecond
	a.retryMax = 5 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	items, err := a.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if len(items) != 1 || items[0].Receipt != "tg:21" {
		t.Fatalf("items = %+v", items)
	}
	api.mu.Lock()
	remaining := api.getUpdatesFailures
	api.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("getUpdatesFailures = %d, want 0 (retry did not happen)", remaining)
	}
	if err := a.LastError(); err != nil {
		t.Fatalf("LastError after successful retry = %v", err)
	}
}

// TestEncodeKickUsesTemporaryBan 对应 #220：kick 必须编码为带 until_date 的
// 临时封禁，否则 Telegram 会把被踢用户永久封禁。
func TestEncodeKickUsesTemporaryBan(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	cases := []struct {
		name     string
		duration time.Duration
		min, max time.Duration
	}{
		{name: "default", min: 55 * time.Second, max: 65 * time.Second},
		{name: "explicit duration", duration: 2 * time.Minute, min: 115 * time.Second, max: 125 * time.Second},
	}
	for _, tc := range cases {
		before := time.Now()
		cmd, err := a.Encode(effect.Effect{
			Action:  effect.ActionKick,
			Chat:    event.Chat{ID: "-1001", IsGroup: true},
			Target:  "42",
			Message: effect.Message{Duration: tc.duration},
		})
		if err != nil {
			t.Fatalf("%s: Encode: %v", tc.name, err)
		}
		var call struct {
			Method string `json:"method"`
			Params struct {
				UserID    string `json:"user_id"`
				UntilDate int64  `json:"until_date"`
			} `json:"params"`
		}
		if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
			t.Fatalf("%s: decode: %v", tc.name, err)
		}
		if call.Method != "banChatMember" || call.Params.UserID != "42" {
			t.Fatalf("%s: call = %+v", tc.name, call)
		}
		until := time.Unix(call.Params.UntilDate, 0)
		if until.Before(before.Add(tc.min)) || until.After(time.Now().Add(tc.max)) {
			t.Fatalf("%s: until_date = %s, want within [%s, %s]", tc.name, until, before.Add(tc.min), time.Now().Add(tc.max))
		}
	}
}

// TestEncodeKickBanPermanent 对应 #169：--ban 请求封禁时不能写 until_date，
// 否则 Telegram 会把永久封禁降级成临时封禁。
func TestEncodeKickBanPermanent(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionKick,
		Chat:    event.Chat{ID: "-1001", IsGroup: true},
		Target:  "42",
		Message: effect.Message{Ban: true},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if call.Method != "banChatMember" || call.Params["user_id"] != "42" {
		t.Fatalf("call = %+v", call)
	}
	if _, ok := call.Params["until_date"]; ok {
		t.Fatalf("permanent ban must not set until_date: %+v", call.Params)
	}
}

// TestCallbackTicketsArePruned 回归 #275：callback_query 票据必须有 TTL 与容量上限，
// 否则内联键盘长期使用会让 tickets map 无界增长。用假时钟验证过期与淘汰。
func TestCallbackTicketsArePruned(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	now := time.Unix(1700000000, 0)
	a.tickets = ttlmap.New(time.Minute, 8, func() time.Time { return now })

	for i := 0; i < 5; i++ {
		a.putTicket(fmt.Sprintf("tg:%d", i), fmt.Sprintf("cb%d", i))
	}
	if got := a.ticket("tg:3"); got != "cb3" {
		t.Fatalf("ticket(tg:3) = %q, want cb3", got)
	}
	if got := a.tickets.Len(); got != 5 {
		t.Fatalf("tickets = %d, want 5", got)
	}

	now = now.Add(2 * time.Minute)
	if got := a.ticket("tg:3"); got != "" {
		t.Fatalf("expired ticket = %q, want empty", got)
	}

	// 持续写入不得超过容量上限。
	for i := 0; i < 32; i++ {
		a.putTicket(fmt.Sprintf("tg:bulk:%d", i), "cb")
	}
	if got := a.tickets.Len(); got > 8 {
		t.Fatalf("tickets = %d, want <= 8", got)
	}
}
