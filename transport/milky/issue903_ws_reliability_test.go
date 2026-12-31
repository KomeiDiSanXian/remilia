package milky

// issue903_ws_reliability_test.go 覆盖 #903：Milky WS 的周期 ping、pong 刷新
// 读 deadline、半开连接重连以及 ping 写 deadline 失败后的关闭/重连。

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

func newIssue903MilkyAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "milky", Account: "10001"},
		BaseURL:      "http://127.0.0.1:1",
		ReconnectMin: time.Second,
		ReconnectMax: time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func startIssue903MilkyReadLoop(t *testing.T, a *Adapter, fake *wsfaketest.Conn) *wsConn {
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

func closeIssue903MilkyAdapter(t *testing.T, a *Adapter) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Close(ctx); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func recvIssue903MilkyFrame(t *testing.T, ch <-chan wsfaketest.Frame) wsfaketest.Frame {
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

// TestMilkyWSHeartbeatHalfOpenAndPongRefresh903 验证 #903 AC-2：Milky 发送
// WS ping、pong 刷新读 deadline；无 pong 的半开连接经读 deadline 关闭并重连。
func TestMilkyWSHeartbeatHalfOpenAndPongRefresh903(t *testing.T) {
	t.Run("HalfOpenReadDeadlineClosesAndReconnects", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903MilkyAdapter(t)
			a.heartbeatInterval = 5 * time.Second
			a.heartbeatTimeout = 12 * time.Second
			first := wsfaketest.New()
			second := wsfaketest.New()
			a.dialFn = func() (*wsConn, error) { return &wsConn{conn: second}, nil }
			var hookOnce sync.Once
			reconnected := make(chan struct{})
			a.afterReadLoop = func() { hookOnce.Do(func() { close(reconnected) }) }
			c1 := startIssue903MilkyReadLoop(t, a, first)
			synctest.Wait()

			ping := recvIssue903MilkyFrame(t, first.Writes())
			if ping.Type != websocket.PingMessage {
				t.Fatalf("heartbeat frame type = %d, want PingMessage", ping.Type)
			}
			select {
			case <-reconnected:
			case <-time.After(5 * time.Minute):
				t.Fatal("half-open Milky WS was not reconnected after read deadline")
			}
			if !first.Closed() {
				t.Fatal("half-open Milky WS was not closed")
			}
			a.mu.Lock()
			current := a.conn
			a.mu.Unlock()
			if current == c1 {
				t.Fatal("half-open Milky WS was not replaced")
			}
			synctest.Wait()
			if second.ReadDeadline().IsZero() {
				t.Fatal("reconnected Milky WS did not arm read deadline")
			}
			closeIssue903MilkyAdapter(t, a)
			if !second.Closed() {
				t.Fatal("Close did not close reconnected Milky WS")
			}
		})
	})

	t.Run("PongRefreshesReadDeadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903MilkyAdapter(t)
			a.cfg.ReconnectMin = time.Hour
			a.cfg.ReconnectMax = time.Hour
			a.heartbeatInterval = 10 * time.Second
			a.heartbeatTimeout = 25 * time.Second
			fake := wsfaketest.New()
			fake.SetAutoPong(true)
			a.dialFn = func() (*wsConn, error) { return nil, errors.New("reconnect disabled") }
			startIssue903MilkyReadLoop(t, a, fake)
			synctest.Wait()
			initialDeadline := fake.ReadDeadline()
			if initialDeadline.IsZero() {
				t.Fatal("read deadline was not armed on Milky WS start")
			}

			ping := recvIssue903MilkyFrame(t, fake.Writes())
			if ping.Type != websocket.PingMessage {
				t.Fatalf("heartbeat frame type = %d, want PingMessage", ping.Type)
			}
			synctest.Wait()
			if !fake.ReadDeadline().After(initialDeadline) {
				t.Fatalf("pong did not extend Milky read deadline: before=%s after=%s", initialDeadline, fake.ReadDeadline())
			}

			aliveTimer := time.NewTimer(70 * time.Second)
			select {
			case <-fake.ClosedCh():
				aliveTimer.Stop()
				t.Fatal("Milky WS closed while pongs were still arriving")
			case <-aliveTimer.C:
			}
			if fake.Closed() {
				t.Fatal("Milky WS closed despite pong heartbeat")
			}

			fake.SetAutoPong(false)
			deadTimer := time.NewTimer(60 * time.Second)
			select {
			case <-fake.ClosedCh():
				deadTimer.Stop()
			case <-deadTimer.C:
				t.Fatal("missing pong did not close half-open Milky WS via read deadline")
			}
			closeIssue903MilkyAdapter(t, a)
		})
	})
}

// TestMilkyWSPingWriteTimeoutClosesAndReconnects903 验证 #903 AC-1/AC-2：
// ping 写入自身受写 deadline 约束，停滞时关闭连接并触发重连。
func TestMilkyWSPingWriteTimeoutClosesAndReconnects903(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newIssue903MilkyAdapter(t)
		a.heartbeatInterval = 5 * time.Second
		a.heartbeatTimeout = time.Minute
		a.writeTimeout = 2 * time.Second
		first := wsfaketest.New()
		second := wsfaketest.New()
		first.SetWriteGate(make(chan struct{}))
		a.dialFn = func() (*wsConn, error) { return &wsConn{conn: second}, nil }
		var hookOnce sync.Once
		reconnected := make(chan struct{})
		a.afterReadLoop = func() { hookOnce.Do(func() { close(reconnected) }) }
		c1 := startIssue903MilkyReadLoop(t, a, first)
		select {
		case <-reconnected:
		case <-time.After(5 * time.Minute):
			t.Fatal("stalled Milky ping write did not trigger close/reconnect")
		}
		if first.WriteDeadline().IsZero() {
			t.Fatal("Milky ping write did not set a bounded write deadline")
		}
		if !first.Closed() {
			t.Fatal("stalled Milky ping connection was not closed")
		}
		a.mu.Lock()
		current := a.conn
		a.mu.Unlock()
		if current == c1 {
			t.Fatal("stalled Milky ping connection was not replaced")
		}
		closeIssue903MilkyAdapter(t, a)
		if !second.Closed() {
			t.Fatal("Close did not close replacement Milky WS")
		}
	})
}
