package wechat

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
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
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func TestWebhookVerifyAndDispatch(t *testing.T) {
	crypt, aesKey := testCrypt(t)
	a := newAdapter(t, aesKey)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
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
