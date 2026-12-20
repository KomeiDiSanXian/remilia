package wechat

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newWeChatWSTestAdapter(t *testing.T, endpoint string, mutate func(*Config)) *Adapter {
	t.Helper()
	cfg := Config{
		Account:        identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:          "bot",
		Mode:           ModeWS,
		Secret:         "secret",
		Endpoint:       endpoint,
		ReconnectDelay: 2 * time.Millisecond,
		DialTimeout:    time.Second,
		RequestTimeout: time.Second,
		PingInterval:   time.Hour,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func wechatWSServer(t *testing.T, handler func(conn *websocket.Conn, n int32)) *httptest.Server {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		handler(conn, count.Add(1))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func sendSubscribeAck(conn *websocket.Conn, reqID string) error {
	resp, err := jsonx.Marshal(Frame{Headers: FrameHeaders{ReqID: reqID}})
	if err != nil {
		return err
	}
	return conn.WriteMessage(websocket.TextMessage, resp)
}

func TestWeChatWSReconnectAfterDropDeliversEvent(t *testing.T) {
	dropFirst := make(chan struct{})
	secondSubscribed := make(chan struct{})
	srv := wechatWSServer(t, func(conn *websocket.Conn, n int32) {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame Frame
			if jsonx.Unmarshal(data, &frame) != nil {
				continue
			}
			if frame.Cmd != cmdSubscribe {
				continue
			}
			if err := sendSubscribeAck(conn, frame.Headers.ReqID); err != nil {
				return
			}
			if n == 1 {
				<-dropFirst
				return
			}
			close(secondSubscribed)
			callback, _ := jsonx.Marshal(Frame{
				Cmd:     cmdCallback,
				Headers: FrameHeaders{ReqID: "cb-reconnected"},
				Body:    jsonx.RawMessage(`{"msgid":"m2","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"text","text":{"content":"after reconnect"}}`),
			})
			_ = conn.WriteMessage(websocket.TextMessage, callback)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
	})
	a := newWeChatWSTestAdapter(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	close(dropFirst)
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv after reconnect = %d %v", len(items), err)
	}
	select {
	case <-secondSubscribed:
	default:
		t.Fatal("second connection did not subscribe")
	}
	ev, err := a.Decode(items[0])
	if err != nil || ev.Chat.ID != "g1" {
		t.Fatalf("Decode reconnected event = %+v %v", ev, err)
	}
}

func TestWeChatWSMaxReconnectStops(t *testing.T) {
	firstSubscribed := make(chan struct{})
	closeFirst := make(chan struct{})
	var httpCalls atomic.Int32
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := httpCalls.Add(1)
		if n != 1 {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		conn, err := up.Upgrade(w, r, nil)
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
			if jsonx.Unmarshal(data, &frame) != nil || frame.Cmd != cmdSubscribe {
				continue
			}
			_ = sendSubscribeAck(conn, frame.Headers.ReqID)
			close(firstSubscribed)
			<-closeFirst
			return
		}
	}))
	t.Cleanup(srv.Close)
	a := newWeChatWSTestAdapter(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", func(c *Config) {
		c.ReconnectDelay = time.Millisecond
		c.MaxReconnect = 2
	})
	ctx := t.Context()
	ready := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		a.runWS(ctx, ready)
		close(done)
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("initial session ready err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("initial session did not become ready")
	}
	select {
	case <-firstSubscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("first connection did not subscribe")
	}
	close(closeFirst)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runWS did not stop after MaxReconnect")
	}
	if got := httpCalls.Load(); got != 3 {
		t.Fatalf("HTTP connection attempts = %d, want 3 (1 success + 2 reconnects)", got)
	}
}

func TestWeChatWSPingTimeoutClosesConnection(t *testing.T) {
	firstClosed := make(chan struct{})
	srv := wechatWSServer(t, func(conn *websocket.Conn, _ int32) {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				close(firstClosed)
				return
			}
			var frame Frame
			if jsonx.Unmarshal(data, &frame) != nil || frame.Cmd != cmdSubscribe {
				continue
			}
			_ = sendSubscribeAck(conn, frame.Headers.ReqID)
			// 之后收到 ping 也不回执，触发客户端心跳超时关闭连接。
		}
	})
	a := newWeChatWSTestAdapter(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", func(c *Config) {
		c.PingInterval = 5 * time.Millisecond
		c.RequestTimeout = 20 * time.Millisecond
		c.ReconnectDelay = time.Hour
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	select {
	case <-firstClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("ping timeout did not close the WebSocket connection")
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := a.Close(closeCtx); err != nil {
		t.Fatalf("Close during reconnect backoff: %v", err)
	}
}

func TestWeChatWebhookNegativeBranches(t *testing.T) {
	crypt, aesKey := testCrypt(t)
	a := newAdapter(t, aesKey)
	do := func(req *http.Request) int {
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, req)
		return rec.Code
	}
	q := url.Values{"msg_signature": {"bad"}, "timestamp": {"1700000000"}, "nonce": {"n"}, "echostr": {"abc"}}
	if code := do(httptest.NewRequest(http.MethodGet, "/wechat/webhook?"+q.Encode(), nil)); code != http.StatusForbidden {
		t.Fatalf("GET bad signature status = %d, want 403", code)
	}
	if code := do(httptest.NewRequest(http.MethodPut, "/wechat/webhook", nil)); code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT status = %d, want 405", code)
	}
	badJSON := httptest.NewRequest(http.MethodPost, "/wechat/webhook?timestamp=1700000001&nonce=nonce&msg_signature=bad", strings.NewReader("{"))
	if code := do(badJSON); code != http.StatusBadRequest {
		t.Fatalf("POST bad JSON status = %d, want 400", code)
	}
	missingEncrypt := httptest.NewRequest(http.MethodPost, "/wechat/webhook?timestamp=1700000001&nonce=nonce&msg_signature=bad", strings.NewReader(`{}`))
	if code := do(missingEncrypt); code != http.StatusBadRequest {
		t.Fatalf("POST missing encrypt status = %d, want 400", code)
	}

	post := func(ts, enc, sig string) int {
		body, _ := jsonx.Marshal(map[string]string{"encrypt": enc})
		q := url.Values{"msg_signature": {sig}, "timestamp": {ts}, "nonce": {"nonce"}}
		req := httptest.NewRequest(http.MethodPost, "/wechat/webhook?"+q.Encode(), bytes.NewReader(body))
		return do(req)
	}
	enc, err := crypt.Encrypt(`{"msgid":"m1","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"text","text":{"content":"hi"}}`)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if code := post("1700000000", enc, "bad-signature"); code != http.StatusForbidden {
		t.Fatalf("POST bad signature status = %d, want 403", code)
	}
	sig := crypt.Signature("1700000000", "nonce", "not-base64!!")
	if code := post("1700000000", "not-base64!!", sig); code != http.StatusForbidden {
		t.Fatalf("POST invalid ciphertext status = %d, want 403", code)
	}
	badPlain, err := crypt.Encrypt("{")
	if err != nil {
		t.Fatalf("Encrypt bad plain: %v", err)
	}
	sig = crypt.Signature("1700000000", "nonce", badPlain)
	if code := post("1700000000", badPlain, sig); code != http.StatusBadRequest {
		t.Fatalf("POST bad payload status = %d, want 400", code)
	}

	// 事件队列满时回 503，且不能先回 200。
	a.events = make(chan transport.Delivery, 1)
	a.events <- transport.Delivery{Receipt: "prefill"}
	sig = crypt.Signature("1700000000", "nonce", enc)
	if code := post("1700000000", enc, sig); code != http.StatusServiceUnavailable {
		t.Fatalf("POST busy status = %d, want 503", code)
	}
}

func TestWeChatNotifyAndManagement(t *testing.T) {
	t.Run("WebhookModeCannotActivePushOrUpload", func(t *testing.T) {
		_, aesKey := testCrypt(t)
		a := newAdapter(t, aesKey)
		msg := effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}}
		for name, call := range map[string]func() error{
			"NotifyUser":  func() error { return a.NotifyUser(context.Background(), "u1", msg) },
			"NotifyGroup": func() error { return a.NotifyGroup(context.Background(), "g1", msg) },
		} {
			if err := call(); !errors.Is(err, effect.ErrReplyWindowExpired) {
				t.Fatalf("%s err = %v, want ErrReplyWindowExpired", name, err)
			}
		}
		if _, err := a.UploadMedia(context.Background(), transport.Media{Data: []byte("x"), Name: "a.png"}); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("webhook UploadMedia err = %v, want ErrNotSupported", err)
		}
	})

	t.Run("WSPushAndFrameError", func(t *testing.T) {
		var mu sync.Mutex
		bodies := make([]map[string]any, 0, 4)
		srv := wechatWSServer(t, func(conn *websocket.Conn, _ int32) {
			for {
				_, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var frame Frame
				if jsonx.Unmarshal(data, &frame) != nil {
					continue
				}
				switch frame.Cmd {
				case cmdSubscribe:
					_ = sendSubscribeAck(conn, frame.Headers.ReqID)
				case cmdSendMsg:
					var body map[string]any
					_ = jsonx.Unmarshal(frame.Body, &body)
					mu.Lock()
					bodies = append(bodies, body)
					mu.Unlock()
					resp := Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}
					if body["chatid"] == "bad" {
						code := 1001
						resp.ErrCode = &code
						resp.ErrMsg = "denied"
					}
					raw, _ := jsonx.Marshal(resp)
					_ = conn.WriteMessage(websocket.TextMessage, raw)
				}
			}
		})
		a := newWeChatWSTestAdapter(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		msg := effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "notice"}}}
		// 未连接时主动推送必须报连接未就绪。
		if err := a.NotifyUser(ctx, "u1", msg); err == nil || !strings.Contains(err.Error(), "not ready") {
			t.Fatalf("NotifyUser without connection err = %v", err)
		}
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		t.Cleanup(func() { _ = a.Close(context.Background()) })
		if err := a.NotifyUser(ctx, "u1", msg); err != nil {
			t.Fatalf("NotifyUser: %v", err)
		}
		if err := a.NotifyGroup(ctx, "g1", msg); err != nil {
			t.Fatalf("NotifyGroup: %v", err)
		}
		if err := a.NotifyUser(ctx, "bad", msg); err == nil || !strings.Contains(err.Error(), "errcode=1001") {
			t.Fatalf("NotifyUser denied err = %v, want errcode 1001", err)
		}
		mu.Lock()
		got := append([]map[string]any(nil), bodies...)
		mu.Unlock()
		if len(got) != 3 {
			t.Fatalf("push bodies = %+v", got)
		}
		if got[0]["chatid"] != "u1" || got[0]["chat_type"] != float64(1) || got[0]["msgtype"] != "markdown" {
			t.Fatalf("NotifyUser body = %+v", got[0])
		}
		if got[1]["chatid"] != "g1" || got[1]["chat_type"] != float64(2) {
			t.Fatalf("NotifyGroup body = %+v", got[1])
		}
	})
}

func TestWeChatTicketExpiryWithClock(t *testing.T) {
	a := newWSAdapter(t)
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	a.putWSTicket("r1", "req-1")
	encode := func(replyTo string) error {
		_, err := a.Encode(effect.Effect{
			Action:  effect.ActionSend,
			ReplyTo: replyTo,
			Chat:    event.Chat{ID: "g1", IsGroup: true},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
		})
		return err
	}
	if err := encode("r1"); err != nil {
		t.Fatalf("Encode with fresh ticket: %v", err)
	}
	now = now.Add(passiveTTL + time.Second)
	if err := encode("r1"); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("expired ticket err = %v, want ErrReplyWindowExpired", err)
	}
	a.mu.Lock()
	remaining := len(a.tickets)
	a.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expired tickets remaining = %d, want 0", remaining)
	}
	// 写入新 ticket 时顺带清理其他过期项。
	now = now.Add(passiveTTL + time.Second)
	a.putWSTicket("old", "req-old")
	now = now.Add(passiveTTL + time.Second)
	a.putWSTicket("new", "req-new")
	a.mu.Lock()
	_, hasOld := a.tickets["old"]
	_, hasNew := a.tickets["new"]
	a.mu.Unlock()
	if hasOld || !hasNew {
		t.Fatalf("ticket prune state old=%v new=%v", hasOld, hasNew)
	}
}
