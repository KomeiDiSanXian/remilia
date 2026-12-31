package satori

// issue903_ws_reliability_test.go 覆盖 #903：Satori WS 的周期 ping、pong 刷新
// 读 deadline、半开连接重连，以及协议 PING(op1) 响应写 deadline 失败关闭重连。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep/wsfaketest"
)

func newIssue903SatoriAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL:    "http://127.0.0.1:1",
		Token:        "tok",
		ReconnectMin: time.Second,
		ReconnectMax: time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func startIssue903SatoriReadLoop(t *testing.T, a *Adapter, fake *wsfaketest.Conn) *wsConn {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	a.ctx, a.cancel = ctx, cancel
	c := &wsConn{conn: fake}
	a.conn = c
	a.mu.Unlock()
	a.wg.Add(1)
	go a.readLoop(c)
	return c
}

func closeIssue903SatoriAdapter(t *testing.T, a *Adapter) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Close(ctx); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func recvIssue903SatoriFrame(t *testing.T, ch <-chan wsfaketest.Frame) wsfaketest.Frame {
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

// TestSatoriWSHeartbeatHalfOpenAndPongRefresh903 验证 #903 AC-2：Satori 周期
// ping、pong 刷新读 deadline；半开连接在读 deadline 到期后关闭重连。
func TestSatoriWSHeartbeatHalfOpenAndPongRefresh903(t *testing.T) {
	t.Run("HalfOpenReadDeadlineClosesAndReconnects", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903SatoriAdapter(t)
			a.heartbeatInterval = 5 * time.Second
			a.heartbeatTimeout = 12 * time.Second
			first := wsfaketest.New()
			second := wsfaketest.New()
			a.dialFn = func() (*wsConn, error) { return &wsConn{conn: second}, nil }
			var hookOnce sync.Once
			reconnected := make(chan struct{})
			a.afterReadLoop = func() { hookOnce.Do(func() { close(reconnected) }) }
			c1 := startIssue903SatoriReadLoop(t, a, first)
			synctest.Wait()

			ping := recvIssue903SatoriFrame(t, first.Writes())
			if ping.Type != websocket.PingMessage {
				t.Fatalf("heartbeat frame type = %d, want PingMessage", ping.Type)
			}
			select {
			case <-reconnected:
			case <-time.After(5 * time.Minute):
				t.Fatal("half-open Satori WS was not reconnected after read deadline")
			}
			if !first.Closed() {
				t.Fatal("half-open Satori WS was not closed")
			}
			a.mu.Lock()
			current := a.conn
			a.mu.Unlock()
			if current == c1 {
				t.Fatal("half-open Satori WS was not replaced")
			}
			synctest.Wait()
			if second.ReadDeadline().IsZero() {
				t.Fatal("reconnected Satori WS did not arm read deadline")
			}
			closeIssue903SatoriAdapter(t, a)
			if !second.Closed() {
				t.Fatal("Close did not close reconnected Satori WS")
			}
		})
	})

	t.Run("PongRefreshesReadDeadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903SatoriAdapter(t)
			a.cfg.ReconnectMin = time.Hour
			a.cfg.ReconnectMax = time.Hour
			a.heartbeatInterval = 10 * time.Second
			a.heartbeatTimeout = 25 * time.Second
			fake := wsfaketest.New()
			fake.SetAutoPong(true)
			a.dialFn = func() (*wsConn, error) { return nil, errors.New("reconnect disabled") }
			startIssue903SatoriReadLoop(t, a, fake)
			synctest.Wait()
			initialDeadline := fake.ReadDeadline()
			if initialDeadline.IsZero() {
				t.Fatal("read deadline was not armed on Satori WS start")
			}

			ping := recvIssue903SatoriFrame(t, fake.Writes())
			if ping.Type != websocket.PingMessage {
				t.Fatalf("heartbeat frame type = %d, want PingMessage", ping.Type)
			}
			synctest.Wait()
			if !fake.ReadDeadline().After(initialDeadline) {
				t.Fatalf("pong did not extend Satori read deadline: before=%s after=%s", initialDeadline, fake.ReadDeadline())
			}

			aliveTimer := time.NewTimer(70 * time.Second)
			select {
			case <-fake.ClosedCh():
				aliveTimer.Stop()
				t.Fatal("Satori WS closed while pongs were still arriving")
			case <-aliveTimer.C:
			}
			if fake.Closed() {
				t.Fatal("Satori WS closed despite pong heartbeat")
			}

			fake.SetAutoPong(false)
			deadTimer := time.NewTimer(60 * time.Second)
			select {
			case <-fake.ClosedCh():
				deadTimer.Stop()
			case <-deadTimer.C:
				t.Fatal("missing pong did not close half-open Satori WS via read deadline")
			}
			closeIssue903SatoriAdapter(t, a)
		})
	})
}

// TestSatoriWSPongWriteDeadlineClosesAndReconnects903 验证 #903 AC-1/AC-2：
// 处理服务端 op1 PING 写 op2 响应时同样受写 deadline 约束；写停滞会关闭连接
// 并触发重连。
func TestSatoriWSPongWriteDeadlineClosesAndReconnects903(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newIssue903SatoriAdapter(t)
		a.heartbeatInterval = time.Hour
		a.heartbeatTimeout = time.Minute
		a.writeTimeout = 2 * time.Second
		first := wsfaketest.New()
		second := wsfaketest.New()
		first.SetWriteGate(make(chan struct{}))
		a.dialFn = func() (*wsConn, error) { return &wsConn{conn: second}, nil }
		var hookOnce sync.Once
		reconnected := make(chan struct{})
		a.afterReadLoop = func() { hookOnce.Do(func() { close(reconnected) }) }
		c1 := startIssue903SatoriReadLoop(t, a, first)
		synctest.Wait()

		first.PushText(`{"op":1}`)
		select {
		case <-reconnected:
		case <-time.After(5 * time.Minute):
			t.Fatal("stalled Satori op2 pong write did not trigger close/reconnect")
		}
		if first.WriteDeadline().IsZero() {
			t.Fatal("Satori op2 pong write did not set a bounded write deadline")
		}
		if !first.Closed() {
			t.Fatal("stalled Satori pong connection was not closed")
		}
		a.mu.Lock()
		current := a.conn
		a.mu.Unlock()
		if current == c1 {
			t.Fatal("stalled Satori pong connection was not replaced")
		}
		closeIssue903SatoriAdapter(t, a)
		if !second.Closed() {
			t.Fatal("Close did not close replacement Satori WS")
		}
	})
}
