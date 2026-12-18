package milky

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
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

func TestMilkyConnectFailures(t *testing.T) {
	t.Run("LoginInfoHTTPError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`oops`))
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := a.Connect(context.Background()); err == nil {
			t.Fatal("Connect should fail when get_login_info errors")
		}
	})

	t.Run("LoginInfoBadRetcode", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"status":"failed","retcode":500,"message":"internal"}`))
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := a.Connect(context.Background()); err == nil {
			t.Fatal("Connect should fail on login_info retcode")
		}
	})

	t.Run("WSDialFailure", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/get_login_info", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":1}}`))
		})
		mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "down", http.StatusServiceUnavailable)
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := a.Connect(context.Background()); err == nil {
			t.Fatal("Connect should fail when WS dial fails")
		}
	})
}

func milkWSMock(t *testing.T, handler func(conn *websocket.Conn, n int32)) *httptest.Server {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get_login_info" {
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":10001}}`))
			return
		}
		if r.URL.Path != "/event" {
			http.NotFound(w, r)
			return
		}
		n := count.Add(1)
		if n == 2 || n == 3 {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		handler(conn, n)
	}))
	t.Cleanup(srv.Close)
	return srv
}

const milkEventPayload = `{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"group","peer_id":20002,"message_seq":42,"sender_id":30003,"segments":[{"type":"text","data":{"text":"reconnected"}}]}}`

func TestMilkyWSReconnectBackoffAndClose(t *testing.T) {
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/get_login_info", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":10001}}`))
	})
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 2 || n == 3 {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if n == 1 {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(milkEventPayload))
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL:      srv.URL,
		ReconnectMin: 2 * time.Millisecond,
		ReconnectMax: 5 * time.Millisecond,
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
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv after reconnect = %d %v", len(items), err)
	}
	if got := attempts.Load(); got < 4 {
		t.Fatalf("WS attempts = %d, want backoff retries before success", got)
	}

	t.Run("CloseDuringReconnectBackoff", func(t *testing.T) {
		var closeAttempts atomic.Int32
		closeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/get_login_info" {
				_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":10001}}`))
				return
			}
			if closeAttempts.Add(1) == 1 {
				conn, err := up.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				_ = conn.Close()
				return
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
		}))
		t.Cleanup(closeSrv.Close)
		b, err := New(Config{
			Account:      identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
			BaseURL:      closeSrv.URL,
			ReconnectMin: time.Hour,
			ReconnectMax: time.Hour,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := b.Connect(context.Background()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			b.mu.Lock()
			reconnecting := b.reconnecting
			b.mu.Unlock()
			if reconnecting {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("reconnect loop did not start")
			}
			runtime.Gosched()
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		if err := b.Close(closeCtx); err != nil {
			t.Fatalf("Close during backoff: %v", err)
		}
	})
}

func TestMilkyWSMalformedFrameSkipped(t *testing.T) {
	srv := milkWSMock(t, func(conn *websocket.Conn, _ int32) {
		_ = conn.WriteMessage(websocket.TextMessage, []byte("not-json"))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(milkEventPayload))
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: srv.URL,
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
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %d %v", len(items), err)
	}
	ev, err := a.Decode(items[0])
	if err != nil || ev.Chat.ID != "20002" || ev.Segments[0].Text != "reconnected" {
		t.Fatalf("Decode = %+v %v", ev, err)
	}
}

func TestMilkySendAndCallErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/send_group_message":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("oops"))
		case "/api/send_private_message":
			_, _ = w.Write([]byte("{"))
		case "/api/get_group_info":
			_, _ = w.Write([]byte(`{"status":"failed","retcode":500,"message":"internal"}`))
		case "/api/upload_group_file":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{}}`))
		}
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if _, err := a.Send(ctx, transport.RawCommand{Payload: []byte("{")}); err == nil {
		t.Fatal("Send invalid JSON should fail")
	}
	groupCmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	})
	if err != nil {
		t.Fatalf("Encode group: %v", err)
	}
	_, err = a.Send(ctx, groupCmd)
	var apiErr *apiError
	if !errors.As(err, &apiErr) || apiErr.status != http.StatusInternalServerError || errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("Send 500 err = %v, want non-unsupported apiError", err)
	}
	privateCmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "30003"},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	})
	if err != nil {
		t.Fatalf("Encode private: %v", err)
	}
	if _, err := a.Send(ctx, privateCmd); err == nil || !strings.Contains(err.Error(), "decode response") {
		t.Fatalf("Send malformed response err = %v", err)
	}
	if _, err := a.GetGroupInfo(ctx, "20002"); err == nil || errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("GetGroupInfo retcode 500 err = %v, want non-unsupported error", err)
	}
	missingFile, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{
			Type:  event.SegmentFile,
			Name:  "missing.bin",
			Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(`"C:/no/such/file.bin"`)},
		}}},
	})
	if err != nil {
		t.Fatalf("Encode missing file: %v", err)
	}
	if _, err := a.Send(ctx, missingFile); err == nil || !strings.Contains(err.Error(), "read file") {
		t.Fatalf("Send missing local file err = %v", err)
	}
}

func TestMilkyManagementCoverage(t *testing.T) {
	var mu sync.Mutex
	requests := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		mu.Lock()
		requests[r.URL.Path] = body
		mu.Unlock()
		switch r.URL.Path {
		case "/api/get_group_member_info":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":7,"nickname":"nick","card":"card","role":"owner","join_time":1700000000}}`))
		case "/api/get_group_list":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":[{"group_id":1,"group_name":"g1","member_count":3}]}`))
		case "/api/get_message":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"message_scene":"group","peer_id":1,"message_seq":9,"sender_id":2,"time":1700000000,"segments":[{"type":"text","data":{"text":"hi"}}]}}`))
		case "/api/send_private_message", "/api/send_group_message":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"message_seq":55}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{}}`))
		}
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "1"},
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := a.BanMember(ctx, "20002", "7", time.Minute); err != nil {
		t.Fatalf("BanMember: %v", err)
	}
	if err := a.SetAdmin(ctx, "20002", "7", true); err != nil {
		t.Fatalf("SetAdmin: %v", err)
	}
	if err := a.DeleteMemberMessage(ctx, "20002", "9"); err != nil {
		t.Fatalf("DeleteMemberMessage: %v", err)
	}
	if err := a.MuteAll(ctx, "20002", true); err != nil {
		t.Fatalf("MuteAll: %v", err)
	}
	member, err := a.GetGroupMember(ctx, "20002", "7")
	if err != nil || member.UserID != "7" || member.DisplayName != "card" || member.Role != event.GroupRoleOwner {
		t.Fatalf("GetGroupMember = %+v %v", member, err)
	}
	groups, err := a.GetJoinedGroups(ctx)
	if err != nil || len(groups) != 1 || groups[0].Name != "g1" {
		t.Fatalf("GetJoinedGroups = %+v %v", groups, err)
	}
	if avatar, err := a.GetUserAvatarURL(ctx, "7"); err != nil || avatar != "" {
		t.Fatalf("GetUserAvatarURL = %q %v", avatar, err)
	}
	msg, err := a.GetMessage(ctx, "20002", "9")
	if err != nil || msg.NativeID != "9" || msg.Segments[0].Text != "hi" {
		t.Fatalf("GetMessage = %+v %v", msg, err)
	}
	text := effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "push"}}}
	if err := a.NotifyUser(ctx, "30003", text); err != nil {
		t.Fatalf("NotifyUser: %v", err)
	}
	if err := a.NotifyGroup(ctx, "20002", text); err != nil {
		t.Fatalf("NotifyGroup: %v", err)
	}
	if _, err := a.GetGroupInfo(ctx, "bad-id"); err == nil {
		t.Fatal("invalid group id should fail")
	}
	if err := a.DeleteMemberMessage(ctx, "20002", "bad-seq"); err == nil {
		t.Fatal("invalid message id should fail")
	}
	if _, err := a.GetMessage(ctx, "20002", "bad-seq"); err == nil {
		t.Fatal("GetMessage invalid id should fail")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{
		"/api/set_group_member_mute", "/api/set_group_member_admin", "/api/recall_group_message",
		"/api/set_group_whole_mute", "/api/get_group_member_info", "/api/get_group_list",
		"/api/get_message", "/api/send_private_message", "/api/send_group_message",
	} {
		if _, ok := requests[path]; !ok {
			t.Errorf("missing request to %s", path)
		}
	}
}
