package onebot

// issue903_ws_reliability_test.go 覆盖 #903：WS 写 deadline 超时关闭/重连、
// context 取消打断阻塞写、周期 ping/pong 与读 deadline 半开检测。
// 所有用例在 testing/synctest bubble 内用 fake conn/虚拟时钟确定性执行。

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep/wsfaketest"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newIssue903OneBotAdapter(t *testing.T, apiTimeout time.Duration) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
		Mode:         "forward",
		WSURL:        "ws://127.0.0.1:1",
		APITimeout:   apiTimeout,
		ReconnectMin: time.Second,
		ReconnectMax: time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func startIssue903OneBotReadLoop(t *testing.T, a *Adapter, fake *wsfaketest.Conn) *wsConn {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	a.ctx, a.cancel = ctx, cancel
	c := &wsConn{conn: fake}
	a.forward = c
	a.conns[c] = struct{}{}
	a.mu.Unlock()
	a.wg.Add(1)
	go a.readLoop(c)
	return c
}

func closeIssue903OneBotAdapter(t *testing.T, a *Adapter) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Close(ctx); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func recvIssue903Frame(t *testing.T, ch <-chan wsfaketest.Frame) wsfaketest.Frame {
	t.Helper()
	timer := time.NewTimer(5 * time.Minute)
	defer timer.Stop()
	select {
	case f := <-ch:
		return f
	case <-timer.C:
		t.Fatal("timed out waiting for fake WS write")
		return wsfaketest.Frame{}
	}
}

// TestOneBotWSStalledWriteDeadlineClosesAndReconnects903 验证 #903 AC-1：
// 停滞对端不能无限阻塞 Send/callAPI 的 WriteMessage；APITimeout 到期后返回
// 超时错误、清理 pending、关闭连接并触发 forward 重连；context 取消同样能
// 打断阻塞写。
func TestOneBotWSStalledWriteDeadlineClosesAndReconnects903(t *testing.T) {
	t.Run("SendStalledWriteTimesOutClosesAndReconnects", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903OneBotAdapter(t, 2*time.Second)
			a.heartbeatInterval = time.Hour
			a.heartbeatTimeout = time.Hour
			first := wsfaketest.New()
			second := wsfaketest.New()
			first.SetWriteGate(make(chan struct{}))
			dials := atomic.Int32{}
			a.dialFn = func() (*wsConn, error) {
				dials.Add(1)
				return &wsConn{conn: second}, nil
			}
			var hookOnce sync.Once
			reconnected := make(chan struct{})
			a.afterReadLoopStarted = func() { hookOnce.Do(func() { close(reconnected) }) }
			c1 := startIssue903OneBotReadLoop(t, a, first)
			synctest.Wait()

			cmd := transport.RawCommand{Payload: []byte(`{"action":"send_group_msg","params":{}}`)}
			sendDone := make(chan error, 1)
			go func() {
				_, err := a.Send(context.Background(), cmd)
				sendDone <- err
			}()
			synctest.Wait()
			if first.WriteDeadline().IsZero() {
				t.Fatal("Send did not set a bounded WS write deadline before WriteMessage")
			}
			var sendErr error
			timer := time.NewTimer(5 * time.Minute)
			select {
			case sendErr = <-sendDone:
				timer.Stop()
			case <-timer.C:
				t.Fatal("Send remained blocked past WS write deadline")
			}
			if sendErr == nil || !strings.Contains(sendErr.Error(), "api timeout") {
				t.Fatalf("Send error = %v, want api timeout", sendErr)
			}
			if !errors.Is(sendErr, context.DeadlineExceeded) {
				t.Fatalf("Send error = %v, want context.DeadlineExceeded", sendErr)
			}
			if !first.Closed() {
				t.Fatal("write deadline error did not close stalled connection")
			}
			a.mu.Lock()
			pending := len(a.pending)
			a.mu.Unlock()
			if pending != 0 {
				t.Fatalf("pending requests after timed-out write = %d, want 0", pending)
			}
			select {
			case <-reconnected:
			case <-time.After(30 * time.Second):
				t.Fatal("forward loop did not reconnect after deadline error")
			}
			if dials.Load() != 1 {
				t.Fatalf("reconnect dials = %d, want 1", dials.Load())
			}
			a.mu.Lock()
			forward := a.forward
			a.mu.Unlock()
			if forward == nil || forward == c1 {
				t.Fatalf("forward connection was not replaced after timeout: %v", forward)
			}
			synctest.Wait()
			if second.ReadDeadline().IsZero() {
				t.Fatal("reconnected WS did not arm read deadline")
			}
			closeIssue903OneBotAdapter(t, a)
			if !second.Closed() {
				t.Fatal("Close did not close reconnected WS")
			}
		})
	})

	t.Run("CallAPIStalledWriteTimesOut", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903OneBotAdapter(t, 2*time.Second)
			a.cfg.ReconnectMin = time.Hour
			a.cfg.ReconnectMax = time.Hour
			a.heartbeatInterval = time.Hour
			a.heartbeatTimeout = time.Hour
			fake := wsfaketest.New()
			fake.SetWriteGate(make(chan struct{}))
			startIssue903OneBotReadLoop(t, a, fake)
			synctest.Wait()
			errCh := make(chan error, 1)
			go func() {
				errCh <- a.callAPI(context.Background(), "get_group_info", map[string]any{"group_id": "1"}, nil)
			}()
			synctest.Wait()
			if fake.WriteDeadline().IsZero() {
				t.Fatal("callAPI did not set a bounded WS write deadline")
			}
			timer := time.NewTimer(5 * time.Minute)
			var err error
			select {
			case err = <-errCh:
				timer.Stop()
			case <-timer.C:
				t.Fatal("callAPI remained blocked past WS write deadline")
			}
			if err == nil || !strings.Contains(err.Error(), "api timeout") {
				t.Fatalf("callAPI error = %v, want api timeout", err)
			}
			if !fake.Closed() {
				t.Fatal("callAPI write timeout did not close connection")
			}
			a.mu.Lock()
			pending := len(a.pending)
			a.mu.Unlock()
			if pending != 0 {
				t.Fatalf("pending requests after callAPI timeout = %d, want 0", pending)
			}
			closeIssue903OneBotAdapter(t, a)
		})
	})

	t.Run("CancelInterruptsBlockedWrite", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903OneBotAdapter(t, time.Hour)
			a.cfg.ReconnectMin = time.Hour
			a.cfg.ReconnectMax = time.Hour
			a.heartbeatInterval = time.Hour
			a.heartbeatTimeout = time.Hour
			fake := wsfaketest.New()
			fake.SetWriteGate(make(chan struct{}))
			startIssue903OneBotReadLoop(t, a, fake)
			synctest.Wait()
			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() {
				_, err := a.Send(ctx, transport.RawCommand{Payload: []byte(`{"action":"send_group_msg","params":{}}`)})
				errCh <- err
			}()
			synctest.Wait()
			if fake.WriteDeadline().IsZero() {
				t.Fatal("Send did not bound write deadline while blocked")
			}
			cancel()
			timer := time.NewTimer(5 * time.Second)
			var err error
			select {
			case err = <-errCh:
				timer.Stop()
			case <-timer.C:
				t.Fatal("context cancel did not interrupt blocked WS write")
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Send error = %v, want context.Canceled", err)
			}
			if !fake.Closed() {
				t.Fatal("canceled blocked write did not close connection")
			}
			a.mu.Lock()
			pending := len(a.pending)
			a.mu.Unlock()
			if pending != 0 {
				t.Fatalf("pending requests after cancellation = %d, want 0", pending)
			}
			closeIssue903OneBotAdapter(t, a)
		})
	})
}

// TestOneBotWSHeartbeatHalfOpenAndWriteFailure903 验证 #903 AC-2：
// 周期 ping 与 pong 刷新读 deadline；无 pong 的半开连接在读 deadline 到期后
// 关闭并重连；ping 自身写阻塞也在 APITimeout 后失败并触发重连。
func TestOneBotWSHeartbeatHalfOpenAndWriteFailure903(t *testing.T) {
	t.Run("NoPongReadDeadlineClosesAndReconnects", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903OneBotAdapter(t, 10*time.Second)
			a.heartbeatInterval = 5 * time.Second
			a.heartbeatTimeout = 12 * time.Second
			first := wsfaketest.New()
			second := wsfaketest.New()
			a.dialFn = func() (*wsConn, error) { return &wsConn{conn: second}, nil }
			var hookOnce sync.Once
			reconnected := make(chan struct{})
			a.afterReadLoopStarted = func() { hookOnce.Do(func() { close(reconnected) }) }
			c1 := startIssue903OneBotReadLoop(t, a, first)
			synctest.Wait()

			ping := recvIssue903Frame(t, first.Writes())
			if ping.Type != websocket.PingMessage {
				t.Fatalf("heartbeat frame type = %d, want PingMessage", ping.Type)
			}
			select {
			case <-reconnected:
			case <-time.After(5 * time.Minute):
				t.Fatal("half-open connection was not reconnected after read deadline")
			}
			if !first.Closed() {
				t.Fatal("half-open connection was not closed")
			}
			a.mu.Lock()
			forward := a.forward
			a.mu.Unlock()
			if forward == nil || forward == c1 {
				t.Fatal("half-open connection was not replaced")
			}
			synctest.Wait()
			if second.ReadDeadline().IsZero() {
				t.Fatal("reconnected connection did not arm read deadline")
			}
			closeIssue903OneBotAdapter(t, a)
		})
	})

	t.Run("PongRefreshesReadDeadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903OneBotAdapter(t, 10*time.Second)
			a.cfg.ReconnectMin = time.Hour
			a.cfg.ReconnectMax = time.Hour
			a.heartbeatInterval = 10 * time.Second
			a.heartbeatTimeout = 25 * time.Second
			fake := wsfaketest.New()
			fake.SetAutoPong(true)
			a.dialFn = func() (*wsConn, error) { return nil, errors.New("reconnect disabled in test") }
			startIssue903OneBotReadLoop(t, a, fake)
			synctest.Wait()
			initialDeadline := fake.ReadDeadline()
			if initialDeadline.IsZero() {
				t.Fatal("read deadline was not armed on WS start")
			}

			ping := recvIssue903Frame(t, fake.Writes())
			if ping.Type != websocket.PingMessage {
				t.Fatalf("heartbeat frame type = %d, want PingMessage", ping.Type)
			}
			synctest.Wait()
			if !fake.ReadDeadline().After(initialDeadline) {
				t.Fatalf("pong did not extend read deadline: before=%s after=%s", initialDeadline, fake.ReadDeadline())
			}

			aliveTimer := time.NewTimer(70 * time.Second)
			select {
			case <-fake.ClosedCh():
				aliveTimer.Stop()
				t.Fatal("connection closed while pongs were still arriving")
			case <-aliveTimer.C:
			}
			if fake.Closed() {
				t.Fatal("connection closed despite pong heartbeat")
			}

			fake.SetAutoPong(false)
			deadTimer := time.NewTimer(60 * time.Second)
			select {
			case <-fake.ClosedCh():
				deadTimer.Stop()
			case <-deadTimer.C:
				t.Fatal("missing pong did not close half-open connection via read deadline")
			}
			closeIssue903OneBotAdapter(t, a)
		})
	})

	t.Run("ReverseHalfOpenReadDeadlineClosesConnection", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903OneBotAdapter(t, 10*time.Second)
			a.cfg.Mode = "reverse"
			a.heartbeatInterval = 5 * time.Second
			a.heartbeatTimeout = 12 * time.Second
			fake := wsfaketest.New()
			startIssue903OneBotReadLoop(t, a, fake)
			synctest.Wait()
			ping := recvIssue903Frame(t, fake.Writes())
			if ping.Type != websocket.PingMessage {
				t.Fatalf("heartbeat frame type = %d, want PingMessage", ping.Type)
			}
			closedTimer := time.NewTimer(5 * time.Minute)
			select {
			case <-fake.ClosedCh():
				closedTimer.Stop()
			case <-closedTimer.C:
				t.Fatal("reverse half-open connection was not closed after read deadline")
			}
			synctest.Wait()
			a.mu.Lock()
			conns := len(a.conns)
			a.mu.Unlock()
			if conns != 0 {
				t.Fatalf("reverse connections after read deadline = %d, want 0", conns)
			}
			closeIssue903OneBotAdapter(t, a)
		})
	})

	t.Run("StalledPingWriteDeadlineClosesAndReconnects", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			a := newIssue903OneBotAdapter(t, 2*time.Second)
			a.heartbeatInterval = 5 * time.Second
			a.heartbeatTimeout = time.Minute
			first := wsfaketest.New()
			second := wsfaketest.New()
			first.SetWriteGate(make(chan struct{}))
			a.dialFn = func() (*wsConn, error) { return &wsConn{conn: second}, nil }
			var hookOnce sync.Once
			reconnected := make(chan struct{})
			a.afterReadLoopStarted = func() { hookOnce.Do(func() { close(reconnected) }) }
			c1 := startIssue903OneBotReadLoop(t, a, first)
			select {
			case <-reconnected:
			case <-time.After(5 * time.Minute):
				t.Fatal("stalled ping write did not trigger close/reconnect")
			}
			if first.WriteDeadline().IsZero() {
				t.Fatal("ping write did not set a bounded write deadline")
			}
			if !first.Closed() {
				t.Fatal("stalled ping connection was not closed")
			}
			if elapsed := time.Since(start); elapsed > 30*time.Second {
				t.Fatalf("stalled ping write took %s, want bounded by write deadline", elapsed)
			}
			a.mu.Lock()
			forward := a.forward
			a.mu.Unlock()
			if forward == nil || forward == c1 {
				t.Fatal("stalled ping connection was not replaced")
			}
			closeIssue903OneBotAdapter(t, a)
			if !second.Closed() {
				t.Fatal("Close did not close replacement connection")
			}
		})
	})
}
