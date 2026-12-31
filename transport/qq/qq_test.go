package qq

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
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

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func testKey(secret string) ed25519.PrivateKey {
	seed := []byte(secret)
	for len(seed) < ed25519.SeedSize {
		seed = append(seed, seed...)
	}
	return ed25519.NewKeyFromSeed(seed[:ed25519.SeedSize])
}

type fakeQQ struct {
	mu     sync.Mutex
	token  int
	send   map[string]any
	auth   string
	status int
}

func (f *fakeQQ) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
		f.token++
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
	case strings.HasPrefix(r.URL.Path, "/v2/groups/"):
		raw, _ := io.ReadAll(r.Body)
		_ = jsonx.Unmarshal(raw, &f.send)
		f.auth = r.Header.Get("Authorization")
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(`{"code":1,"message":"err"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"sent-1"}`))
	default:
		_, _ = w.Write([]byte(`{"id":"ok"}`))
	}
}

func newAdapter(t *testing.T, fake *fakeQQ) (*Adapter, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
		Now:        func() time.Time { return time.Unix(1700000000, 0) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(srv.Close)
	return a, srv
}

func signedRequest(t *testing.T, url string, body []byte, ts string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	sig := ed25519.Sign(testKey("secret"), append([]byte(ts), body...))
	req.Header.Set(headerSignature, hex.EncodeToString(sig))
	req.Header.Set(headerTimestamp, ts)
	return req
}

func TestWebhookValidationAndDispatch(t *testing.T) {
	fake := &fakeQQ{}
	a, _ := newAdapter(t, fake)
	ctx := t.Context()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())
	base := "http://" + a.Addr() + a.cfg.Path
	ts := "1700000000"

	// op=13 validation
	body := []byte(`{"op":13,"d":{"plain_token":"plain","event_ts":"1700000001"}}`)
	req := signedRequest(t, base, body, ts)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("validation: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var vr struct {
		PlainToken string `json:"plain_token"`
		Signature  string `json:"signature"`
	}
	if err := jsonx.Unmarshal(raw, &vr); err != nil || vr.PlainToken != "plain" {
		t.Fatalf("validation response = %s %v", raw, err)
	}
	sig, _ := hex.DecodeString(vr.Signature)
	if !ed25519.Verify(testKey("secret").Public().(ed25519.PublicKey), []byte("1700000001plain"), sig) {
		t.Fatal("validation signature mismatch")
	}

	// op=0 dispatch
	dispatch := []byte(`{"op":0,"t":"GROUP_AT_MESSAGE_CREATE","id":"evt-1","d":{"id":"msg-1","content":"<@!bot> /ping","timestamp":"2023-11-15T06:13:20Z","group_openid":"g1","author":{"member_openid":"u1","member_nickname":"alice","member_role":"admin"}}}`)
	req = signedRequest(t, base, dispatch, ts)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dispatch status = %d", resp.StatusCode)
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}
	ev, err := a.Decode(items[0])
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Kind != event.KindGroupMessage || ev.Chat.ID != "g1" || ev.Sender.ID != "u1" || ev.Sender.GroupRole != event.GroupRoleAdmin {
		t.Fatalf("event = %+v", ev)
	}
	// #268：@ 机器人从正文拆成 mention 段，文本段不再包含 <@...>。
	if len(ev.Segments) != 2 || ev.Segments[0].Type != event.SegmentMention || ev.Segments[0].UserID != "bot" || ev.Segments[1].Text != "/ping" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	if event.Content(ev) != "/ping" {
		t.Fatalf("content = %q", event.Content(ev))
	}

	raw2, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: string(items[0].Receipt),
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(ctx, raw2)
	if err != nil || receipt != "sent-1" {
		t.Fatalf("Send = %q %v", receipt, err)
	}
	fake.mu.Lock()
	send := fake.send
	auth := fake.auth
	fake.mu.Unlock()
	if send["msg_id"] != "msg-1" || send["content"] != "pong" {
		t.Fatalf("send body = %+v", send)
	}
	if auth != "QQBot tok" {
		t.Fatalf("auth = %q", auth)
	}
	if _, ok := send["msg_seq"]; !ok {
		t.Fatalf("missing msg_seq: %+v", send)
	}
}

func TestEncodeWithoutTicketExpires(t *testing.T) {
	fake := &fakeQQ{}
	a, _ := newAdapter(t, fake)
	_, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "missing",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}},
	})
	if err != effect.ErrReplyWindowExpired {
		t.Fatalf("err = %v", err)
	}
}

func TestSendErrorAndTokenRefresh(t *testing.T) {
	fake := &fakeQQ{status: http.StatusUnauthorized}
	a, _ := newAdapter(t, fake)
	raw, _ := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "missing",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}},
	})
	_ = raw
	a.putTicket("r", "m1", "", time.Minute)
	raw, _ = a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}},
	})
	if _, err := a.Send(context.Background(), raw); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("err = %v", err)
	}
	// 第二次会重新取 token。
	a.putTicket("r2", "m2", "", time.Minute)
	raw, _ = a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r2",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "x"}}},
	})
	_, _ = a.Send(context.Background(), raw)
	fake.mu.Lock()
	tokens := fake.token
	fake.mu.Unlock()
	if tokens < 2 {
		t.Fatalf("token requests = %d", tokens)
	}
}

func TestChunkedUploadForLargeFile(t *testing.T) {
	var (
		mu        sync.Mutex
		prepared  map[string]any
		mergeBody map[string]any
		finishes  []map[string]any
		putSizes  []int
		srv       *httptest.Server
	)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		case strings.HasSuffix(r.URL.Path, "/upload_prepare"):
			raw, _ := io.ReadAll(r.Body)
			_ = jsonx.Unmarshal(raw, &prepared)
			_, _ = w.Write([]byte(`{"upload_id":"up-1","block_size":3145728,"parts":[{"index":1,"presigned_url":"` + srv.URL + `/oss/1"},{"index":2,"presigned_url":"` + srv.URL + `/oss/2"}]}`))
		case strings.HasPrefix(r.URL.Path, "/oss/"):
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			putSizes = append(putSizes, len(raw))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/upload_part_finish"):
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = jsonx.Unmarshal(raw, &body)
			mu.Lock()
			finishes = append(finishes, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/files"):
			raw, _ := io.ReadAll(r.Body)
			_ = jsonx.Unmarshal(raw, &mergeBody)
			_, _ = w.Write([]byte(`{"file_info":"fi-chunk"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"id":"m-2"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:   "app", AppSecret: "secret", BaseURL: srv.URL, TokenURL: srv.URL + "/app/getAppAccessToken", ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	path := filepath.Join(t.TempDir(), "big.bin")
	data := bytes.Repeat([]byte("x"), 5<<20+1)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	a.putTicket("r", "mid-2", "", time.Minute)
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentFile, Name: "big.bin", Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))}},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := a.Send(context.Background(), raw); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if prepared["file_size"] != "5242881" || prepared["file_name"] != "big.bin" {
		t.Fatalf("prepare = %+v", prepared)
	}
	if mergeBody["upload_id"] != "up-1" || mergeBody["file_type"] != float64(4) {
		t.Fatalf("merge = %+v", mergeBody)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(putSizes) != 2 || putSizes[0] != 3145728 || putSizes[1] != 2097153 {
		t.Fatalf("put sizes = %+v", putSizes)
	}
	if len(finishes) != 2 || finishes[0]["part_index"] != float64(1) || finishes[1]["part_index"] != float64(2) {
		t.Fatalf("finishes = %+v", finishes)
	}
}

func TestSendMediaUpload(t *testing.T) {
	var uploadBody, msgBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		case strings.HasSuffix(r.URL.Path, "/files"):
			raw, _ := io.ReadAll(r.Body)
			_ = jsonx.Unmarshal(raw, &uploadBody)
			_, _ = w.Write([]byte(`{"file_info":"fi-1"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			raw, _ := io.ReadAll(r.Body)
			_ = jsonx.Unmarshal(raw, &msgBody)
			_, _ = w.Write([]byte(`{"id":"m-1"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:   "app", AppSecret: "secret", BaseURL: srv.URL, TokenURL: srv.URL + "/app/getAppAccessToken", ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.putTicket("r", "mid-1", "", time.Minute)
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "hi"},
			{Type: event.SegmentImage, URL: "https://example.com/a.png"},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := a.Send(context.Background(), raw); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if uploadBody["file_type"] != float64(1) || uploadBody["url"] != "https://example.com/a.png" {
		t.Fatalf("upload = %+v", uploadBody)
	}
	if msgBody["msg_type"] != float64(7) || msgBody["msg_id"] != "mid-1" {
		t.Fatalf("message = %+v", msgBody)
	}
	media, _ := msgBody["media"].(map[string]any)
	if media["file_info"] != "fi-1" {
		t.Fatalf("media = %+v", msgBody)
	}
}

func TestWebSocketGateway(t *testing.T) {
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/app/getAppAccessToken", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
	})
	mux.HandleFunc("/gateway", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"url":"ws` + srv.URL[len("http"):] + `/ws"}`))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(v any) {
			raw, _ := jsonx.Marshal(v)
			_ = conn.WriteMessage(websocket.TextMessage, raw)
		}
		write(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 30000}})
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "s"}})
		write(map[string]any{"op": 0, "s": 2, "t": "GROUP_AT_MESSAGE_CREATE", "d": map[string]any{
			"id": "msg-1", "content": "<@!bot> /ping", "timestamp": "2023-11-15T06:13:20Z",
			"group_openid": "g1", "author": map[string]any{"member_openid": "u1", "member_nickname": "alice"},
		}})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:   "app", AppSecret: "secret", Mode: "ws",
		BaseURL: srv.URL, TokenURL: srv.URL + "/app/getAppAccessToken",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())
	// #267：会话建立成功后 gateway 健康信号必须为 true 且错误清空。
	if !a.GatewayHealthy() {
		t.Fatal("GatewayHealthy = false after successful WS connect")
	}
	if err := a.LastGatewayError(); err != nil {
		t.Fatalf("LastGatewayError after successful connect = %v", err)
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}
	ev, err := a.Decode(items[0])
	if err != nil || ev.Chat.ID != "g1" || ev.Sender.ID != "u1" {
		t.Fatalf("event = %+v %v", ev, err)
	}
}

func TestEncodeKeyboardAndEmbeds(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	a.putTicket("r", "m1", "", time.Minute)
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}},
			Embeds:   []effect.Embed{{Title: "T", Description: "D"}},
			Buttons: []effect.Button{
				{ID: "b1", Label: "one", Style: effect.ButtonPrimary},
				{ID: "b2", Label: "two", Style: effect.ButtonLink, URL: "https://example.com"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// #876：带按钮的纯文本消息升级为 Markdown（msg_type=2 + markdown.content
	// + keyboard），不再发送平台会忽略按钮的 msg_type=0+keyboard。
	md, ok := call.Params["markdown"].(map[string]any)
	if !ok || !strings.Contains(md["content"].(string), "T") {
		t.Fatalf("markdown = %+v", call.Params["markdown"])
	}
	if call.Params["msg_type"] != float64(2) {
		t.Fatalf("msg_type = %v, want 2 (markdown)", call.Params["msg_type"])
	}
	if _, ok := call.Params["content"]; ok {
		t.Fatalf("markdown message must not carry plain content: %+v", call.Params)
	}
	kb, ok := call.Params["keyboard"].(map[string]any)
	if !ok {
		t.Fatalf("keyboard = %+v", call.Params["keyboard"])
	}
	content := kb["content"].(map[string]any)
	rows := content["rows"].([]any)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestGroupAndUserManagement(t *testing.T) {
	var lastPath, lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastPath, lastBody = r.URL.Path, string(raw)
		switch r.URL.Path {
		case "/app/getAppAccessToken":
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		case "/v2/groups/g1/info":
			_, _ = w.Write([]byte(`{"group_openid":"g1","group_name":"G","group_member_num":3,"group_finger_memo":"memo","union_group_openid":"ug"}`))
		case "/v2/groups/g1/members":
			_, _ = w.Write([]byte(`{"members":[{"member_openid":"u1","username":"alice","member_role":"owner","joined_at":"2023-11-15T06:13:20Z"},{"member_openid":"u2","username":"bob","member_role":"member"}],"next_cursor":""}`))
		case "/v2/groups/g1/members/u1":
			_, _ = w.Write([]byte(`{"member_openid":"u1","username":"alice","member_role":"owner"}`))
		case "/v2/users/u1/info":
			_, _ = w.Write([]byte(`{"username":"alice","avatar":"https://example.com/a.png","union_openid":"uu","allow_proactive_msg":true}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:   "app", AppSecret: "secret", BaseURL: srv.URL, TokenURL: srv.URL + "/app/getAppAccessToken", ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	gi, err := a.GetGroupInfo(ctx, "g1")
	if err != nil || gi.Name != "G" || gi.MemberCount != 3 || gi.UnionID != "ug" {
		t.Fatalf("group = %+v %v", gi, err)
	}
	members, err := a.GetGroupMemberList(ctx, "g1")
	if err != nil || len(members) != 2 || members[0].Role != event.GroupRoleOwner || members[0].JoinedAt.IsZero() {
		t.Fatalf("members = %+v %v", members, err)
	}
	if _, err := a.GetGroupMember(ctx, "g1", "u1"); err != nil {
		t.Fatalf("member: %v", err)
	}
	up, err := a.GetUserInfo(ctx, "u1")
	if err != nil || up.DisplayName != "alice" || !up.AllowProactiveMsg {
		t.Fatalf("user = %+v %v", up, err)
	}
	if err := a.KickMember(ctx, "g1", "u1", false); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if lastPath != "/v2/groups/g1/batch_remove_members" ||
		!strings.Contains(lastBody, `"member_openids":["u1"]`) ||
		strings.Contains(lastBody, "add_to_member_blacklist") {
		t.Fatalf("kick request = %s %s", lastPath, lastBody)
	}
	if err := a.BanMember(ctx, "g1", "u1", time.Minute); err != nil {
		t.Fatalf("ban: %v", err)
	}
	if lastPath != "/v2/groups/g1/restrict_chat_setting" || !strings.Contains(lastBody, `"op":"add"`) {
		t.Fatalf("ban request = %s %s", lastPath, lastBody)
	}
}
