package wechat

// issue904_lifecycle_test.go 覆盖 #904：WeChat WS 重连耗尽后的不健康状态、
// LastError/Recv 错误暴露与恢复重连；以及同一 req_id 并发被动回复/流式帧
// 的串行 waiter 与取消清理。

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
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// TestWeChatMaxReconnectExhaustionMarksUnhealthyAndAllowsRecovery904 回归 #904：
// MaxReconnect 耗尽后 connected/runCancel/ws 必须清理、LastError/LastErrorAt
// 记录错误、Recv 返回非 context 的健康错误；之后手动 Connect 必须被允许并
// 恢复事件接收。
func TestWeChatMaxReconnectExhaustionMarksUnhealthyAndAllowsRecovery904(t *testing.T) {
	firstSubscribed := make(chan struct{})
	dropFirst := make(chan struct{})
	allowRecovery := make(chan struct{})
	recoverySubscribed := make(chan struct{})
	var attempts atomic.Int32
	var firstOnce, recoveryOnce, dropOnce, allowOnce sync.Once
	releaseDrop := func() { dropOnce.Do(func() { close(dropFirst) }) }
	enableRecovery := func() { allowOnce.Do(func() { close(allowRecovery) }) }
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		recovered := false
		select {
		case <-allowRecovery:
			recovered = true
		default:
		}
		if n != 1 && !recovered {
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
			if err := sendSubscribeAck(conn, frame.Headers.ReqID); err != nil {
				return
			}
			if n == 1 {
				firstOnce.Do(func() { close(firstSubscribed) })
				<-dropFirst
				return
			}
			recoveryOnce.Do(func() { close(recoverySubscribed) })
			callback, err := jsonx.Marshal(Frame{
				Cmd:     cmdCallback,
				Headers: FrameHeaders{ReqID: "cb-recover-904"},
				Body:    jsonx.RawMessage(`{"msgid":"m-recover-904","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"text","text":{"content":"after recovery"}}`),
			})
			if err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, callback); err != nil {
				return
			}
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		releaseDrop()
		enableRecovery()
	})
	endpoint := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	a := newWeChatWSTestAdapter(t, endpoint, func(c *Config) {
		c.ReconnectDelay = time.Millisecond
		c.MaxReconnect = 2
		c.PingInterval = time.Hour
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = a.Close(closeCtx)
	})
	select {
	case <-firstSubscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("initial WS connection did not subscribe")
	}
	recvResult := make(chan error, 1)
	go func() {
		_, err := a.Recv(ctx)
		recvResult <- err
	}()
	releaseDrop()
	select {
	case err := <-recvResult:
		if err == nil {
			t.Fatal("Recv after reconnect exhaustion returned nil error")
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Recv after reconnect exhaustion masked as context error: %v", err)
		}
		if !strings.Contains(err.Error(), "reconnect exhausted") {
			t.Fatalf("Recv after reconnect exhaustion err = %v, want reconnect exhausted detail", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Recv did not surface reconnect exhaustion")
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("HTTP attempts = %d, want 3 (1 initial + 2 reconnects)", got)
	}
	if a.Kicked() {
		t.Fatal("Kicked() true after reconnect exhaustion, want false")
	}
	if last := a.LastError(); last == nil || !strings.Contains(last.Error(), "reconnect exhausted") {
		t.Fatalf("LastError = %v, want reconnect exhausted", last)
	}
	if a.LastErrorAt().IsZero() {
		t.Fatal("LastErrorAt is zero after reconnect exhaustion")
	}
	a.mu.Lock()
	connected, connecting, runCancel, ws := a.connected, a.connecting, a.runCancel, a.ws
	a.mu.Unlock()
	if connected || connecting || runCancel != nil || ws != nil {
		t.Fatalf("state after exhaustion: connected=%v connecting=%v runCancel=%v ws=%v, want false/false/nil/nil",
			connected, connecting, runCancel != nil, ws != nil)
	}

	enableRecovery()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("recovery Connect: %v", err)
	}
	select {
	case <-recoverySubscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery connection did not subscribe")
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv after recovery = %d, %v; want 1 delivery", len(items), err)
	}
	ev, err := a.Decode(items[0])
	if err != nil {
		t.Fatalf("Decode recovery event: %v", err)
	}
	if ev.Chat.ID != "g1" || event.Content(ev) != "after recovery" {
		t.Fatalf("recovery event = %+v", ev)
	}
	if a.Kicked() {
		t.Fatal("Kicked() true after recovery")
	}
	if a.LastError() != nil || !a.LastErrorAt().IsZero() {
		t.Fatalf("health error not cleared after recovery: err=%v at=%s", a.LastError(), a.LastErrorAt())
	}
	a.mu.Lock()
	connected, connecting, runCancel, ws, kickErr := a.connected, a.connecting, a.runCancel, a.ws, a.kickErr
	a.mu.Unlock()
	if !connected || connecting || runCancel == nil || ws == nil || kickErr != nil {
		t.Fatalf("state after recovery: connected=%v connecting=%v runCancel=%v ws=%v kickErr=%v",
			connected, connecting, runCancel != nil, ws != nil, kickErr)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	closeErr := a.Close(closeCtx)
	closeCancel()
	if closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := a.Connect(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Connect after Close err = %v, want ErrClosed", err)
	}
}

type wechatIssue904ReplyHarness struct {
	adapter      *Adapter
	receipt      string
	firstSeen    chan struct{}
	releaseFirst chan struct{}
	firstOnce    sync.Once
	releaseOnce  sync.Once
	framesMu     sync.Mutex
	frames       []Frame
}

func (h *wechatIssue904ReplyHarness) releaseFirstReply() {
	h.releaseOnce.Do(func() { close(h.releaseFirst) })
}

func (h *wechatIssue904ReplyHarness) framesSnapshot() []Frame {
	h.framesMu.Lock()
	defer h.framesMu.Unlock()
	return append([]Frame(nil), h.frames...)
}

func (h *wechatIssue904ReplyHarness) armWaitHook(t *testing.T, reqID string) <-chan struct{} {
	t.Helper()
	client := h.adapter.currentWS()
	if client == nil {
		t.Fatal("adapter has no active wsClient")
	}
	queued := make(chan struct{})
	var once sync.Once
	client.mu.Lock()
	client.onReplyWait = func(got string) {
		if got == reqID {
			once.Do(func() { close(queued) })
		}
	}
	client.mu.Unlock()
	return queued
}

func (h *wechatIssue904ReplyHarness) assertNoPending(t *testing.T) {
	t.Helper()
	client := h.adapter.currentWS()
	if client == nil {
		return
	}
	client.mu.Lock()
	pending := len(client.pending)
	keys := len(client.pendingKeys)
	client.mu.Unlock()
	if pending != 0 || keys != 0 {
		t.Fatalf("pending state after replies: waiters=%d keys=%d, want 0/0", pending, keys)
	}
}

func newWeChatIssue904ReplyHarness(t *testing.T) *wechatIssue904ReplyHarness {
	t.Helper()
	h := &wechatIssue904ReplyHarness{
		firstSeen:    make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	var responses atomic.Int32
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(frame Frame) bool {
			data, err := jsonx.Marshal(frame)
			if err != nil {
				return false
			}
			return conn.WriteMessage(websocket.TextMessage, data) == nil
		}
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
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}) {
					return
				}
				if !write(Frame{
					Cmd:     cmdCallback,
					Headers: FrameHeaders{ReqID: "cb-904"},
					Body:    jsonx.RawMessage(`{"msgid":"m904","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"text","text":{"content":"/ping"}}`),
				}) {
					return
				}
			case cmdRespondMsg:
				h.framesMu.Lock()
				h.frames = append(h.frames, frame)
				h.framesMu.Unlock()
				if responses.Add(1) == 1 {
					h.firstOnce.Do(func() { close(h.firstSeen) })
					<-h.releaseFirst
				}
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}) {
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(h.releaseFirstReply)
	endpoint := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	a := newWeChatWSTestAdapter(t, endpoint, func(c *Config) {
		c.RequestTimeout = 5 * time.Second
		c.PingInterval = time.Hour
		c.ReconnectDelay = time.Hour
	})
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = a.Close(closeCtx)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	items, err := a.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv callback = %d, %v; want 1 delivery", len(items), err)
	}
	h.adapter = a
	h.receipt = string(items[0].Receipt)
	return h
}

func mustIssue904SendEffect(replyTo string, chat event.Chat, text string) effect.Effect {
	return effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: replyTo,
		Chat:    chat,
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: text}}},
	}
}

func issue904StreamEffect(replyTo string, chat event.Chat, id, text string) effect.Effect {
	return effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: replyTo,
		Chat:    chat,
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
			Stream:   &effect.StreamSpec{ID: id, Seq: 0, Final: false},
		},
	}
}

func replyFrameText(t *testing.T, frame Frame) string {
	t.Helper()
	var body struct {
		MsgType  string `json:"msgtype"`
		Markdown struct {
			Content string `json:"content"`
		} `json:"markdown"`
	}
	if err := jsonx.Unmarshal(frame.Body, &body); err != nil {
		t.Fatalf("decode reply frame body: %v", err)
	}
	if body.MsgType != "markdown" {
		t.Fatalf("reply msgtype = %q, want markdown (body=%s)", body.MsgType, frame.Body)
	}
	return body.Markdown.Content
}

func waitIssue904Signal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitIssue904Err(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

// TestWeChatConcurrentRepliesSameReqIDSerialize904 回归 #904：两个并发被动
// 回复复用同一回调 req_id 时，后发出的回复必须等待前一个回执，不能覆盖 waiter；
// 两者都应成功并各自收到回执，pending 状态清理干净。
func TestWeChatConcurrentRepliesSameReqIDSerialize904(t *testing.T) {
	h := newWeChatIssue904ReplyHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	chat := event.Chat{ID: "g1", IsGroup: true}
	raw1, err := h.adapter.Encode(mustIssue904SendEffect(h.receipt, chat, "one"))
	if err != nil {
		t.Fatalf("Encode first: %v", err)
	}
	raw2, err := h.adapter.Encode(mustIssue904SendEffect(h.receipt, chat, "two"))
	if err != nil {
		t.Fatalf("Encode second: %v", err)
	}
	if raw1.Headers["reply_req_id"] != "cb-904" || raw2.Headers["reply_req_id"] != "cb-904" {
		t.Fatalf("reply req ids = %q/%q, want cb-904", raw1.Headers["reply_req_id"], raw2.Headers["reply_req_id"])
	}
	queued := h.armWaitHook(t, "cb-904")
	res1 := make(chan error, 1)
	go func() {
		_, err := h.adapter.Send(ctx, raw1)
		res1 <- err
	}()
	waitIssue904Signal(t, h.firstSeen, "first reply frame at server")
	res2 := make(chan error, 1)
	go func() {
		_, err := h.adapter.Send(ctx, raw2)
		res2 <- err
	}()
	waitIssue904Signal(t, queued, "second same-req_id reply to queue behind first")
	h.releaseFirstReply()
	if err := waitIssue904Err(t, res1, "first reply result"); err != nil {
		t.Fatalf("first reply err = %v", err)
	}
	if err := waitIssue904Err(t, res2, "second reply result"); err != nil {
		t.Fatalf("second reply err = %v", err)
	}
	frames := h.framesSnapshot()
	if len(frames) != 2 {
		t.Fatalf("reply frames at server = %d, want 2", len(frames))
	}
	for i, frame := range frames {
		if frame.Headers.ReqID != "cb-904" {
			t.Fatalf("frame[%d] req_id = %q, want cb-904", i, frame.Headers.ReqID)
		}
	}
	if got := replyFrameText(t, frames[0]); got != "one" {
		t.Fatalf("first reply content = %q, want one", got)
	}
	if got := replyFrameText(t, frames[1]); got != "two" {
		t.Fatalf("second reply content = %q, want two", got)
	}
	h.assertNoPending(t)
}

// TestWeChatReplyCancellationWhileQueuedSameReqID904 验证等待同一 req_id
// 串行闸门的第二个回复在 ctx 取消后返回 context.Canceled、不发送帧，且不会
// 破坏后续同 req_id 回复（pending/gate 引用计数清理正确）。
func TestWeChatReplyCancellationWhileQueuedSameReqID904(t *testing.T) {
	h := newWeChatIssue904ReplyHarness(t)
	chat := event.Chat{ID: "g1", IsGroup: true}
	raw1, err := h.adapter.Encode(mustIssue904SendEffect(h.receipt, chat, "one"))
	if err != nil {
		t.Fatalf("Encode first: %v", err)
	}
	raw2, err := h.adapter.Encode(mustIssue904SendEffect(h.receipt, chat, "two"))
	if err != nil {
		t.Fatalf("Encode second: %v", err)
	}
	raw3, err := h.adapter.Encode(mustIssue904SendEffect(h.receipt, chat, "three"))
	if err != nil {
		t.Fatalf("Encode third: %v", err)
	}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel1()
	queued := h.armWaitHook(t, "cb-904")
	res1 := make(chan error, 1)
	go func() {
		_, err := h.adapter.Send(ctx1, raw1)
		res1 <- err
	}()
	waitIssue904Signal(t, h.firstSeen, "first reply frame at server")

	ctx2, cancel2 := context.WithCancel(context.Background())
	res2 := make(chan error, 1)
	go func() {
		_, err := h.adapter.Send(ctx2, raw2)
		res2 <- err
	}()
	waitIssue904Signal(t, queued, "second same-req_id reply to queue")
	cancel2()
	err2 := waitIssue904Err(t, res2, "canceled queued reply result")
	if !errors.Is(err2, context.Canceled) {
		t.Fatalf("canceled queued reply err = %v, want context.Canceled", err2)
	}
	if got := len(h.framesSnapshot()); got != 1 {
		t.Fatalf("server frames after canceled queued reply = %d, want 1", got)
	}
	h.releaseFirstReply()
	if err := waitIssue904Err(t, res1, "first reply result"); err != nil {
		t.Fatalf("first reply err = %v", err)
	}
	ctx3, cancel3 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel3()
	res3 := make(chan error, 1)
	go func() {
		_, err := h.adapter.Send(ctx3, raw3)
		res3 <- err
	}()
	if err := waitIssue904Err(t, res3, "third reply after queued cancellation"); err != nil {
		t.Fatalf("third reply err = %v", err)
	}
	frames := h.framesSnapshot()
	if len(frames) != 2 {
		t.Fatalf("server frames = %d, want 2 (first and third)", len(frames))
	}
	if got := replyFrameText(t, frames[0]); got != "one" {
		t.Fatalf("first reply content = %q, want one", got)
	}
	if got := replyFrameText(t, frames[1]); got != "three" {
		t.Fatalf("third reply content = %q, want three", got)
	}
	h.assertNoPending(t)
}

// TestWeChatConcurrentStreamFramesSameReqIDSerialize904 验证流式回复走同一
// wsClient.reply 路径时也按 req_id 串行，不同 stream.id 的并发帧不会覆盖 waiter。
func TestWeChatConcurrentStreamFramesSameReqIDSerialize904(t *testing.T) {
	h := newWeChatIssue904ReplyHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	chat := event.Chat{ID: "g1", IsGroup: true}
	raw1, err := h.adapter.Encode(issue904StreamEffect(h.receipt, chat, "stream-one", "Hello"))
	if err != nil {
		t.Fatalf("Encode stream one: %v", err)
	}
	raw2, err := h.adapter.Encode(issue904StreamEffect(h.receipt, chat, "stream-two", "World"))
	if err != nil {
		t.Fatalf("Encode stream two: %v", err)
	}
	if raw1.Headers["reply_req_id"] != "cb-904" || raw2.Headers["reply_req_id"] != "cb-904" {
		t.Fatalf("stream reply req ids = %q/%q, want cb-904", raw1.Headers["reply_req_id"], raw2.Headers["reply_req_id"])
	}
	queued := h.armWaitHook(t, "cb-904")
	res1 := make(chan error, 1)
	go func() {
		_, err := h.adapter.Send(ctx, raw1)
		res1 <- err
	}()
	waitIssue904Signal(t, h.firstSeen, "first stream frame at server")
	res2 := make(chan error, 1)
	go func() {
		_, err := h.adapter.Send(ctx, raw2)
		res2 <- err
	}()
	waitIssue904Signal(t, queued, "second same-req_id stream frame to queue")
	h.releaseFirstReply()
	if err := waitIssue904Err(t, res1, "first stream result"); err != nil {
		t.Fatalf("first stream err = %v", err)
	}
	if err := waitIssue904Err(t, res2, "second stream result"); err != nil {
		t.Fatalf("second stream err = %v", err)
	}
	frames := h.framesSnapshot()
	if len(frames) != 2 {
		t.Fatalf("stream frames at server = %d, want 2", len(frames))
	}
	ids := map[string]bool{}
	for i, frame := range frames {
		if frame.Headers.ReqID != "cb-904" {
			t.Fatalf("stream frame[%d] req_id = %q, want cb-904", i, frame.Headers.ReqID)
		}
		var body struct {
			MsgType string `json:"msgtype"`
			Stream  struct {
				ID string `json:"id"`
			} `json:"stream"`
		}
		if err := jsonx.Unmarshal(frame.Body, &body); err != nil {
			t.Fatalf("decode stream frame body: %v", err)
		}
		if body.MsgType != "stream" || body.Stream.ID == "" {
			t.Fatalf("stream frame[%d] body = %s", i, frame.Body)
		}
		ids[body.Stream.ID] = true
	}
	if len(ids) != 2 {
		t.Fatalf("distinct stream ids = %d, want 2", len(ids))
	}
	h.assertNoPending(t)
}
