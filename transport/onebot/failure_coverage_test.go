package onebot

import (
	"context"
	"errors"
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

func newForwardTestAdapter(t *testing.T, wsURL string, mutate func(*Config)) *Adapter {
	t.Helper()
	cfg := Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		Mode:         "forward",
		WSURL:        wsURL,
		APITimeout:   2 * time.Second,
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

func wsTestServer(t *testing.T, handler func(*websocket.Conn)) *httptest.Server {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		handler(conn)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func wsURL(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func sendTestCommand(t *testing.T) transport.RawCommand {
	t.Helper()
	return transport.RawCommand{
		Payload: []byte(`{"action":"send_group_msg","params":{"group_id":"1","message":[{"type":"text","data":{"text":"hi"}}]}}`),
	}
}

func TestOneBotSendFailureModes(t *testing.T) {
	t.Run("CtxCancel", func(t *testing.T) {
		gotAction := make(chan struct{})
		srv := wsTestServer(t, func(conn *websocket.Conn) {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				close(gotAction)
				// 不回复，等待客户端取消。
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			}
		})
		a := newForwardTestAdapter(t, wsURL(srv), nil)
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := a.Send(ctx, sendTestCommand(t))
			done <- err
		}()
		<-gotAction
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Send err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Send did not return after ctx cancel")
		}
		a.mu.Lock()
		pending := len(a.pending)
		a.mu.Unlock()
		if pending != 0 {
			t.Fatalf("pending map leaked %d entries after cancel", pending)
		}
	})

	t.Run("APITimeout", func(t *testing.T) {
		srv := wsTestServer(t, func(conn *websocket.Conn) {
			_, _, _ = conn.ReadMessage()
			// 保持连接打开但不回执。
			_, _, _ = conn.ReadMessage()
		})
		a := newForwardTestAdapter(t, wsURL(srv), func(c *Config) { c.APITimeout = 30 * time.Millisecond })
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := a.Send(context.Background(), sendTestCommand(t))
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "api timeout") {
				t.Fatalf("Send err = %v, want api timeout", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Send did not time out")
		}
	})

	t.Run("NonZeroRetcode", func(t *testing.T) {
		srv := wsTestServer(t, func(conn *websocket.Conn) {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var env struct {
				Echo jsonx.RawMessage `json:"echo"`
			}
			_ = jsonx.Unmarshal(data, &env)
			resp, _ := jsonx.Marshal(map[string]any{"status": "failed", "retcode": 100, "echo": env.Echo})
			_ = conn.WriteMessage(websocket.TextMessage, resp)
		})
		a := newForwardTestAdapter(t, wsURL(srv), nil)
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if _, err := a.Send(context.Background(), sendTestCommand(t)); err == nil || !strings.Contains(err.Error(), "retcode 100") {
			t.Fatalf("Send err = %v, want retcode 100 error", err)
		}
	})

	t.Run("EchoMismatchIgnored", func(t *testing.T) {
		srv := wsTestServer(t, func(conn *websocket.Conn) {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var env struct {
				Echo jsonx.RawMessage `json:"echo"`
			}
			_ = jsonx.Unmarshal(data, &env)
			wrong, _ := jsonx.Marshal(map[string]any{"status": "ok", "retcode": 0, "echo": "wrong-echo"})
			_ = conn.WriteMessage(websocket.TextMessage, wrong)
			right, _ := jsonx.Marshal(map[string]any{"status": "ok", "retcode": 0, "echo": env.Echo})
			_ = conn.WriteMessage(websocket.TextMessage, right)
		})
		a := newForwardTestAdapter(t, wsURL(srv), nil)
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		receipt, err := a.Send(context.Background(), sendTestCommand(t))
		if err != nil || receipt == "" {
			t.Fatalf("Send = %q %v, want receipt despite mismatched echo", receipt, err)
		}
	})

	t.Run("NoActiveConnection", func(t *testing.T) {
		a := testAdapter(t)
		if _, err := a.Send(context.Background(), sendTestCommand(t)); err == nil {
			t.Fatal("Send without connection should fail")
		}
	})
}

func TestOneBotForwardReconnectBackoffAndClose(t *testing.T) {
	var attempts atomic.Int32
	connected := make(chan struct{}, 4)
	srv := wsTestServer(t, func(conn *websocket.Conn) {
		n := attempts.Add(1)
		switch n {
		case 1:
			// 首次连接立即断开，触发重连。
			return
		case 2, 3:
			// 通过 upgrade 失败模拟服务端暂不可用：此处直接关闭连接让客户端重连。
			return
		default:
			connected <- struct{}{}
			msg := `{"post_type":"message","message_type":"group","sub_type":"normal","time":1700000000,"self_id":10001,"message_id":99,"group_id":20002,"user_id":30003,"raw_message":"hi","message":[{"type":"text","data":{"text":"hi"}}],"sender":{"user_id":30003,"nickname":"a"}}`
			_ = conn.WriteMessage(websocket.TextMessage, []byte(msg))
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
	})
	a := newForwardTestAdapter(t, wsURL(srv), nil)
	if err := a.Connect(t.Context()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not reconnect after server drops")
	}
	if got := attempts.Load(); got < 4 {
		t.Fatalf("dial attempts = %d, want backoff retries before success", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv after reconnect = %d %v", len(items), err)
	}

	// Close 必须取消正在进行的长退避重连（ReconnectMin=1h），不能等待计时器。
	closeSrv := wsTestServer(t, func(conn *websocket.Conn) {
		if attempts.Add(1) == 1 {
			return
		}
		_, _, _ = conn.ReadMessage()
	})
	attempts.Store(0)
	closing := newForwardTestAdapter(t, wsURL(closeSrv), func(c *Config) {
		c.ReconnectMin = time.Hour
		c.ReconnectMax = time.Hour
	})
	if err := closing.Connect(t.Context()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		closing.mu.Lock()
		defer closing.mu.Unlock()
		return closing.reconnecting
	}, "reconnect loop to start")
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := closing.Close(closeCtx); err != nil {
		t.Fatalf("Close during reconnect: %v", err)
	}
}

// TestOneBotForwardReconnectSurvivesImmediatePostDialDisconnect 回归 #472：
// 新连接在调度 goroutine 返回前立即断开时，不能因旧 reconnecting 标志尚未清除而丢失重连。
func TestOneBotForwardReconnectSurvivesImmediatePostDialDisconnect(t *testing.T) {
	var attempts atomic.Int32
	reconnected := make(chan struct{})
	var reconnectedOnce sync.Once
	srv := wsTestServer(t, func(conn *websocket.Conn) {
		if attempts.Add(1) <= 2 {
			// handler 返回后 wsTestServer 关闭连接，模拟拨号成功后立即断开。
			// 第 1 次是 Connect 初始连接，第 2 次是首轮重连；第 2 次断开发生在
			// 旧调度 goroutine 仍被 hook 阻塞期间，复现 #472 的丢失重连竞态。
			return
		}
		reconnectedOnce.Do(func() { close(reconnected) })
		msg := `{"post_type":"message","message_type":"group","sub_type":"normal","time":1700000000,"self_id":10001,"message_id":99,"group_id":20002,"user_id":30003,"raw_message":"hi","message":[{"type":"text","data":{"text":"hi"}}],"sender":{"user_id":30003,"nickname":"a"}}`
		_ = conn.WriteMessage(websocket.TextMessage, []byte(msg))
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	a := newForwardTestAdapter(t, wsURL(srv), nil)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer closeRelease()
	var hookRan atomic.Bool
	a.afterReadLoopStarted = func() {
		// 阻塞旧调度 goroutine，使其 defer 无法在 readLoop 触发下一轮重连前执行。
		if hookRan.CompareAndSwap(false, true) {
			<-release
		}
	}
	if err := a.Connect(t.Context()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("adapter lost reconnect after immediate post-dial disconnect")
	}
	if got := attempts.Load(); got < 3 {
		t.Fatalf("dial attempts = %d, want at least 3", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv after reconnect = %d %v", len(items), err)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func TestOneBotHTTPPostBatchAndErrors(t *testing.T) {
	newAdapter := func(t *testing.T, buffer int) *Adapter {
		t.Helper()
		a, err := New(Config{
			Account:         identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
			Mode:            "http_post",
			ListenAddr:      "127.0.0.1:0",
			APIURL:          "http://127.0.0.1:1",
			EventBufferSize: buffer,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return a
	}
	eventPayload := func(id int) string {
		return `{"post_type":"message","message_type":"group","time":1700000000,"self_id":1,"message_id":` +
			itoa(id) + `,"group_id":2,"user_id":3,"message":[{"type":"text","data":{"text":"hi"}}],"sender":{"user_id":3,"nickname":"a"}}`
	}

	t.Run("MethodNotAllowed", func(t *testing.T) {
		a := newAdapter(t, 4)
		rec := httptest.NewRecorder()
		a.handleHTTPPost(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET status = %d, want 405", rec.Code)
		}
	})

	t.Run("BadJSON", func(t *testing.T) {
		a := newAdapter(t, 4)
		rec := httptest.NewRecorder()
		a.handleHTTPPost(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{")))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad JSON status = %d, want 400", rec.Code)
		}
	})

	t.Run("BatchAccepted", func(t *testing.T) {
		a := newAdapter(t, 2)
		body := "[" + eventPayload(10) + "," + eventPayload(11) + "]"
		rec := httptest.NewRecorder()
		a.handleHTTPPost(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("batch status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
		}
		ctx := context.Background()
		first, err := a.Recv(ctx)
		if err != nil || len(first) != 1 {
			t.Fatalf("first Recv = %d %v", len(first), err)
		}
		second, err := a.Recv(ctx)
		if err != nil || len(second) != 1 {
			t.Fatalf("second Recv = %d %v", len(second), err)
		}
		if first[0].Receipt == second[0].Receipt {
			t.Fatalf("distinct batch events share receipt %q", first[0].Receipt)
		}
	})

	t.Run("BufferFullReturns503", func(t *testing.T) {
		a := newAdapter(t, 1)
		body := "[" + eventPayload(20) + "," + eventPayload(21) + "]"
		rec := httptest.NewRecorder()
		a.handleHTTPPost(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("full buffer status = %d, want 503", rec.Code)
		}
		if got := len(a.events); got != 1 {
			t.Fatalf("enqueued = %d, want 1 before saturation", got)
		}
	})
}

func TestOneBotWSCallAPIAndOfflineUnsupported(t *testing.T) {
	var mu sync.Mutex
	actions := make([]string, 0, 4)
	srv := wsTestServer(t, func(conn *websocket.Conn) {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				Action string                      `json:"action"`
				Params map[string]jsonx.RawMessage `json:"params"`
				Echo   jsonx.RawMessage            `json:"echo"`
			}
			if jsonx.Unmarshal(data, &req) != nil {
				continue
			}
			mu.Lock()
			actions = append(actions, req.Action)
			mu.Unlock()
			var body string
			switch req.Action {
			case "get_group_info":
				body = `{"status":"ok","retcode":0,"echo":` + string(req.Echo) + `,"data":{"group_id":20002,"group_name":"ws-group","member_count":7}}`
			case "delete_msg":
				body = `{"status":"ok","retcode":0,"echo":` + string(req.Echo) + `,"data":{}}`
			default:
				body = `{"status":"failed","retcode":1404,"message":"unsupported action","echo":` + string(req.Echo) + `}`
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(body))
		}
	})
	a := newForwardTestAdapter(t, wsURL(srv), nil)
	if err := a.Connect(t.Context()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ctx := t.Context()
	info, err := a.GetGroupInfo(ctx, "20002")
	if err != nil || info.ID != "20002" || info.Name != "ws-group" || info.MemberCount != 7 {
		t.Fatalf("GetGroupInfo over WS = %+v %v", info, err)
	}
	if err := a.DeleteMemberMessage(ctx, "20002", "m1"); err != nil {
		t.Fatalf("DeleteMemberMessage over WS: %v", err)
	}
	if _, err := a.GetUserInfo(ctx, "1"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("unsupported retcode over WS err = %v, want ErrNotSupported", err)
	}
	mu.Lock()
	gotActions := append([]string(nil), actions...)
	mu.Unlock()
	if len(gotActions) < 3 {
		t.Fatalf("WS actions = %v", gotActions)
	}

	offline, err := New(Config{Account: identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "1"}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("New offline: %v", err)
	}
	if _, err := offline.GetGroupInfo(context.Background(), "1"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("offline callAPI err = %v, want ErrNotSupported", err)
	}
}

func TestOneBotManagementCoverage(t *testing.T) {
	api := newFakeOneBotAPI(t, func(c capturedCall) string {
		switch c.Action {
		case "get_group_member_info":
			return `{"status":"ok","retcode":0,"data":{"user_id":7,"nickname":"nick","card":"card","role":"owner","join_time":1700000000}}`
		case "get_group_list":
			return `{"status":"ok","retcode":0,"data":[{"group_id":1,"group_name":"g1","member_count":3},{"group_id":2,"group_name":"g2"}]}`
		case "get_group_msg_history":
			return `{"status":"ok","retcode":0,"data":{"messages":[{"message_id":9,"time":1700000000,"group_id":1,"user_id":2,"message":[{"type":"text","data":{"text":"hist"}}],"sender":{"user_id":2,"nickname":"b"}}]}}`
		case "get_friend_msg_history":
			return `{"status":"ok","retcode":0,"data":{"messages":[{"message_id":10,"time":1700000000,"user_id":2,"message":[{"type":"text","data":{"text":"dm"}}],"sender":{"user_id":2,"nickname":"b"}}]}}`
		case "get_group_member_list_fail":
			return `{"status":"failed","retcode":500,"message":"internal"}`
		}
		return ""
	})
	a := newHTTPAPIAdapter(t, api.srv.URL, false)
	ctx := context.Background()

	member, err := a.GetGroupMember(ctx, "1", "7")
	if err != nil || member.UserID != "7" || member.DisplayName != "card" ||
		member.Role != event.GroupRoleOwner || !member.JoinedAt.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("GetGroupMember = %+v %v", member, err)
	}
	groups, err := a.GetJoinedGroups(ctx)
	if err != nil || len(groups) != 2 || groups[0].Name != "g1" {
		t.Fatalf("GetJoinedGroups = %+v %v", groups, err)
	}
	if err := a.DeleteMemberMessage(ctx, "1", "9"); err != nil {
		t.Fatalf("DeleteMemberMessage: %v", err)
	}
	history, err := a.GetHistory(ctx, "1", "before-5", 5)
	if err != nil || len(history) != 1 || history[0].Segments[0].Text != "hist" {
		t.Fatalf("GetHistory group = %+v %v", history, err)
	}
	dmHistory, err := a.GetHistory(ctx, "private:2", "", 0)
	if err != nil || len(dmHistory) != 1 || dmHistory[0].Chat.ID != "2" || !dmHistory[0].Chat.IsDM {
		t.Fatalf("GetHistory private = %+v %v", dmHistory, err)
	}
	avatar, err := a.GetUserAvatarURL(ctx, "7")
	if err != nil || !strings.Contains(avatar, "nk=7") {
		t.Fatalf("GetUserAvatarURL = %q %v", avatar, err)
	}
	if _, err := a.GetUserAvatarURL(ctx, ""); err == nil {
		t.Fatal("empty user id avatar should fail")
	}
	msg := effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "push"}}}
	if err := a.NotifyUser(ctx, "2", msg); err != nil {
		t.Fatalf("NotifyUser: %v", err)
	}
	if err := a.NotifyGroup(ctx, "1", msg); err != nil {
		t.Fatalf("NotifyGroup: %v", err)
	}
	if calls := api.callsFor("send_private_msg"); len(calls) != 1 || paramString(calls[0], "user_id") != "2" {
		t.Fatalf("NotifyUser calls = %+v", calls)
	}
	if calls := api.callsFor("send_group_msg"); len(calls) != 1 || paramString(calls[0], "group_id") != "1" {
		t.Fatalf("NotifyGroup calls = %+v", calls)
	}
	if calls := api.callsFor("get_group_msg_history"); len(calls) != 1 ||
		paramString(calls[0], "group_id") != "1" || paramString(calls[0], "message_seq") != "before-5" ||
		paramString(calls[0], "count") != "5" {
		t.Fatalf("group history calls = %+v", calls)
	}
	if calls := api.callsFor("get_friend_msg_history"); len(calls) != 1 || paramString(calls[0], "user_id") != "2" {
		t.Fatalf("friend history calls = %+v", calls)
	}

	// 普通业务错误不能伪装成 ErrNotSupported。
	failing := newFakeOneBotAPI(t, func(c capturedCall) string {
		return `{"status":"failed","retcode":500,"message":"internal error"}`
	})
	fa := newHTTPAPIAdapter(t, failing.srv.URL, false)
	if _, err := fa.GetGroupInfo(ctx, "1"); err == nil || errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("retcode 500 err = %v, want non-unsupported error", err)
	}
}

func TestOneBotMalformedCQAndDecodeErrors(t *testing.T) {
	a := testAdapter(t)

	// 数组中只有未知类型段时回退到 raw_message 的 CQ 码解析。
	payload := []byte(`{"post_type":"message","message_type":"group","time":1700000000,"self_id":10001,` +
		`"message_id":50,"group_id":20002,"user_id":30003,"raw_message":"[CQ:at,qq=10001] hi [CQ:face,id=178]",` +
		`"message":[{"type":"unknown","data":{}}],"sender":{"user_id":30003,"nickname":"a"}}`)
	ev, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode fallback: %v", err)
	}
	if len(ev.Segments) != 3 || ev.Segments[0].Type != event.SegmentMention ||
		ev.Segments[1].Type != event.SegmentText || ev.Segments[1].Text != " hi " ||
		ev.Segments[2].Type != event.SegmentFace || ev.Segments[2].FaceID != "178" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	if !ev.Caps.DirectedAtBot || len(ev.Caps.Mentions) != 1 || !ev.Caps.Mentions[0].IsSelf {
		t.Fatalf("caps = %+v", ev.Caps)
	}

	// 缺少右括号、空 qq、未知类型都不能吞掉普通文本。
	segs := parseCQCode("a[CQ:at,qq=][CQ:unknown,y=z]b[CQ:at,qq=10001")
	if len(segs) != 3 || segs[0].Data.Text != "a" || segs[1].Data.Text != "b" ||
		segs[2].Data.Text != "[CQ:at,qq=10001" {
		t.Fatalf("parseCQCode malformed = %+v", segs)
	}
	if segs := parseCQCode("[CQ:text,text=a&#44;b]"); len(segs) != 1 || segs[0].Data.Text != "a,b" {
		t.Fatalf("parseCQCode escape = %+v", segs)
	}

	// 非法 payload/缺失 message_id 必须报错。
	if _, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte("{")}}); err == nil {
		t.Fatal("invalid JSON Decode should fail")
	}
	missingID := []byte(`{"post_type":"message","message_type":"group","time":1700000000,"self_id":1,` +
		`"group_id":2,"user_id":3,"message":"x","sender":{"user_id":3}}`)
	if _, err := a.Decode(transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: missingID}}); err == nil {
		t.Fatal("missing message_id Decode should fail")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
