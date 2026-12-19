package qq

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// wsFlakySpool 在第一次 Append 注入失败，之后委托给 Memory，用于模拟
// runtime spool append 失败后重连重放（#537）。
type wsFlakySpool struct {
	*spool.Memory
	mu       sync.Mutex
	failNext bool
	calls    int
}

func (s *wsFlakySpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.mu.Lock()
	s.calls++
	fail := s.failNext
	s.failNext = false
	s.mu.Unlock()
	if fail {
		return spool.Stored{}, errors.New("spool: quota rejected")
	}
	return s.Memory.Append(ctx, d)
}

type wsTestGateway struct {
	srv     *httptest.Server
	auths   chan wsAuthFrame
	conns   atomic.Int32
	handler func(conn *websocket.Conn, n int32) bool
}

func newWSTestGateway(t *testing.T, handler func(conn *websocket.Conn, n int32) bool) *wsTestGateway {
	t.Helper()
	g := &wsTestGateway{
		auths:   make(chan wsAuthFrame, 8),
		handler: handler,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/app/getAppAccessToken", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
	})
	mux.HandleFunc("/gateway", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"url":"ws` + g.srv.URL[len("http"):] + `/ws"}`))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(v any) bool {
			raw, err := jsonx.Marshal(v)
			if err != nil {
				return false
			}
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
		if err := jsonx.Unmarshal(raw, &auth); err != nil {
			return
		}
		g.auths <- auth
		if !g.handler(conn, g.conns.Add(1)) {
			return
		}
		// 保持连接直到客户端关闭，避免服务端先关闭造成竞态。
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func writeWSFrame(conn *websocket.Conn, v any) bool {
	raw, err := jsonx.Marshal(v)
	if err != nil {
		return false
	}
	return conn.WriteMessage(websocket.TextMessage, raw) == nil
}

func newWSGatewayAdapter(t *testing.T, srv *httptest.Server) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
		BaseURL:   srv.URL,
		TokenURL:  srv.URL + "/app/getAppAccessToken",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

func wsDispatchFrame(sn int64, msgID string) map[string]any {
	return map[string]any{
		"op": 0, "s": sn, "t": "GROUP_AT_MESSAGE_CREATE",
		"d": map[string]any{
			"id": msgID, "content": "hello", "timestamp": "2023-11-15T06:13:20Z",
			"group_openid": "g1", "author": map[string]any{"member_openid": "u1"},
		},
	}
}

// TestQQWSCursorCommitOrderAndResume 回归 #537：读取 dispatch 时不得提前推进
// WS 序号；未 durable 提交前重连 Resume 使用旧基线，spool append 成功并
// Ack/CommitCursor 后才推进并用于下一次 Resume。
func TestQQWSCursorCommitOrderAndResume(t *testing.T) {
	gateway := newWSTestGateway(t, func(conn *websocket.Conn, n int32) bool {
		switch n {
		case 1:
			if !writeWSFrame(conn, map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-1"}}) {
				return false
			}
			if !writeWSFrame(conn, wsDispatchFrame(2, "msg-1")) {
				return false
			}
			return writeWSFrame(conn, map[string]any{"op": 7})
		default:
			if !writeWSFrame(conn, map[string]any{"op": 0, "s": 1, "t": "RESUMED", "d": map[string]any{}}) {
				return false
			}
			return writeWSFrame(conn, map[string]any{"op": 7})
		}
	})
	a := newWSGatewayAdapter(t, gateway.srv)
	if _, ok := any(a).(transport.CursorCommitter); !ok {
		t.Fatal("QQ adapter does not implement transport.CursorCommitter")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session := &wsSession{}

	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("first connectWS should end with op7 reconnect error")
	}
	firstAuth := <-gateway.auths
	if firstAuth.Op != 2 {
		t.Fatalf("first auth op = %d, want Identify(2)", firstAuth.Op)
	}
	if session.id() != "sess-1" || session.lastSeq() != 1 {
		t.Fatalf("session after unacked dispatch = %q/%d, want sess-1/1", session.id(), session.lastSeq())
	}

	var delivery transport.Delivery
	select {
	case delivery = <-a.events:
	case <-ctx.Done():
		t.Fatal("timed out waiting for dispatch delivery")
	}
	wantReceipt := transport.Receipt("qq:ws:sess-1:2:GROUP_AT_MESSAGE_CREATE")
	if delivery.Receipt != wantReceipt {
		t.Fatalf("receipt = %q, want %q", delivery.Receipt, wantReceipt)
	}
	if delivery.Cursor == nil || *delivery.Cursor != "qq:ws:sess-1:2" {
		t.Fatalf("cursor = %v, want qq:ws:sess-1:2", delivery.Cursor)
	}

	// 未 durable：重连 Resume 必须从 READY 基线 seq=1 开始，让平台重放 s=2。
	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("second connectWS should end with op7 reconnect error")
	}
	secondAuth := <-gateway.auths
	if secondAuth.Op != 6 || secondAuth.D.SessionID != "sess-1" || secondAuth.D.Seq != 1 {
		t.Fatalf("resume auth before durable commit = %+v, want Resume sess-1/seq 1", secondAuth)
	}
	if session.lastSeq() != 1 {
		t.Fatalf("seq after uncommitted reconnect = %d, want 1", session.lastSeq())
	}

	// 模拟 runtime：spool durable append 成功后才 Ack/CommitCursor。
	sp := spool.NewMemory()
	if _, err := sp.Append(ctx, delivery); err != nil {
		t.Fatalf("Spool.Append: %v", err)
	}
	if stats := sp.Stats(); stats.Appended != 1 || stats.Deduped != 0 {
		t.Fatalf("spool stats = %+v, want appended=1 deduped=0", stats)
	}
	if err := a.Ack(ctx, delivery.Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if err := a.CommitCursor(ctx, *delivery.Cursor); err != nil {
		t.Fatalf("CommitCursor: %v", err)
	}
	if session.lastSeq() != 2 {
		t.Fatalf("seq after durable commit = %d, want 2", session.lastSeq())
	}

	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("third connectWS should end with op7 reconnect error")
	}
	thirdAuth := <-gateway.auths
	if thirdAuth.Op != 6 || thirdAuth.D.SessionID != "sess-1" || thirdAuth.D.Seq != 2 {
		t.Fatalf("resume auth after durable commit = %+v, want Resume sess-1/seq 2", thirdAuth)
	}
}

// TestQQWSResumeAfterFailedAppend 回归 #537：spool append 失败时 Nack 不推进
// 序号并触发重连；op6 Resume 带旧序号，平台重放同一事件后可再次 append；
// 只有成功后的 Ack/CommitCursor 才推进序号。
func TestQQWSResumeAfterFailedAppend(t *testing.T) {
	gateway := newWSTestGateway(t, func(conn *websocket.Conn, n int32) bool {
		switch n {
		case 1:
			if !writeWSFrame(conn, map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-1"}}) {
				return false
			}
			if !writeWSFrame(conn, wsDispatchFrame(2, "msg-1")) {
				return false
			}
			return true
		case 2:
			if !writeWSFrame(conn, map[string]any{"op": 0, "s": 1, "t": "RESUMED", "d": map[string]any{}}) {
				return false
			}
			// Resume(seq=1) 后重放未持久化的 s=2；随后 op7 结束该连接。
			if !writeWSFrame(conn, wsDispatchFrame(2, "msg-1")) {
				return false
			}
			return writeWSFrame(conn, map[string]any{"op": 7})
		default:
			if !writeWSFrame(conn, map[string]any{"op": 0, "s": 2, "t": "RESUMED", "d": map[string]any{}}) {
				return false
			}
			return writeWSFrame(conn, map[string]any{"op": 7})
		}
	})
	a := newWSGatewayAdapter(t, gateway.srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session := &wsSession{}

	firstDone := make(chan error, 1)
	go func() { firstDone <- a.connectWS(ctx, session, nil) }()
	firstAuth := <-gateway.auths
	if firstAuth.Op != 2 {
		t.Fatalf("first auth op = %d, want Identify(2)", firstAuth.Op)
	}
	var delivery transport.Delivery
	select {
	case delivery = <-a.events:
	case <-ctx.Done():
		t.Fatal("timed out waiting for first dispatch")
	}
	if delivery.Cursor == nil || *delivery.Cursor != "qq:ws:sess-1:2" {
		t.Fatalf("first delivery cursor = %v, want qq:ws:sess-1:2", delivery.Cursor)
	}
	if session.lastSeq() != 1 {
		t.Fatalf("seq before append = %d, want 1", session.lastSeq())
	}

	sp := &wsFlakySpool{Memory: spool.NewMemory(), failNext: true}
	if _, err := sp.Append(ctx, delivery); err == nil {
		t.Fatal("first spool append should fail")
	}
	if err := a.Nack(ctx, delivery.Receipt, errors.New("spool: quota rejected")); err != nil {
		t.Fatalf("Nack: %v", err)
	}
	select {
	case err := <-firstDone:
		if err == nil {
			t.Fatal("first connectWS should end with error after Nack disconnect")
		}
	case <-ctx.Done():
		t.Fatal("Nack did not disconnect current WS connection")
	}
	if session.id() != "sess-1" || session.lastSeq() != 1 {
		t.Fatalf("session after failed append/Nack = %q/%d, want sess-1/1", session.id(), session.lastSeq())
	}

	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("second connectWS should end with op7 reconnect error")
	}
	secondAuth := <-gateway.auths
	if secondAuth.Op != 6 || secondAuth.D.SessionID != "sess-1" || secondAuth.D.Seq != 1 {
		t.Fatalf("resume auth after failed append = %+v, want Resume sess-1/seq 1", secondAuth)
	}
	var replay transport.Delivery
	select {
	case replay = <-a.events:
	case <-ctx.Done():
		t.Fatal("timed out waiting for replayed dispatch")
	}
	if replay.Receipt != delivery.Receipt || replay.Cursor == nil || *replay.Cursor != *delivery.Cursor {
		t.Fatalf("replayed delivery = %q/%v, want %q/%v", replay.Receipt, replay.Cursor, delivery.Receipt, delivery.Cursor)
	}

	if _, err := sp.Append(ctx, replay); err != nil {
		t.Fatalf("replayed Spool.Append: %v", err)
	}
	if err := a.Ack(ctx, replay.Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if err := a.CommitCursor(ctx, *replay.Cursor); err != nil {
		t.Fatalf("CommitCursor: %v", err)
	}
	if session.lastSeq() != 2 {
		t.Fatalf("seq after replay durable commit = %d, want 2", session.lastSeq())
	}
	sp.mu.Lock()
	calls := sp.calls
	sp.mu.Unlock()
	if calls != 2 {
		t.Fatalf("spool append calls = %d, want 2 (fail + retry success)", calls)
	}
	if stats := sp.Stats(); stats.Appended != 1 || stats.Deduped != 0 {
		t.Fatalf("spool stats = %+v, want appended=1 deduped=0", stats)
	}

	if err := a.connectWS(ctx, session, nil); err == nil {
		t.Fatal("third connectWS should end with op7 reconnect error")
	}
	thirdAuth := <-gateway.auths
	if thirdAuth.Op != 6 || thirdAuth.D.SessionID != "sess-1" || thirdAuth.D.Seq != 2 {
		t.Fatalf("resume auth after retry success = %+v, want Resume sess-1/seq 2", thirdAuth)
	}
}

// TestQQWSCancelBeforeAckKeepsResumeSeq 回归 #537：连接取消/适配器关闭发生在
// durable Ack 之前时，序号保持在最后已提交值，下一次重连 Resume 仍带旧值。
func TestQQWSCancelBeforeAckKeepsResumeSeq(t *testing.T) {
	gateway := newWSTestGateway(t, func(conn *websocket.Conn, n int32) bool {
		switch n {
		case 1:
			if !writeWSFrame(conn, map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-1"}}) {
				return false
			}
			return writeWSFrame(conn, wsDispatchFrame(3, "msg-cancel"))
		default:
			return writeWSFrame(conn, map[string]any{"op": 11})
		}
	})
	a := newWSGatewayAdapter(t, gateway.srv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &wsSession{}

	done := make(chan error, 1)
	go func() { done <- a.connectWS(ctx, session, nil) }()
	if auth := <-gateway.auths; auth.Op != 2 {
		t.Fatalf("first auth op = %d, want Identify(2)", auth.Op)
	}
	select {
	case d := <-a.events:
		if d.Cursor == nil || *d.Cursor != "qq:ws:sess-1:3" {
			t.Fatalf("delivery cursor = %v, want qq:ws:sess-1:3", d.Cursor)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for dispatch delivery")
	}
	if session.lastSeq() != 1 {
		t.Fatalf("seq before cancel = %d, want 1", session.lastSeq())
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("connectWS should return error after context cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connectWS did not exit after context cancellation")
	}
	if session.id() != "sess-1" || session.lastSeq() != 1 {
		t.Fatalf("session after cancel before ack = %q/%d, want sess-1/1", session.id(), session.lastSeq())
	}

	// 第二轮使用新连接验证 Resume 仍从 seq=1 重放。
	gateway2 := newWSTestGateway(t, func(conn *websocket.Conn, n int32) bool {
		if !writeWSFrame(conn, map[string]any{"op": 0, "s": 1, "t": "RESUMED", "d": map[string]any{}}) {
			return false
		}
		return writeWSFrame(conn, map[string]any{"op": 7})
	})
	a2 := newWSGatewayAdapter(t, gateway2.srv)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := a2.connectWS(ctx2, session, nil); err == nil {
		t.Fatal("reconnect with canceled-prior session should end with op7")
	}
	if auth := <-gateway2.auths; auth.Op != 6 || auth.D.SessionID != "sess-1" || auth.D.Seq != 1 {
		t.Fatalf("resume after cancel = %+v, want Resume sess-1/seq 1", auth)
	}
}

// TestQQWSCloseBeforeAckLeavesSeqUnadvanced 回归 #537：适配器 Close 取消运行
// 上下文后，尚未 durable 提交的 dispatch 不得推进会话序号。
func TestQQWSCloseBeforeAckLeavesSeqUnadvanced(t *testing.T) {
	gateway := newWSTestGateway(t, func(conn *websocket.Conn, n int32) bool {
		if !writeWSFrame(conn, map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-close"}}) {
			return false
		}
		return writeWSFrame(conn, wsDispatchFrame(4, "msg-close"))
	})
	a := newWSGatewayAdapter(t, gateway.srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	select {
	case d := <-a.events:
		if d.Cursor == nil || *d.Cursor != "qq:ws:sess-close:4" {
			t.Fatalf("delivery cursor = %v, want qq:ws:sess-close:4", d.Cursor)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for dispatch before Close")
	}
	a.wsMu.Lock()
	session := a.wsSession
	a.wsMu.Unlock()
	if session == nil {
		t.Fatal("active WS session missing before Close")
	}
	if session.id() != "sess-close" || session.lastSeq() != 1 {
		t.Fatalf("session before Close = %q/%d, want sess-close/1", session.id(), session.lastSeq())
	}
	if err := a.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if session.id() != "sess-close" || session.lastSeq() != 1 {
		t.Fatalf("session after Close before ack = %q/%d, want sess-close/1", session.id(), session.lastSeq())
	}
}

// TestQQWSRuntimeFailedAppendReplaysOnResume 集成测试 #537：runtime spool
// quota 首次 Append 失败后 Nack 断开连接并触发 Resume；平台从最后 durable
// seq=1 重放，第二次 Append 成功后才提交 seq=2 并把事件交给 handler。
func TestQQWSRuntimeFailedAppendReplaysOnResume(t *testing.T) {
	gateway := newWSTestGateway(t, func(conn *websocket.Conn, n int32) bool {
		switch n {
		case 1:
			if !writeWSFrame(conn, map[string]any{"op": 0, "s": 1, "t": "READY", "d": map[string]any{"session_id": "sess-1"}}) {
				return false
			}
			return writeWSFrame(conn, wsDispatchFrame(2, "msg-1"))
		default:
			if !writeWSFrame(conn, map[string]any{"op": 0, "s": 1, "t": "RESUMED", "d": map[string]any{}}) {
				return false
			}
			return writeWSFrame(conn, wsDispatchFrame(2, "msg-1"))
		}
	})
	account := identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"}
	a := newWSGatewayAdapter(t, gateway.srv)
	sp := &wsFlakySpool{Memory: spool.NewMemory(), failNext: true}
	handled := make(chan event.Event, 1)
	rt, err := runtime.New(runtime.Config{
		Account: account,
		Sources: []transport.Source{a},
		Codec:   a,
		Spool:   sp,
		Handler: runtime.HandlerFunc(func(_ context.Context, ev event.Event) error {
			handled <- ev
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("runtime.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	})
	if first := <-gateway.auths; first.Op != 2 {
		t.Fatalf("first auth op = %d, want Identify(2)", first.Op)
	}
	select {
	case second := <-gateway.auths:
		if second.Op != 6 || second.D.SessionID != "sess-1" || second.D.Seq != 1 {
			t.Fatalf("reconnect auth = %+v, want Resume sess-1/seq 1 after failed append", second)
		}
	case <-ctx.Done():
		t.Fatal("gateway did not receive Resume after failed append")
	}
	select {
	case ev := <-handled:
		if ev.ID != "qq:msg-1" || ev.Chat.ID != "g1" || ev.DedupKey != "qq:ws:sess-1:2:GROUP_AT_MESSAGE_CREATE" {
			t.Fatalf("handled replayed event = %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("replayed QQ WS event was not handled")
	}
	sp.mu.Lock()
	calls := sp.calls
	sp.mu.Unlock()
	if calls != 2 {
		t.Fatalf("spool append attempts = %d, want 2 (failed + replayed success)", calls)
	}
	if got := sp.Stats().Appended; got != 1 {
		t.Fatalf("spool appended = %d, want 1", got)
	}
	a.wsMu.Lock()
	session := a.wsSession
	a.wsMu.Unlock()
	if session == nil || session.lastSeq() != 2 {
		t.Fatalf("active session seq after durable replay = %v, want 2", session)
	}
}
