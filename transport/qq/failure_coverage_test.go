package qq

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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

func TestQQWebhookNegativeBranches(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	do := func(req *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, req)
		return rec
	}
	if rec := do(httptest.NewRequest(http.MethodGet, "/qq/webhook", nil)); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rec.Code)
	}
	if rec := do(httptest.NewRequest(http.MethodPost, "/qq/webhook", strings.NewReader(`{"op":0}`))); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing signature status = %d, want 401", rec.Code)
	}
	badHex := httptest.NewRequest(http.MethodPost, "/qq/webhook", strings.NewReader(`{"op":0}`))
	badHex.Header.Set(headerSignature, "zz")
	badHex.Header.Set(headerTimestamp, "1700000000")
	if rec := do(badHex); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature hex status = %d, want 401", rec.Code)
	}
	noTS := httptest.NewRequest(http.MethodPost, "/qq/webhook", strings.NewReader(`{"op":0}`))
	noTS.Header.Set(headerSignature, "00")
	if rec := do(noTS); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing timestamp status = %d, want 401", rec.Code)
	}
	url := "http://example.invalid/qq/webhook"
	if rec := do(signedRequest(t, url, []byte("{"), "1700000000")); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON status = %d, want 400", rec.Code)
	}
	if rec := do(signedRequest(t, url, []byte(`{"op":13,"d":{}}`), "1700000000")); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid validation payload status = %d, want 400", rec.Code)
	}
	heartbeat := do(signedRequest(t, url, []byte(`{"op":1,"s":7}`), "1700000000"))
	if heartbeat.Code != http.StatusOK || !strings.Contains(heartbeat.Body.String(), `"op":11`) ||
		!strings.Contains(heartbeat.Body.String(), `"d":7`) {
		t.Fatalf("heartbeat response = %d %s", heartbeat.Code, heartbeat.Body.String())
	}
	unknown := do(signedRequest(t, url, []byte(`{"op":99}`), "1700000000"))
	if unknown.Code != http.StatusOK {
		t.Fatalf("unknown op status = %d, want 200", unknown.Code)
	}
}

func TestQQTokenRetryAndConcurrentRefresh(t *testing.T) {
	t.Run("RetryAfterUnauthorizedSuccess", func(t *testing.T) {
		var tokenCalls atomic.Int32
		var apiCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
				n := tokenCalls.Add(1)
				if n == 1 {
					_, _ = w.Write([]byte(`{"access_token":"tok-1","expires_in":"7200"}`))
				} else {
					_, _ = w.Write([]byte(`{"access_token":"tok-2","expires_in":"7200"}`))
				}
			case strings.HasPrefix(r.URL.Path, "/v2/groups/"):
				n := apiCalls.Add(1)
				if n == 1 {
					if got := r.Header.Get("Authorization"); got != "QQBot tok-1" {
						t.Errorf("first auth = %q, want tok-1", got)
					}
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if got := r.Header.Get("Authorization"); got != "QQBot tok-2" {
					t.Errorf("second auth = %q, want tok-2", got)
				}
				_, _ = w.Write([]byte(`{"id":"sent-after-refresh"}`))
			default:
				t.Errorf("unexpected path %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:   "app", AppSecret: "secret", BaseURL: srv.URL,
			TokenURL: srv.URL + "/app/getAppAccessToken", ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.putTicket("r", "m1", "", time.Minute)
		raw, err := a.Encode(effect.Effect{
			Action:  effect.ActionSend,
			ReplyTo: "r",
			Chat:    event.Chat{ID: "g1", IsGroup: true},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
		})
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if _, err := a.Send(context.Background(), raw); err == nil || !strings.Contains(err.Error(), "unauthorized") {
			t.Fatalf("first Send err = %v, want unauthorized", err)
		}
		receipt, err := a.Send(context.Background(), raw)
		if err != nil || receipt != "sent-after-refresh" {
			t.Fatalf("second Send = %q %v", receipt, err)
		}
		if got := tokenCalls.Load(); got != 2 {
			t.Fatalf("token calls = %d, want 2", got)
		}
	})

	t.Run("ConcurrentAccessToken", func(t *testing.T) {
		var tokenCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalls.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:   "app", AppSecret: "secret", BaseURL: srv.URL,
			TokenURL: srv.URL + "/getAppAccessToken", ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for range workers {
			wg.Go(func() {
				token, err := a.accessToken(context.Background())
				if err != nil || token != "tok" {
					errs <- errors.New("bad token result: " + token)
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if tokenCalls.Load() < 1 {
			t.Fatal("token endpoint was never called")
		}
	})

	t.Run("InvalidTokenResponse", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"expires_in":"7200"}`))
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:   "app", AppSecret: "secret", BaseURL: srv.URL,
			TokenURL: srv.URL + "/token", ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := a.accessToken(context.Background()); err == nil {
			t.Fatal("missing access_token should fail")
		}
	})
}

func TestQQWSHeartbeatCarriesLastSeq(t *testing.T) {
	heartbeats := make(chan wsPayload, 256)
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
		write := func(v any) bool {
			raw, _ := jsonx.Marshal(v)
			return conn.WriteMessage(websocket.TextMessage, raw) == nil
		}
		if !write(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 20}}) {
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		if !write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "hs"}}) {
			return
		}
		if !write(map[string]any{"op": 0, "s": 5, "t": "GROUP_AT_MESSAGE_CREATE", "d": map[string]any{
			"id": "msg-hb", "content": "hb", "timestamp": "2023-11-15T06:13:20Z",
			"group_openid": "g1", "author": map[string]any{"member_openid": "u1"},
		}}) {
			return
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame wsPayload
			if jsonx.Unmarshal(data, &frame) != nil {
				continue
			}
			if frame.Op == 1 {
				select {
				case heartbeats <- frame:
				default:
				}
				_ = write(map[string]any{"op": 11})
			}
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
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
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 || items[0].Cursor == nil {
		t.Fatalf("Recv = %+v %v, want cursor delivery", items, err)
	}
	// #537：spool durable append 完成前，心跳不能携带未提交的 seq=5。
	select {
	case frame := <-heartbeats:
		var seq int64
		if len(frame.D) > 0 {
			_ = jsonx.Unmarshal(frame.D, &seq)
		}
		if seq == 5 {
			t.Fatal("heartbeat carried uncommitted seq 5 before durable ack")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat never carried last received seq 5")
	}
	if err := a.CommitCursor(ctx, *items[0].Cursor); err != nil {
		t.Fatalf("CommitCursor: %v", err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case frame := <-heartbeats:
			var seq int64
			if len(frame.D) > 0 {
				_ = jsonx.Unmarshal(frame.D, &seq)
			}
			if seq == 5 {
				return
			}
		case <-deadline:
			t.Fatal("heartbeat never carried committed seq 5")
		}
	}
}

func TestQQWSOp9ResetsAndIdentifiesAgain(t *testing.T) {
	auths := make(chan wsAuthFrame, 2)
	var conns atomic.Int32
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/app/getAppAccessToken", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"120"}`))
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
		n := conns.Add(1)
		write := func(v any) bool {
			raw, _ := jsonx.Marshal(v)
			return conn.WriteMessage(websocket.TextMessage, raw) == nil
		}
		if !write(map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 60000}}) {
			return
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var auth wsAuthFrame
		if jsonx.Unmarshal(raw, &auth) != nil {
			return
		}
		auths <- auth
		if n == 1 {
			if !write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-1"}}) {
				return
			}
			// op9 无效会话：必须清空 session 且下次重连回退 Identify。
			_ = write(map[string]any{"op": 9, "d": false})
			return
		}
		if !write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-2"}}) {
			return
		}
		_ = write(map[string]any{"op": 0, "s": 2, "t": "GROUP_AT_MESSAGE_CREATE", "d": map[string]any{
			"id": "msg-after-op9", "content": "hi", "timestamp": "2023-11-15T06:13:20Z",
			"group_openid": "g1", "author": map[string]any{"member_openid": "u1"},
		}})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:   "app", AppSecret: "secret", Mode: "ws",
		BaseURL: srv.URL, TokenURL: srv.URL + "/app/getAppAccessToken",
		Intents: 1 << 25,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	firstAuth := <-auths
	if firstAuth.Op != 2 || firstAuth.D.Intents != 1<<25 {
		t.Fatalf("first auth = %+v, want Identify", firstAuth)
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv after reconnect = %d %v", len(items), err)
	}
	secondAuth := <-auths
	if secondAuth.Op != 2 {
		t.Fatalf("auth after op9 = %+v, want fresh Identify (op2)", secondAuth)
	}
	if got := conns.Load(); got != 2 {
		t.Fatalf("WS connections = %d, want 2", got)
	}
}

func TestQQTicketAndSeqExpiryWithClock(t *testing.T) {
	fake := &fakeQQ{}
	a, _ := newAdapter(t, fake)
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	payload := []byte(`{"op":0,"id":"evt-1","t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"msg-1",` +
		`"content":"<@!bot> ping","timestamp":"2023-11-15T06:13:20Z","group_openid":"g1",` +
		`"author":{"member_openid":"u1"}}}`)
	ev, err := a.Decode(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: payload}})
	if err != nil || ev.Kind != event.KindGroupMessage {
		t.Fatalf("Decode = %+v %v", ev, err)
	}
	encode := func(id string) (transport.RawCommand, error) {
		return a.Encode(effect.Effect{
			ID:       "eff-" + id,
			DedupKey: "effect:" + id,
			Action:   effect.ActionSend,
			ReplyTo:  "r1",
			Chat:     event.Chat{ID: "g1", IsGroup: true},
			Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
		})
	}
	first, err := encode("first")
	if err != nil {
		t.Fatalf("Encode first: %v", err)
	}
	second, err := encode("second")
	if err != nil {
		t.Fatalf("Encode second: %v", err)
	}
	var callFirst, callSecond struct {
		Params struct {
			MsgSeq int `json:"msg_seq"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(first.Payload, &callFirst); err != nil || callFirst.Params.MsgSeq != 1 {
		t.Fatalf("first seq = %+v err=%v", callFirst, err)
	}
	if err := jsonx.Unmarshal(second.Payload, &callSecond); err != nil || callSecond.Params.MsgSeq != 2 {
		t.Fatalf("second seq = %+v err=%v", callSecond, err)
	}
	now = now.Add(groupC2CPassiveTTL + time.Second)
	if _, err := encode("first"); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("expired ticket err = %v, want ErrReplyWindowExpired", err)
	}
	if got := a.SeqCacheSize(); got != 0 {
		t.Fatalf("SeqCacheSize after expiry = %d, want 0", got)
	}
}

func TestQQManagementCoverage(t *testing.T) {
	var lastPath, lastMethod string
	var paths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastPath, lastMethod = r.URL.Path, r.Method
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/app/getAppAccessToken":
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		case "/v2/users/u1/info":
			_, _ = w.Write([]byte(`{"username":"alice","avatar":"https://example.com/a.png"}`))
		case "/v2/users/u2/info":
			_, _ = w.Write([]byte(`{"username":"bob"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:   "app", AppSecret: "secret", BaseURL: srv.URL,
		TokenURL: srv.URL + "/app/getAppAccessToken", ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := a.SetAdmin(ctx, "g1", "u1", true); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("SetAdmin err = %v", err)
	}
	if err := a.MuteAll(ctx, "g1", true); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("MuteAll err = %v", err)
	}
	if _, err := a.GetJoinedGroups(ctx); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("GetJoinedGroups err = %v", err)
	}
	if err := a.DeleteMemberMessage(ctx, "g1", "m1"); err != nil {
		t.Fatalf("DeleteMemberMessage: %v", err)
	}
	mu.Lock()
	gotPath, gotMethod := lastPath, lastMethod
	mu.Unlock()
	if gotMethod != http.MethodDelete || gotPath != "/v2/groups/g1/messages/m1" {
		t.Fatalf("delete request = %s %s", gotMethod, gotPath)
	}
	avatar, err := a.GetUserAvatarURL(ctx, "u1")
	if err != nil || avatar != "https://example.com/a.png" {
		t.Fatalf("GetUserAvatarURL = %q %v", avatar, err)
	}
	if _, err := a.GetUserAvatarURL(ctx, "u2"); err == nil {
		t.Fatal("empty avatar should return error")
	}
}
