package satori

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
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

func newSatoriWSAdapter(t *testing.T, serverURL string, mutate func(*Config)) *Adapter {
	t.Helper()
	cfg := Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL:    serverURL,
		Token:        "tok",
		ReconnectMin: 2 * time.Millisecond,
		ReconnectMax: 5 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

func satoriWSServer(t *testing.T, handler func(conn *websocket.Conn, n int32)) *httptest.Server {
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

func readIdentify(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Errorf("read identify: %v", err)
		return nil
	}
	var frame struct {
		Op   int            `json:"op"`
		Body map[string]any `json:"body"`
	}
	if err := jsonx.Unmarshal(data, &frame); err != nil || frame.Op != 3 {
		t.Errorf("identify frame = %s err=%v", data, err)
		return nil
	}
	return frame.Body
}

func TestSatoriWSReconnectResumesSN(t *testing.T) {
	closeFirst := make(chan struct{})
	secondIdentify := make(chan map[string]any, 1)
	eventPayload := func(sn int) []byte {
		raw, _ := jsonx.Marshal(map[string]any{
			"sn": sn, "type": "message-created", "timestamp": 1700000000,
			"message": map[string]any{
				"id": "m" + string(rune('0'+sn%10)), "content": "hello",
				"channel": map[string]any{"id": "c1", "type": 0},
				"user":    map[string]any{"id": "u1", "name": "alice"},
			},
		})
		return raw
	}
	srv := satoriWSServer(t, func(conn *websocket.Conn, n int32) {
		identify := readIdentify(t, conn)
		if n == 1 {
			_ = identify
			frame, _ := jsonx.Marshal(map[string]any{"op": 0, "body": jsonx.RawMessage(eventPayload(11))})
			_ = conn.WriteMessage(websocket.TextMessage, frame)
			<-closeFirst
			return
		}
		secondIdentify <- identify
		frame, _ := jsonx.Marshal(map[string]any{"op": 0, "body": jsonx.RawMessage(eventPayload(12))})
		_ = conn.WriteMessage(websocket.TextMessage, frame)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	a := newSatoriWSAdapter(t, srv.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	first, err := a.Recv(ctx)
	if err != nil || len(first) != 1 || first[0].Receipt != "satori:11" {
		t.Fatalf("first Recv = %+v %v", first, err)
	}
	if err := a.Ack(ctx, first[0].Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	close(closeFirst)
	second, err := a.Recv(ctx)
	if err != nil || len(second) != 1 || second[0].Receipt != "satori:12" {
		t.Fatalf("second Recv after reconnect = %+v %v", second, err)
	}
	identify := <-secondIdentify
	if identify["sn"] != float64(11) {
		t.Fatalf("reconnect identify body = %+v, want sn=11", identify)
	}
}

func TestSatoriReadLoopPingPongMalformedAndCloseBlocked(t *testing.T) {
	pongCh := make(chan int, 1)
	srv := satoriWSServer(t, func(conn *websocket.Conn, _ int32) {
		_ = readIdentify(t, conn)
		// 非法 JSON 帧必须被跳过，后续 PING/EVENT 仍要处理。
		_ = conn.WriteMessage(websocket.TextMessage, []byte("not-json"))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"op":1}`))
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame struct {
				Op int `json:"op"`
			}
			if jsonx.Unmarshal(data, &frame) == nil && frame.Op == 2 {
				pongCh <- frame.Op
			}
		}
	})
	a := newSatoriWSAdapter(t, srv.URL, nil)
	ctx := context.Background()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	select {
	case op := <-pongCh:
		if op != 2 {
			t.Fatalf("pong op = %d, want 2", op)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client did not reply PONG to PING")
	}

	// 读循环阻塞在向满的 events 通道投递时，Close 必须通过 ctx 取消解除阻塞。
	blockedSrv := satoriWSServer(t, func(conn *websocket.Conn, _ int32) {
		_ = readIdentify(t, conn)
		payload := `{"sn":1,"type":"message-created","message":{"id":"m1","content":"x","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"a"}}}`
		frame, _ := jsonx.Marshal(map[string]any{"op": 0, "body": jsonx.RawMessage(payload)})
		_ = conn.WriteMessage(websocket.TextMessage, frame)
		_ = conn.WriteMessage(websocket.TextMessage, frame)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	b := newSatoriWSAdapter(t, blockedSrv.URL, nil)
	b.events = make(chan transport.Delivery, 1)
	if err := b.Connect(ctx); err != nil {
		t.Fatalf("Connect blocked: %v", err)
	}
	waitUntil(t, func() bool { return len(b.events) == 1 }, "readLoop to fill events channel")
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := b.Close(closeCtx); err != nil {
		t.Fatalf("Close while readLoop blocked: %v", err)
	}
}

func waitUntil(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func TestSatoriSendAndCallErrorPaths(t *testing.T) {
	t.Run("SendDecodeAndHTTPError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/message.create":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`boom`))
			case "/v1/message.delete":
				w.WriteHeader(http.StatusNotFound)
			case "/v1/guild.get":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"unsupported api"}`))
			default:
				_, _ = w.Write([]byte(`{"id":"ok"}`))
			}
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
			ServerURL: srv.URL,
			Token:     "tok",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := a.Send(context.Background(), transport.RawCommand{Payload: []byte("{")}); err == nil {
			t.Fatal("Send invalid command JSON should fail")
		}
		cmd := transport.RawCommand{Payload: []byte(`{"method":"message.create","params":{"channel_id":"c1","content":"x"}}`)}
		_, err = a.Send(context.Background(), cmd)
		var callErr *callError
		if !errors.As(err, &callErr) || callErr.status != http.StatusInternalServerError {
			t.Fatalf("Send 500 err = %v, want *callError 500", err)
		}
		if errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("500 call error must not be ErrNotSupported: %v", err)
		}
		cmd = transport.RawCommand{Payload: []byte(`{"method":"message.delete","params":{"message_id":"m1"}}`)}
		if _, err := a.Send(context.Background(), cmd); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("Send 404 err = %v, want ErrNotSupported", err)
		}
		if _, err := a.GetGroupInfo(context.Background(), "g1"); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("400 unsupported body err = %v, want ErrNotSupported", err)
		}
	})

	t.Run("UploadMediaErrors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("upload failed"))
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
			ServerURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := a.UploadMedia(context.Background(), transport.Media{URL: "https://example.com/a.png"}); err != nil {
			t.Fatalf("URL media should not upload: %v", err)
		}
		if _, err := a.UploadMedia(context.Background(), transport.Media{}); err == nil {
			t.Fatal("empty media should fail")
		}
		if _, err := a.UploadMedia(context.Background(), transport.Media{Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("UploadMedia HTTP 500 err = %v", err)
		}
	})
}

func TestSatoriManagementCoverage(t *testing.T) {
	a, rec := newSatoriFixture(t, map[string]string{
		"/v1/guild.member.kick":   `{}`,
		"/v1/guild.member.mute":   `{}`,
		"/v1/message.delete":      `{}`,
		"/v1/guild.member.get":    `{"user":{"id":"u1","name":"alice"},"nick":"Al"}`,
		"/v1/guild.list":          `{"data":[{"id":"g1","name":"G1"},{"id":"g2","name":"G2"}]}`,
		"/v1/user.channel.create": `{"id":"dm-1"}`,
		"/v1/message.create":      `{"id":"m-new"}`,
		"/v1/message.get":         `{"id":"m1","content":"hi","channel":{"id":"c1","type":0}}`,
	})
	ctx := context.Background()
	if err := a.KickMember(ctx, "g1", "u1", true); err != nil {
		t.Fatalf("KickMember: %v", err)
	}
	if err := a.BanMember(ctx, "g1", "u1", time.Minute); err != nil {
		t.Fatalf("BanMember: %v", err)
	}
	if err := a.SetAdmin(ctx, "g1", "u1", true); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("SetAdmin err = %v", err)
	}
	if err := a.DeleteMemberMessage(ctx, "c1", "m1"); err != nil {
		t.Fatalf("DeleteMemberMessage: %v", err)
	}
	if err := a.MuteAll(ctx, "g1", true); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("MuteAll err = %v", err)
	}
	member, err := a.GetGroupMember(ctx, "g1", "u1")
	if err != nil || member.UserID != "u1" || member.DisplayName != "Al" {
		t.Fatalf("GetGroupMember = %+v %v", member, err)
	}
	groups, err := a.GetJoinedGroups(ctx)
	if err != nil || len(groups) != 2 || groups[1].Name != "G2" {
		t.Fatalf("GetJoinedGroups = %+v %v", groups, err)
	}
	if avatar, err := a.GetUserAvatarURL(ctx, "u1"); err != nil || avatar != "" {
		t.Fatalf("GetUserAvatarURL = %q %v, want empty nil", avatar, err)
	}
	if err := a.NotifyUser(ctx, "u1", effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "dm"}}}); err != nil {
		t.Fatalf("NotifyUser: %v", err)
	}
	msg, err := a.GetMessage(ctx, "c1", "m1")
	if err != nil || msg.Chat.ID != "c1" || len(msg.Segments) != 1 || msg.Segments[0].Text != "hi" {
		t.Fatalf("GetMessage = %+v %v", msg, err)
	}
	if len(rec.all("/v1/guild.member.kick")) != 1 || len(rec.all("/v1/message.delete")) != 1 ||
		len(rec.all("/v1/guild.member.mute")) != 1 || len(rec.all("/v1/guild.member.get")) != 1 ||
		len(rec.all("/v1/user.channel.create")) != 1 || len(rec.all("/v1/message.create")) != 1 ||
		len(rec.all("/v1/message.get")) != 1 {
		t.Fatalf("requests = %+v", rec.requests)
	}
}
