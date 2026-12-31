package qq

// issue903_ws_reliability_test.go 覆盖 #903：QQ WS op11 心跳 ACK 跟踪/读
// deadline/heartbeat 写失败关闭连接，以及 Resume 瞬时失败保留 session/seq
// 而显式 close code/op9/READY 仍重置会话。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep/wsfaketest"
)

func newIssue903QQAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.tokenMu.Lock()
	a.token = "tok"
	a.tokenExpiry = time.Now().Add(time.Hour)
	a.tokenMu.Unlock()
	a.wsGatewayURL = func(context.Context) (string, error) { return "ws://fake.invalid/ws", nil }
	return a
}

func issue903HelloFrame(intervalMS int) string {
	return fmt.Sprintf(`{"op":10,"d":{"heartbeat_interval":%d}}`, intervalMS)
}

func recvIssue903QQFrame(t *testing.T, ch <-chan wsfaketest.Frame) wsfaketest.Frame {
	t.Helper()
	timer := time.NewTimer(5 * time.Minute)
	defer timer.Stop()
	select {
	case f := <-ch:
		return f
	case <-timer.C:
		t.Fatal("timed out waiting for fake QQ WS write")
		return wsfaketest.Frame{}
	}
}

func decodeIssue903QQAuth(t *testing.T, f wsfaketest.Frame) wsAuthFrame {
	t.Helper()
	var auth wsAuthFrame
	if err := jsonx.Unmarshal(f.Data, &auth); err != nil {
		t.Fatalf("decode auth frame %q: %v", f.Data, err)
	}
	return auth
}

// TestQQWSHeartbeatAckReadDeadlineAndWriteFailure903 验证 #903 AC-1/AC-2：
// op11 确认心跳并刷新/维持连接；停止 ACK 后 heartbeat ack timeout 关闭连接
// 且保留会话；心跳写阻塞超过写 deadline 时关闭连接并传播错误。
func TestQQWSHeartbeatAckReadDeadlineAndWriteFailure903(t *testing.T) {
	t.Run("AckKeepsAliveThenMissingAckCloses", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903QQAdapter(t)
			fake := wsfaketest.New()
			fake.PushText(issue903HelloFrame(10_000))
			a.wsDial = func(context.Context, string) (wskeep.Conn, error) { return fake, nil }
			session := &wsSession{}
			ready := make(chan struct{})
			done := make(chan error, 1)
			go func() { done <- a.connectWS(context.Background(), session, func() { close(ready) }) }()
			auth := decodeIssue903QQAuth(t, recvIssue903QQFrame(t, fake.Writes()))
			if auth.Op != 2 {
				t.Fatalf("initial auth op = %d, want Identify(2)", auth.Op)
			}
			fake.PushText(`{"op":0,"s":1,"t":"READY","d":{"session_id":"sess-hb"}}`)
			select {
			case <-ready:
			case <-time.After(5 * time.Minute):
				t.Fatal("READY was not processed")
			}
			initialDeadline := fake.ReadDeadline()
			if initialDeadline.IsZero() {
				t.Fatal("read deadline was cleared after READY; want bounded liveness deadline")
			}

			stopResponder := make(chan struct{})
			responderDone := make(chan struct{})
			go func() {
				defer close(responderDone)
				for {
					select {
					case <-stopResponder:
						return
					case f := <-fake.Writes():
						var p wsPayload
						if jsonx.Unmarshal(f.Data, &p) == nil && p.Op == 1 {
							fake.PushText(`{"op":11}`)
						}
					}
				}
			}()

			alive := time.NewTimer(35 * time.Second)
			select {
			case err := <-done:
				alive.Stop()
				t.Fatalf("connectWS ended before ACK was withdrawn: %v", err)
			case <-alive.C:
			}
			synctest.Wait()
			if fake.Closed() {
				t.Fatal("connection closed while op11 heartbeats were arriving")
			}
			if !fake.ReadDeadline().After(initialDeadline) {
				t.Fatalf("op11 heartbeat did not refresh read deadline: initial=%s now=%s", initialDeadline, fake.ReadDeadline())
			}

			close(stopResponder)
			select {
			case <-responderDone:
			case <-time.After(5 * time.Second):
				t.Fatal("fake op11 responder did not stop")
			}
			dead := time.NewTimer(60 * time.Second)
			select {
			case err := <-done:
				dead.Stop()
				if err == nil || !strings.Contains(err.Error(), "ack timeout") {
					t.Fatalf("connectWS error = %v, want heartbeat ack timeout", err)
				}
			case <-dead.C:
				t.Fatal("missing op11 ACK did not close heartbeat connection")
			}
			if !fake.Closed() {
				t.Fatal("heartbeat ack timeout did not close connection")
			}
			if session.id() != "sess-hb" || session.lastSeq() != 1 {
				t.Fatalf("session after ack timeout = %q/%d, want sess-hb/1 preserved", session.id(), session.lastSeq())
			}
		})
	})

	t.Run("HeartbeatWriteTimeoutClosesConnection", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903QQAdapter(t)
			a.wsWriteTimeout = 2 * time.Second
			fake := wsfaketest.New()
			fake.PushText(issue903HelloFrame(10_000))
			a.wsDial = func(context.Context, string) (wskeep.Conn, error) { return fake, nil }
			session := &wsSession{}
			ready := make(chan struct{})
			done := make(chan error, 1)
			go func() { done <- a.connectWS(context.Background(), session, func() { close(ready) }) }()
			auth := decodeIssue903QQAuth(t, recvIssue903QQFrame(t, fake.Writes()))
			if auth.Op != 2 {
				t.Fatalf("initial auth op = %d, want Identify(2)", auth.Op)
			}
			fake.PushText(`{"op":0,"s":1,"t":"READY","d":{"session_id":"sess-write"}}`)
			select {
			case <-ready:
			case <-time.After(5 * time.Minute):
				t.Fatal("READY was not processed")
			}
			fake.SetWriteGate(make(chan struct{}))

			waitErr := time.NewTimer(60 * time.Second)
			var err error
			select {
			case err = <-done:
				waitErr.Stop()
			case <-waitErr.C:
				t.Fatal("stalled heartbeat write did not close connection")
			}
			if err == nil || !strings.Contains(err.Error(), "heartbeat") {
				t.Fatalf("connectWS error = %v, want heartbeat write failure", err)
			}
			if fake.WriteDeadline().IsZero() {
				t.Fatal("heartbeat write did not set a bounded write deadline")
			}
			if !fake.Closed() {
				t.Fatal("heartbeat write failure did not close connection")
			}
			if session.id() != "sess-write" || session.lastSeq() != 1 {
				t.Fatalf("session after heartbeat write failure = %q/%d, want preserved", session.id(), session.lastSeq())
			}
		})
	})

	t.Run("AuthWriteDeadlineBounded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903QQAdapter(t)
			a.wsWriteTimeout = 2 * time.Second
			fake := wsfaketest.New()
			fake.PushText(issue903HelloFrame(60_000))
			fake.SetWriteGate(make(chan struct{}))
			a.wsDial = func(context.Context, string) (wskeep.Conn, error) { return fake, nil }
			session := &wsSession{}
			done := make(chan error, 1)
			go func() { done <- a.connectWS(context.Background(), session, nil) }()
			waitErr := time.NewTimer(30 * time.Second)
			var err error
			select {
			case err = <-done:
				waitErr.Stop()
			case <-waitErr.C:
				t.Fatal("auth write remained blocked past write deadline")
			}
			if err == nil || !wskeep.IsTimeout(err) {
				t.Fatalf("connectWS auth write error = %v, want write deadline timeout", err)
			}
			if fake.WriteDeadline().IsZero() {
				t.Fatal("auth write did not set a bounded write deadline")
			}
			if !fake.Closed() {
				t.Fatal("auth write timeout did not close connection")
			}
		})
	})
}

// TestQQWSResumeTransientFailurePreservesSession903 验证 #903 AC-3：
// Resume 握手期间普通传输错误/读超时/1000/1001/1006 断开必须保留
// session_id/seq，下一次重连继续发送 op6 Resume。
func TestQQWSResumeTransientFailurePreservesSession903(t *testing.T) {
	cases := []struct {
		name string
		fail func(*wsfaketest.Conn)
	}{
		{"TransportError", func(f *wsfaketest.Conn) { f.PushReadError(errors.New("network reset")) }},
		{"ReadTimeout", func(f *wsfaketest.Conn) { f.PushReadError(os.ErrDeadlineExceeded) }},
		{"Close1000", func(f *wsfaketest.Conn) { f.PushReadError(&websocket.CloseError{Code: 1000}) }},
		{"Close1001", func(f *wsfaketest.Conn) { f.PushReadError(&websocket.CloseError{Code: 1001}) }},
		{"Close1006", func(f *wsfaketest.Conn) { f.PushReadError(&websocket.CloseError{Code: 1006}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := newIssue903QQAdapter(t)
				session := &wsSession{}
				session.begin("sess-1", 5)

				first := wsfaketest.New()
				first.PushText(issue903HelloFrame(60_000))
				a.wsDial = func(context.Context, string) (wskeep.Conn, error) { return first, nil }
				firstDone := make(chan error, 1)
				go func() { firstDone <- a.connectWS(context.Background(), session, nil) }()
				firstAuth := decodeIssue903QQAuth(t, recvIssue903QQFrame(t, first.Writes()))
				if firstAuth.Op != 6 || firstAuth.D.SessionID != "sess-1" || firstAuth.D.Seq != 5 {
					t.Fatalf("first auth = %+v, want Resume sess-1/5", firstAuth)
				}
				tc.fail(first)
				select {
				case err := <-firstDone:
					if err == nil {
						t.Fatal("first connectWS should fail")
					}
				case <-time.After(30 * time.Second):
					t.Fatal("first connectWS did not return after resume failure")
				}
				if session.id() != "sess-1" || session.lastSeq() != 5 {
					t.Fatalf("session after transient resume failure = %q/%d, want sess-1/5 preserved", session.id(), session.lastSeq())
				}

				second := wsfaketest.New()
				second.PushText(issue903HelloFrame(60_000))
				a.wsDial = func(context.Context, string) (wskeep.Conn, error) { return second, nil }
				secondDone := make(chan error, 1)
				go func() { secondDone <- a.connectWS(context.Background(), session, nil) }()
				secondAuth := decodeIssue903QQAuth(t, recvIssue903QQFrame(t, second.Writes()))
				if secondAuth.Op != 6 || secondAuth.D.SessionID != "sess-1" || secondAuth.D.Seq != 5 {
					t.Fatalf("next reconnect auth = %+v, want op6 Resume sess-1/5", secondAuth)
				}
				second.PushText(`{"op":7}`)
				select {
				case err := <-secondDone:
					if err == nil {
						t.Fatal("second connectWS should end with op7 reconnect error")
					}
				case <-time.After(30 * time.Second):
					t.Fatal("second connectWS did not return after op7")
				}
			})
		})
	}
}

// TestQQWSResumeExplicitFailuresResetSession903 验证 #903 AC-3：
// 显式不可重试 close code / op9 丢弃旧会话（下次 Identify），READY 用服务端
// 新 session 重建并清除旧 session/seq。
func TestQQWSResumeExplicitFailuresResetSession903(t *testing.T) {
	t.Run("NonRetryableCloseResets", func(t *testing.T) {
		for _, code := range []int{4006, 4007, 4900, 4913} {
			t.Run(fmt.Sprintf("close-%d", code), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := newIssue903QQAdapter(t)
					session := &wsSession{}
					session.begin("sess-old", 5)
					fake := wsfaketest.New()
					fake.PushText(issue903HelloFrame(60_000))
					a.wsDial = func(context.Context, string) (wskeep.Conn, error) { return fake, nil }
					done := make(chan error, 1)
					go func() { done <- a.connectWS(context.Background(), session, nil) }()
					auth := decodeIssue903QQAuth(t, recvIssue903QQFrame(t, fake.Writes()))
					if auth.Op != 6 {
						t.Fatalf("auth op = %d, want Resume(6)", auth.Op)
					}
					fake.PushReadError(&websocket.CloseError{Code: code})
					select {
					case err := <-done:
						if err == nil {
							t.Fatal("connectWS should return close error")
						}
					case <-time.After(30 * time.Second):
						t.Fatal("connectWS did not return after close")
					}
					if session.id() != "" || session.lastSeq() != 0 {
						t.Fatalf("session after close %d = %q/%d, want reset", code, session.id(), session.lastSeq())
					}

					next := wsfaketest.New()
					next.PushText(issue903HelloFrame(60_000))
					a.wsDial = func(context.Context, string) (wskeep.Conn, error) { return next, nil }
					nextDone := make(chan error, 1)
					go func() { nextDone <- a.connectWS(context.Background(), session, nil) }()
					nextAuth := decodeIssue903QQAuth(t, recvIssue903QQFrame(t, next.Writes()))
					if nextAuth.Op != 2 {
						t.Fatalf("auth after reset = %+v, want Identify(2)", nextAuth)
					}
					next.PushText(`{"op":7}`)
					select {
					case <-nextDone:
					case <-time.After(30 * time.Second):
						t.Fatal("next connectWS did not return")
					}
				})
			})
		}
	})

	t.Run("Op9ResetsDuringResume", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903QQAdapter(t)
			session := &wsSession{}
			session.begin("sess-old", 5)
			fake := wsfaketest.New()
			fake.PushText(issue903HelloFrame(60_000))
			a.wsDial = func(context.Context, string) (wskeep.Conn, error) { return fake, nil }
			done := make(chan error, 1)
			go func() { done <- a.connectWS(context.Background(), session, nil) }()
			auth := decodeIssue903QQAuth(t, recvIssue903QQFrame(t, fake.Writes()))
			if auth.Op != 6 {
				t.Fatalf("auth op = %d, want Resume(6)", auth.Op)
			}
			fake.PushText(`{"op":9}`)
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "invalid session") {
					t.Fatalf("connectWS error = %v, want invalid session", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("connectWS did not return after op9")
			}
			if session.id() != "" || session.lastSeq() != 0 {
				t.Fatalf("session after op9 = %q/%d, want reset", session.id(), session.lastSeq())
			}
		})
	})

	t.Run("ReadyReplacesOldSession", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newIssue903QQAdapter(t)
			session := &wsSession{}
			session.begin("sess-old", 5)
			fake := wsfaketest.New()
			fake.PushText(issue903HelloFrame(60_000))
			a.wsDial = func(context.Context, string) (wskeep.Conn, error) { return fake, nil }
			done := make(chan error, 1)
			go func() { done <- a.connectWS(context.Background(), session, nil) }()
			auth := decodeIssue903QQAuth(t, recvIssue903QQFrame(t, fake.Writes()))
			if auth.Op != 6 {
				t.Fatalf("auth op = %d, want Resume(6)", auth.Op)
			}
			fake.PushText(`{"op":0,"s":1,"t":"READY","d":{"session_id":"sess-new"}}`)
			fake.PushText(`{"op":7}`)
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("connectWS did not return after READY/op7")
			}
			if session.id() != "sess-new" || session.lastSeq() != 1 {
				t.Fatalf("session after READY = %q/%d, want sess-new/1", session.id(), session.lastSeq())
			}
		})
	})
}
