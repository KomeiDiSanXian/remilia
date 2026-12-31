package qq

// issue904_lifecycle_test.go 覆盖 #904：QQ Connect 在 Close 之后必须拒绝、
// 并发 Connect 只能产生单个 listener/session、Close 总能拆除当前会话，以及
// WS setup 对调用方取消的响应。

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep"
	"github.com/KomeiDiSanXian/remilia/v2/internal/wskeep/wsfaketest"
)

func newIssue904QQWebhookAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func newIssue904QQWSAdapter(t *testing.T) *Adapter {
	t.Helper()
	now := time.Unix(1700000000, 0)
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.tokenMu.Lock()
	a.token = "tok"
	a.tokenExpiry = now.Add(time.Hour)
	a.tokenMu.Unlock()
	a.wsGatewayURL = func(context.Context) (string, error) { return "ws://issue904.fake/ws", nil }
	return a
}

func issue904ReadyFakeConn() *wsfaketest.Conn {
	fake := wsfaketest.New()
	fake.PushText(`{"op":10,"d":{"heartbeat_interval":60000}}`)
	var readyOnce sync.Once
	fake.SetWriteHook(func(_ int, data []byte) error {
		var p wsPayload
		if jsonx.Unmarshal(data, &p) == nil && (p.Op == 2 || p.Op == 6) {
			readyOnce.Do(func() {
				fake.PushText(`{"op":0,"s":1,"t":"READY","d":{"session_id":"sess-904"}}`)
			})
		}
		return nil
	})
	return fake
}

// TestQQConnectAfterCloseRejected904 回归 #904：webhook 与 WS 模式在 Close 后
// 调用 Connect 必须返回 ErrClosed，且不得再监听端口、拨号或创建会话。
func TestQQConnectAfterCloseRejected904(t *testing.T) {
	t.Run("Webhook", func(t *testing.T) {
		a := newIssue904QQWebhookAdapter(t)
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if err := a.Connect(context.Background()); !errors.Is(err, ErrClosed) {
			t.Fatalf("Connect after Close err = %v, want ErrClosed", err)
		}
		if addr := a.Addr(); addr != "" {
			t.Fatalf("Addr after rejected Connect = %q, want empty", addr)
		}
	})

	t.Run("WebSocket", func(t *testing.T) {
		a := newIssue904QQWSAdapter(t)
		var dials atomic.Int32
		a.wsDial = func(context.Context, string) (wskeep.Conn, error) {
			dials.Add(1)
			return issue904ReadyFakeConn(), nil
		}
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := a.Connect(context.Background()); !errors.Is(err, ErrClosed) {
			t.Fatalf("Connect after Close err = %v, want ErrClosed", err)
		}
		if got := dials.Load(); got != 0 {
			t.Fatalf("WS dials after Close = %d, want 0", got)
		}
		a.mu.Lock()
		wsCancel, wsDone := a.wsCancel, a.wsDone
		a.mu.Unlock()
		if wsCancel != nil || wsDone != nil {
			t.Fatalf("WS state after rejected Connect: cancel=%v done=%v, want nil/nil", wsCancel != nil, wsDone != nil)
		}
	})
}

// TestQQConcurrentConnectYieldsSingleSession904 验证并发 Connect 只有一个成功，
// 其余返回 already connected；Close 拆除该 listener/session，之后 Connect 拒绝。
func TestQQConcurrentConnectYieldsSingleSession904(t *testing.T) {
	t.Run("Webhook", func(t *testing.T) {
		a := newIssue904QQWebhookAdapter(t)
		const n = 8
		start := make(chan struct{})
		results := make(chan error, n)
		for range n {
			go func() {
				<-start
				results <- a.Connect(context.Background())
			}()
		}
		close(start)
		successes := 0
		for range n {
			err := <-results
			if err == nil {
				successes++
				continue
			}
			if !strings.Contains(err.Error(), "already connected") {
				t.Fatalf("concurrent Connect err = %v, want already connected", err)
			}
		}
		if successes != 1 {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = a.Close(closeCtx)
			cancel()
			t.Fatalf("concurrent Connect successes = %d, want 1", successes)
		}
		addr := a.Addr()
		if addr == "" {
			t.Fatal("successful Connect did not expose listener address")
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := a.Close(closeCtx)
		cancel()
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
		if a.Addr() != "" {
			t.Fatal("Addr not cleared after Close")
		}
		conn, dialErr := net.DialTimeout("tcp", addr, time.Second)
		if dialErr == nil {
			_ = conn.Close()
			t.Fatalf("listener %s still accepting connections after Close", addr)
		}
		if err := a.Connect(context.Background()); !errors.Is(err, ErrClosed) {
			t.Fatalf("Connect after Close err = %v, want ErrClosed", err)
		}
	})

	t.Run("WebSocket", func(t *testing.T) {
		a := newIssue904QQWSAdapter(t)
		var (
			dials    atomic.Int32
			connsMu  sync.Mutex
			conns    []*wsfaketest.Conn
			closeCon = func() {
				for _, c := range conns[:] {
					_ = c.Close()
				}
			}
		)
		a.wsDial = func(context.Context, string) (wskeep.Conn, error) {
			dials.Add(1)
			fake := issue904ReadyFakeConn()
			connsMu.Lock()
			conns = append(conns, fake)
			connsMu.Unlock()
			return fake, nil
		}
		const n = 8
		start := make(chan struct{})
		results := make(chan error, n)
		for range n {
			go func() {
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				results <- a.Connect(ctx)
			}()
		}
		close(start)
		successes := 0
		for range n {
			err := <-results
			if err == nil {
				successes++
				continue
			}
			if !strings.Contains(err.Error(), "already connected") {
				closeCon()
				_ = a.Close(context.Background())
				t.Fatalf("concurrent Connect err = %v, want already connected", err)
			}
		}
		if successes != 1 {
			closeCon()
			_ = a.Close(context.Background())
			t.Fatalf("concurrent Connect successes = %d, want 1", successes)
		}
		if got := dials.Load(); got != 1 {
			closeCon()
			_ = a.Close(context.Background())
			t.Fatalf("WS dials = %d, want 1 active session", got)
		}
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = a.Close(closeCtx)
		})
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := a.Close(closeCtx)
		cancel()
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
		if a.GatewayHealthy() {
			t.Fatal("GatewayHealthy true after Close")
		}
		connsMu.Lock()
		if len(conns) != 1 {
			connsMu.Unlock()
			t.Fatalf("tracked WS connections = %d, want 1", len(conns))
		}
		fake := conns[0]
		connsMu.Unlock()
		select {
		case <-fake.ClosedCh():
		default:
			t.Fatal("Close did not close the active WS connection")
		}
		a.mu.Lock()
		wsCancel, wsDone := a.wsCancel, a.wsDone
		a.mu.Unlock()
		a.wsMu.Lock()
		session, conn := a.wsSession, a.wsConn
		a.wsMu.Unlock()
		if wsCancel != nil || wsDone != nil || session != nil || conn != nil {
			t.Fatalf("state after Close: cancel=%v done=%v session=%v conn=%v",
				wsCancel != nil, wsDone != nil, session != nil, conn != nil)
		}
		if err := a.Connect(context.Background()); !errors.Is(err, ErrClosed) {
			t.Fatalf("Connect after Close err = %v, want ErrClosed", err)
		}
	})
}

type blockingTokenRoundTripper904 struct {
	seen chan struct{}
	once sync.Once
}

func (rt *blockingTokenRoundTripper904) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.once.Do(func() { close(rt.seen) })
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// TestQQWSConnectHonorsCancellationDuringSetup904 验证 WS Connect 在 token setup
// 阻塞时响应调用方取消，并清理 wsCancel/wsDone，不遗留后台循环。
func TestQQWSConnectHonorsCancellationDuringSetup904(t *testing.T) {
	now := time.Unix(1700000000, 0)
	rt := &blockingTokenRoundTripper904{seen: make(chan struct{})}
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		Mode:       "ws",
		Now:        func() time.Time { return now },
		HTTPClient: &http.Client{Transport: rt},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var gatewayCalls atomic.Int32
	a.wsGatewayURL = func(context.Context) (string, error) {
		gatewayCalls.Add(1)
		return "", io.EOF
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- a.Connect(ctx) }()
	select {
	case <-rt.seen:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("Connect did not reach token setup")
	}
	cancel()
	select {
	case err := <-result:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("Connect err = %v, want wrapped context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not return after cancellation")
	}
	a.mu.Lock()
	wsCancel, wsDone := a.wsCancel, a.wsDone
	a.mu.Unlock()
	if wsCancel != nil || wsDone != nil {
		t.Fatalf("WS state after canceled Connect: cancel=%v done=%v, want nil/nil", wsCancel != nil, wsDone != nil)
	}
	if a.GatewayHealthy() {
		t.Fatal("GatewayHealthy true after canceled Connect")
	}
	if a.LastGatewayError() == nil {
		t.Fatal("LastGatewayError nil after canceled Connect")
	}
	if got := gatewayCalls.Load(); got != 0 {
		t.Fatalf("gateway URL calls after canceled token setup = %d, want 0", got)
	}
}
