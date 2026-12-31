package satori

// issue904_lifecycle_test.go 覆盖 #904：Satori 的 Recv 生命周期守卫、Connect
// 串行化与 Close 后 Connect 拒绝。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func newIssue904SatoriAdapter(t *testing.T, cfg Config) *Adapter {
	t.Helper()
	cfg.Account = identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"}
	if cfg.ServerURL == "" {
		cfg.ServerURL = "http://127.0.0.1:1"
	}
	if cfg.ReconnectMin <= 0 {
		cfg.ReconnectMin = time.Second
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = time.Second
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestSatoriRecvBeforeConnectAndAfterCloseAreTyped904 回归 #904：
// Connect 之前 Recv 返回 ErrNotConnected（不 panic），Close 后返回 ErrClosed，
// 且 Close 后 Connect 被拒绝。
func TestSatoriRecvBeforeConnectAndAfterCloseAreTyped904(t *testing.T) {
	a := newIssue904SatoriAdapter(t, Config{})
	deliveries, err := a.Recv(context.Background())
	if err == nil || deliveries != nil {
		t.Fatalf("Recv before Connect = %v, %v; want nil, ErrNotConnected", deliveries, err)
	}
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("Recv before Connect err = %v, want ErrNotConnected", err)
	}
	if !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("Recv before Connect err text = %q, want not connected", err.Error())
	}
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := a.Recv(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Recv after Close err = %v, want ErrClosed", err)
	}
	if err := a.Connect(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Connect after Close err = %v, want ErrClosed", err)
	}
}

// TestSatoriConnectWebhookAfterCloseRejected904 验证 webhook 模式关闭后
// Connect 不创建监听器，Addr 保持为空。
func TestSatoriConnectWebhookAfterCloseRejected904(t *testing.T) {
	a := newIssue904SatoriAdapter(t, Config{
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
	})
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := a.Connect(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Connect after Close err = %v, want ErrClosed", err)
	}
	if addr := a.Addr(); addr != "" {
		t.Fatalf("Addr after rejected Connect = %q, want empty", addr)
	}
}

// TestSatoriConcurrentConnectIsSerialized904 使用阻塞的 WS 握手确保第一个
// Connect 仍处于 connecting 状态时，第二个并发 Connect 立即被拒绝，不会
// 建立第二条连接或覆盖活动会话。
func TestSatoriConcurrentConnectIsSerialized904(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseServer)

	a := newIssue904SatoriAdapter(t, Config{ServerURL: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- a.Connect(ctx) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		releaseServer()
		t.Fatal("first Connect did not reach WS handshake")
	}
	if err := a.Connect(ctx); err == nil || !strings.Contains(err.Error(), "already connected") {
		releaseServer()
		t.Fatalf("concurrent Connect err = %v, want already connected", err)
	}
	releaseServer()
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("first Connect: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first Connect did not finish after handshake release")
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = a.Close(closeCtx)
	})
	a.mu.Lock()
	conn := a.conn
	a.mu.Unlock()
	if conn == nil {
		t.Fatal("successful Connect did not install active connection")
	}
}
