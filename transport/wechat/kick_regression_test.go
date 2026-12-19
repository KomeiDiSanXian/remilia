package wechat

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

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// startKickWSServer 启动模拟企业微信长连接：首个连接在订阅后发送
// disconnected_event 并断线；后续连接在订阅后推送一条普通消息。
// kickAfter 非 nil 时在订阅确认后等待它关闭再发送踢下线事件（#267：runtime
// 已消费适配器健康信号，测试需要先观察 kick 前的 ready 状态，不能靠时序竞争）。
func startKickWSServer(t *testing.T, kickAfter <-chan struct{}) (endpoint string, kicked <-chan struct{}) {
	t.Helper()
	upgrader := websocket.Upgrader{}
	kickedCh := make(chan struct{})
	var kickedOnce sync.Once
	var connections atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(frame Frame) error {
			data, err := jsonx.Marshal(frame)
			if err != nil {
				return err
			}
			return conn.WriteMessage(websocket.TextMessage, data)
		}
		n := connections.Add(1)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame Frame
			if err := jsonx.Unmarshal(data, &frame); err != nil {
				continue
			}
			if frame.Cmd != cmdSubscribe {
				continue
			}
			if err := write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}); err != nil {
				return
			}
			if n == 1 {
				if kickAfter != nil {
					select {
					case <-kickAfter:
					case <-t.Context().Done():
						return
					}
				}
				_ = write(Frame{
					Cmd:     cmdEventCallback,
					Headers: FrameHeaders{ReqID: "kick-1"},
					Body:    jsonx.RawMessage(`{"msgtype":"event","event":{"event_type":"disconnected_event"}}`),
				})
				kickedOnce.Do(func() { close(kickedCh) })
				_ = conn.Close()
				return
			}
			_ = write(Frame{
				Cmd:     cmdCallback,
				Headers: FrameHeaders{ReqID: "cb-reconnect"},
				Body:    jsonx.RawMessage(`{"msgid":"m2","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"text","text":{"content":"after reconnect"}}`),
			})
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws", kickedCh
}

func newKickTestAdapter(t *testing.T, endpoint string) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:  identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:    "bot",
		Mode:     ModeWS,
		Secret:   "secret",
		Endpoint: endpoint,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestWeChatKickedMarksSourceUnhealthyAndAllowsReconnect 回归 #375：
// disconnected_event 必须清理 connected/ws 状态、让 Recv 返回非 context 的健康错误、
// 让 runtime 将 source 标为不健康并反映到 Ready()/Health()，且 Connect 可无需重启重连。
func TestWeChatKickedMarksSourceUnhealthyAndAllowsReconnect(t *testing.T) {
	t.Run("adapter recv and reconnect", func(t *testing.T) {
		allowKick := make(chan struct{})
		var kickOnce sync.Once
		releaseKick := func() { kickOnce.Do(func() { close(allowKick) }) }
		t.Cleanup(releaseKick)
		endpoint, kicked := startKickWSServer(t, allowKick)
		a := newKickTestAdapter(t, endpoint)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("initial Connect: %v", err)
		}
		t.Cleanup(func() { _ = a.Close(context.Background()) })
		// 先确认初始连接成功建立，再放行服务端踢下线事件，避免 kick 在 Connect
		// 返回 ready 前到达导致 context canceled 偶发失败（#522）。
		releaseKick()
		<-kicked

		recvCtx, recvCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer recvCancel()
		_, err := a.Recv(recvCtx)
		if err == nil {
			t.Fatal("Recv after kick returned nil error")
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Fatalf("Recv after kick masked as context error: %v", err)
		}
		if !errors.Is(err, ErrKicked) {
			t.Fatalf("Recv after kick err = %v, want ErrKicked", err)
		}
		a.mu.Lock()
		ws, connected, kickedFlag := a.ws, a.connected, a.kicked
		a.mu.Unlock()
		if ws != nil || connected || !kickedFlag {
			t.Fatalf("state after kick: ws=%v connected=%v kicked=%v, want nil/false/true", ws != nil, connected, kickedFlag)
		}
		if last := a.LastError(); !errors.Is(last, ErrKicked) {
			t.Fatalf("LastError = %v, want ErrKicked", last)
		}
		if a.LastErrorAt().IsZero() {
			t.Fatal("LastErrorAt is zero after kick")
		}

		if err := a.Connect(ctx); err != nil {
			t.Fatalf("reconnect Connect: %v", err)
		}
		if a.Kicked() {
			t.Fatal("adapter still reports kicked after reconnect")
		}
		reconnectCtx, reconnectCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer reconnectCancel()
		items, err := a.Recv(reconnectCtx)
		if err != nil {
			t.Fatalf("Recv after reconnect: %v", err)
		}
		if len(items) != 1 {
			t.Fatalf("Recv after reconnect = %d deliveries, want 1", len(items))
		}
		ev, err := a.Decode(items[0])
		if err != nil {
			t.Fatalf("Decode after reconnect: %v", err)
		}
		if ev.Chat.ID != "g1" || event.Content(ev) != "after reconnect" {
			t.Fatalf("reconnected event = %+v", ev)
		}
	})

	t.Run("runtime marks source unhealthy", func(t *testing.T) {
		allowKick := make(chan struct{})
		var kickOnce sync.Once
		releaseKick := func() { kickOnce.Do(func() { close(allowKick) }) }
		t.Cleanup(releaseKick)
		endpoint, kicked := startKickWSServer(t, allowKick)
		a := newKickTestAdapter(t, endpoint)
		errCh := make(chan error, 8)
		rt, err := runtime.New(runtime.Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
			Sources: []transport.Source{a},
			Codec:   a,
			Sink:    a,
			Spool:   spool.NewMemory(),
			Handler: runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
			OnError: func(err error) {
				select {
				case errCh <- err:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("runtime.Start: %v", err)
		}
		t.Cleanup(func() { _ = rt.Stop(context.Background()) })
		if !rt.Ready() {
			t.Fatalf("runtime not ready before kick: %+v", rt.Health())
		}
		// #267：runtime 会实时消费适配器健康信号，先确认 kick 前 ready，
		// 再由测试显式放行踢下线事件，避免事件早于断言到达造成时序竞争。
		releaseKick()
		<-kicked

		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		var healthErr error
	waitErr:
		for {
			select {
			case err := <-errCh:
				if errors.Is(err, ErrKicked) || strings.Contains(err.Error(), ErrKicked.Error()) {
					healthErr = err
					break waitErr
				}
			case <-timer.C:
				t.Fatal("runtime did not report kicked source error")
			}
		}
		if healthErr == nil {
			t.Fatal("missing runtime kick error")
		}
		if rt.Ready() {
			t.Fatalf("runtime still ready after kick: %+v", rt.Health())
		}
		health := rt.Health()
		if health.Ready || health.Reason == "" || !strings.Contains(health.LastError, "kicked") {
			t.Fatalf("runtime health = %+v, want unready with kick error", health)
		}
		a.mu.Lock()
		ws, connected, kickedFlag := a.ws, a.connected, a.kicked
		a.mu.Unlock()
		if ws != nil || connected || !kickedFlag {
			t.Fatalf("adapter state after runtime kick: ws=%v connected=%v kicked=%v", ws != nil, connected, kickedFlag)
		}
	})
}
