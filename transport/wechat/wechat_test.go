package wechat

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func testCrypt(t *testing.T) (*wxCrypt, string) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	aesKey := base64.StdEncoding.EncodeToString(key)
	c, err := newWXCrypt("token", aesKey)
	if err != nil {
		t.Fatalf("newWXCrypt: %v", err)
	}
	return c, aesKey
}

func newAdapter(t *testing.T, aesKey string) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:        identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:          "bot",
		Token:          "token",
		EncodingAESKey: aesKey,
		ListenAddr:     "127.0.0.1:0",
		Now:            func() time.Time { return time.Unix(1700000001, 0) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func TestConfigResolveMode(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{"explicit ws", Config{Mode: ModeWS}, ModeWS},
		{"explicit webhook", Config{Mode: ModeWebhook}, ModeWebhook},
		{"secret implies ws", Config{Secret: "s"}, ModeWS},
		{"token implies webhook", Config{Token: "t", EncodingAESKey: "k"}, ModeWebhook},
		{"empty defaults to webhook", Config{}, ModeWebhook},
	}
	for _, tc := range cases {
		if got := tc.cfg.ResolveMode(); got != tc.want {
			t.Fatalf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	if _, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:   "bot",
		Mode:    ModeWS,
	}); err == nil {
		t.Fatal("ws mode without secret should fail")
	}
}

func TestWebhookVerifyAndDispatch(t *testing.T) {
	crypt, aesKey := testCrypt(t)
	a := newAdapter(t, aesKey)
	ctx := t.Context()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())
	base := "http://" + a.Addr() + a.cfg.Path

	echo, _ := crypt.Encrypt("hello")
	sig := crypt.Signature("1700000000", "nonce", echo)
	q := url.Values{}
	q.Set("msg_signature", sig)
	q.Set("timestamp", "1700000000")
	q.Set("nonce", "nonce")
	q.Set("echostr", echo)
	resp, err := http.Get(base + "?" + q.Encode())
	if err != nil {
		t.Fatalf("verify GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "hello" {
		t.Fatalf("echo = %q", body)
	}

	payload := []byte(`{"msgid":"m1","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"response_url":"http://example.invalid/hook","msgtype":"text","text":{"content":"/ping"}}`)
	enc, err := crypt.Encrypt(string(payload))
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	env, _ := jsonx.Marshal(map[string]string{"encrypt": enc})
	sig = crypt.Signature("1700000001", "nonce", enc)
	q = url.Values{}
	q.Set("msg_signature", sig)
	q.Set("timestamp", "1700000001")
	q.Set("nonce", "nonce")
	resp, err = http.Post(base+"?"+q.Encode(), "application/json", strings.NewReader(string(env)))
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
	ev, err := a.Decode(items[0])
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Kind != event.KindGroupMessage || ev.Chat.ID != "g1" || ev.Sender.ID != "u1" || ev.Segments[0].Text != "/ping" {
		t.Fatalf("event = %+v", ev)
	}
}

func TestWSSubscribeReplyAndMediaUpload(t *testing.T) {
	var (
		mu      sync.Mutex
		replies []map[string]any
		uploads []map[string]any
		chunks  int
	)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(frame Frame) {
			data, _ := jsonx.Marshal(frame)
			_ = conn.WriteMessage(websocket.TextMessage, data)
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame Frame
			if err := jsonx.Unmarshal(data, &frame); err != nil {
				continue
			}
			switch frame.Cmd {
			case cmdSubscribe:
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}})
				write(Frame{
					Cmd:     cmdCallback,
					Headers: FrameHeaders{ReqID: "cb-1"},
					Body:    jsonx.RawMessage(`{"msgid":"m1","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"text","text":{"content":"/ping"}}`),
				})
			case cmdRespondMsg:
				var body map[string]any
				_ = jsonx.Unmarshal(frame.Body, &body)
				mu.Lock()
				replies = append(replies, body)
				mu.Unlock()
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}})
			case cmdUploadInit:
				var body map[string]any
				_ = jsonx.Unmarshal(frame.Body, &body)
				mu.Lock()
				uploads = append(uploads, body)
				mu.Unlock()
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}, Body: jsonx.RawMessage(`{"upload_id":"up-1"}`)})
			case cmdUploadChunk:
				mu.Lock()
				chunks++
				mu.Unlock()
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}})
			case cmdUploadFinish:
				write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}, Body: jsonx.RawMessage(`{"media_id":"med-1"}`)})
			}
		}
	}))
	defer srv.Close()

	cache, err := media.NewCache(media.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("media.NewCache: %v", err)
	}
	defer cache.Close()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:      "bot",
		Mode:       ModeWS,
		Secret:     "secret",
		Endpoint:   "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws",
		ListenAddr: "",
		MediaCache: cache,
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
	if !a.Capabilities().MediaUpload {
		t.Fatal("ws mode should advertise media upload")
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}
	ev, err := a.Decode(items[0])
	if err != nil || ev.Chat.ID != "g1" || len(ev.Segments) != 1 {
		t.Fatalf("Decode = %+v %v", ev, err)
	}

	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: string(items[0].Receipt),
		Chat:    ev.Chat,
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	})
	if err != nil {
		t.Fatalf("Encode text: %v", err)
	}
	if _, err := a.Send(ctx, raw); err != nil {
		t.Fatalf("Send text: %v", err)
	}

	path := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(path, append([]byte{0x89, 'P', 'N', 'G'}, bytes.Repeat([]byte("x"), 600<<10)...), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	raw, err = a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: string(items[0].Receipt),
		Chat:    ev.Chat,
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentImage, Name: "a.png", Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))}},
		}},
	})
	if err != nil {
		t.Fatalf("Encode image: %v", err)
	}
	if _, err := a.Send(ctx, raw); err != nil {
		t.Fatalf("Send image: %v", err)
	}
	// 同一图片第二次发送必须命中媒体缓存，不再执行分片上传（#238）。
	if _, err := a.Send(ctx, raw); err != nil {
		t.Fatalf("Send image again: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(replies) != 3 || replies[0]["msgtype"] != "markdown" || replies[1]["msgtype"] != "image" || replies[2]["msgtype"] != "image" {
		t.Fatalf("replies = %+v", replies)
	}
	for _, reply := range replies[1:] {
		image, _ := reply["image"].(map[string]any)
		if image["media_id"] != "med-1" {
			t.Fatalf("image = %+v", reply)
		}
	}
	if len(uploads) != 1 || uploads[0]["type"] != "image" || uploads[0]["total_chunks"] != float64(2) {
		t.Fatalf("uploads = %+v", uploads)
	}
	if chunks != 2 {
		t.Fatalf("chunks = %d", chunks)
	}
}

func TestWebhookModeRejectsMedia(t *testing.T) {
	_, aesKey := testCrypt(t)
	a := newAdapter(t, aesKey)
	a.putTicket("dd", "http://example.invalid/hook")
	_, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "dd",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentImage, URL: "https://example.com/a.png"}}},
	})
	if err == nil || !strings.Contains(err.Error(), "ws mode") {
		t.Fatalf("err = %v", err)
	}
	if a.Capabilities().MediaUpload {
		t.Fatal("webhook mode should not advertise media upload")
	}
}

func TestReplyViaResponseURL(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		mu.Lock()
		got = body
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	_, aesKey := testCrypt(t)
	a := newAdapter(t, aesKey)
	dedup := "dd-1"
	a.putTicket(dedup, srv.URL)
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: dedup,
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := a.Send(context.Background(), raw); err != nil {
		t.Fatalf("Send: %v", err)
	}
	mu.Lock()
	body := got
	mu.Unlock()
	if body["msgtype"] != "markdown" {
		t.Fatalf("body = %+v", body)
	}
	if _, err := a.Encode(effect.Effect{Action: effect.ActionSend, ReplyTo: "missing", Chat: event.Chat{ID: "g1"}}); err != effect.ErrReplyWindowExpired {
		t.Fatalf("missing ticket err = %v", err)
	}
}

func TestDecodeMediaQuoteAndTemplateCard(t *testing.T) {
	_, aesKey := testCrypt(t)
	a := newAdapter(t, aesKey)
	payload := []byte(`{"msgid":"m2","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"video","quote":{"msgtype":"text","text":{"content":"quoted"}},"video":{"url":"https://example.com/v.mp4","aeskey":"k1","title":"clip","size":12}}`)
	ev, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(ev.Segments) != 2 || ev.Segments[0].Type != event.SegmentReply || ev.Segments[0].Text != "quoted" ||
		ev.Segments[1].Type != event.SegmentVideo || ev.Segments[1].Name != "clip" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	raw, _ := ev.Segments[1].Extra["aeskey"]
	if string(raw) != `"k1"` {
		t.Fatalf("aeskey = %s", raw)
	}
	card := []byte(`{"msgid":"m3","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"event","event":{"event_type":"template_card_event","event_key":"btn-1"}}`)
	ev, err = a.Decode(transport.Delivery{Receipt: "r2", Raw: transport.RawEvent{Payload: card}})
	if err != nil {
		t.Fatalf("Decode card: %v", err)
	}
	if ev.Kind != event.KindInteraction || len(ev.Segments) != 1 || ev.Segments[0].Text != "btn-1" {
		t.Fatalf("card event = %+v", ev)
	}
}

func TestActivePush(t *testing.T) {
	var got map[string]any
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame Frame
			_ = jsonx.Unmarshal(data, &frame)
			switch frame.Cmd {
			case cmdSubscribe:
				resp, _ := jsonx.Marshal(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}})
				_ = conn.WriteMessage(websocket.TextMessage, resp)
			case cmdSendMsg:
				_ = jsonx.Unmarshal(frame.Body, &got)
				resp, _ := jsonx.Marshal(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}})
				_ = conn.WriteMessage(websocket.TextMessage, resp)
			}
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account:  identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:    "bot",
		Mode:     ModeWS,
		Secret:   "secret",
		Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http"),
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
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "notice"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if raw.Headers["active"] != "1" || raw.Headers["chat_type"] != "group" {
		t.Fatalf("headers = %+v", raw.Headers)
	}
	if _, err := a.Send(ctx, raw); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got["chatid"] != "g1" || got["chat_type"] != float64(2) || got["msgtype"] != "markdown" {
		t.Fatalf("body = %+v", got)
	}
}

func TestEncodeTemplateCard(t *testing.T) {
	_, aesKey := testCrypt(t)
	a := newAdapter(t, aesKey)
	a.putTicket("r", "https://example.invalid/hook")
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "标题\n正文"}},
			Buttons: []effect.Button{
				{ID: "b1", Label: "按钮"},
				{Label: "链接", URL: "https://example.com", Style: effect.ButtonLink},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var body struct {
		MsgType      string `json:"msgtype"`
		TemplateCard struct {
			CardType  string `json:"card_type"`
			MainTitle struct {
				Title string `json:"title"`
			} `json:"main_title"`
			ButtonList []map[string]any `json:"button_list"`
		} `json:"template_card"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.MsgType != "template_card" || body.TemplateCard.CardType != "button_interaction" || len(body.TemplateCard.ButtonList) != 2 {
		t.Fatalf("body = %+v", body)
	}
	if body.TemplateCard.ButtonList[1]["type"] != float64(1) {
		t.Fatalf("link button = %+v", body.TemplateCard.ButtonList[1])
	}
}

func TestDecryptMediaRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	plain := []byte("hello media")
	padded := pad(append([]byte(nil), plain...), wecomPadBlockSize)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	enc := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(enc, padded)
	got, err := DecryptMedia(enc, base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatalf("DecryptMedia: %v", err)
	}
	if string(got) != string(plain) {
		t.Fatalf("got = %q", got)
	}
	if got, err := DecryptMedia(plain, ""); err != nil || string(got) != string(plain) {
		t.Fatalf("plain = %q %v", got, err)
	}
}

func encryptMediaPayload(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	padded := pad(append([]byte(nil), plain...), wecomPadBlockSize)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(out, padded)
	return out
}

func newWSAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:   "bot",
		Mode:    ModeWS,
		Secret:  "secret",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestEncodeEchoMediaCarriesAESKey 对应 #224：入站媒体段的 aeskey 必须写入出站
// headers，Send 才能先解密再上传；否则回显/转发会发送加密乱码。
func TestEncodeEchoMediaCarriesAESKey(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	mediaKey := base64.StdEncoding.EncodeToString(key)
	a := newWSAdapter(t)
	a.putWSTicket("r", "req-1")
	payload := []byte(`{"msgid":"m9","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"image","image":{"url":"https://example.com/enc.png","aeskey":"` + mediaKey + `"}}`)
	ev, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    ev.Chat,
		Message: effect.Message{Segments: ev.Segments},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if cmd.Headers["media_type"] != "image" || cmd.Headers["media_url"] != "https://example.com/enc.png" {
		t.Fatalf("headers = %+v", cmd.Headers)
	}
	if cmd.Headers["media_aeskey"] != mediaKey {
		t.Fatalf("media_aeskey = %q, want %q", cmd.Headers["media_aeskey"], mediaKey)
	}
}

// TestLoadMediaDecryptsWithAESKey 对应 #224：带 aeskey 的 URL/本地路径媒体必须在
// loadMedia 阶段解密；没有 aeskey 的普通媒体保持原样。
func TestLoadMediaDecryptsWithAESKey(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	plain := []byte("decrypted-media-bytes")
	enc := encryptMediaPayload(t, key, plain)
	mediaKey := base64.StdEncoding.EncodeToString(key)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(enc)
	}))
	defer srv.Close()

	_, aesKey := testCrypt(t)
	a := newAdapter(t, aesKey)
	ctx := context.Background()
	got, err := a.loadMedia(ctx, map[string]string{"media_url": srv.URL, "media_aeskey": mediaKey})
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypted url media = %q %v", got, err)
	}
	raw, err := a.loadMedia(ctx, map[string]string{"media_url": srv.URL})
	if err != nil || !bytes.Equal(raw, enc) {
		t.Fatalf("plain url media = %q %v", got, err)
	}
	path := filepath.Join(t.TempDir(), "enc.bin")
	if err := os.WriteFile(path, enc, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err = a.loadMedia(ctx, map[string]string{"media_path": path, "media_aeskey": mediaKey})
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypted path media = %q %v", got, err)
	}
}
