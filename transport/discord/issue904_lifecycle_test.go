package discord

// issue904_lifecycle_test.go 覆盖 #904：Discord Connect 在 Close 后拒绝、
// 并发 Connect 串行化只产生单个 session/listener、Close 拆除当前会话/监听器，
// 以及 Connect 期间的 Close 不会悬挂或泄漏会话。

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func newIssue904DiscordInteractionsAdapter(t *testing.T) *Adapter {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "tok",
		Mode:       "interactions",
		ListenAddr: "127.0.0.1:0",
		PublicKey:  hex.EncodeToString(pub),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

type discordRoundTripFunc904 func(*http.Request) (*http.Response, error)

func (f discordRoundTripFunc904) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestDiscordConnectAfterCloseRejected904 回归 #904：gateway/interactions
// 两种模式在 Close 后调用 Connect 必须返回 errDiscordClosed，且不发起网络请求
// 或创建监听器。
func TestDiscordConnectAfterCloseRejected904(t *testing.T) {
	t.Run("Gateway", func(t *testing.T) {
		var calls atomic.Int32
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
			Token:   "tok",
			Mode:    "gateway",
			HTTPClient: &http.Client{Transport: discordRoundTripFunc904(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("unexpected HTTP call")
			})},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if err := a.Connect(context.Background()); !errors.Is(err, errDiscordClosed) {
			t.Fatalf("Connect after Close err = %v, want errDiscordClosed", err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("HTTP calls after Close = %d, want 0", got)
		}
		a.mu.Lock()
		session, connecting := a.session, a.connecting
		a.mu.Unlock()
		if session != nil || connecting {
			t.Fatalf("state after rejected Connect: session=%v connecting=%v", session != nil, connecting)
		}
	})

	t.Run("Interactions", func(t *testing.T) {
		a := newIssue904DiscordInteractionsAdapter(t)
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := a.Connect(context.Background()); !errors.Is(err, errDiscordClosed) {
			t.Fatalf("Connect after Close err = %v, want errDiscordClosed", err)
		}
		if addr := a.Addr(); addr != "" {
			t.Fatalf("Addr after rejected Connect = %q, want empty", addr)
		}
	})
}

// TestDiscordConcurrentConnectYieldsSingleSession904 用 Connect 预留后的测试
// hook 确定性阻塞第一个 Connect，证明第二个并发 Connect 被拒绝、只创建一个
// session/listener；Close 后监听器关闭且状态清空。
func TestDiscordConcurrentConnectYieldsSingleSession904(t *testing.T) {
	a := newIssue904DiscordInteractionsAdapter(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var hookCalls atomic.Int32
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHook)
	a.mu.Lock()
	a.beforeSessionInit = func() {
		if hookCalls.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	a.mu.Unlock()

	first := make(chan error, 1)
	go func() { first <- a.Connect(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first Connect did not reach session init hook")
	}
	if err := a.Connect(context.Background()); err == nil || err.Error() != "discord: already connected" {
		releaseHook()
		t.Fatalf("concurrent Connect err = %v, want discord: already connected", err)
	}
	if got := hookCalls.Load(); got != 1 {
		releaseHook()
		t.Fatalf("session init hook calls = %d, want 1", got)
	}
	releaseHook()
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("first Connect: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first Connect did not complete after hook release")
	}
	if got := hookCalls.Load(); got != 1 {
		t.Fatalf("session init hook calls after success = %d, want 1", got)
	}
	addr := a.Addr()
	if addr == "" {
		t.Fatal("successful Connect did not start interactions listener")
	}
	a.mu.Lock()
	session := a.session
	connecting := a.connecting
	a.mu.Unlock()
	if session == nil || connecting {
		t.Fatalf("state after Connect: session=%v connecting=%v, want session/non-connecting", session != nil, connecting)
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
	a.mu.Lock()
	session, connecting, closed := a.session, a.connecting, a.closed
	a.mu.Unlock()
	if session != nil || connecting || !closed {
		t.Fatalf("state after Close: session=%v connecting=%v closed=%v", session != nil, connecting, closed)
	}
	conn, dialErr := net.DialTimeout("tcp", addr, time.Second)
	if dialErr == nil {
		_ = conn.Close()
		t.Fatalf("interactions listener %s still accepting connections after Close", addr)
	}
	if err := a.Connect(context.Background()); !errors.Is(err, errDiscordClosed) {
		t.Fatalf("Connect after Close err = %v, want errDiscordClosed", err)
	}
}

// TestDiscordCloseDuringConnectRejectsAndLeavesNoSession904 验证 Connect 尚在
// 会话初始化阶段时 Close 不会悬挂：Connect 返回关闭错误，不创建 session 或
// listener，且之后 Connect 仍被拒绝。
func TestDiscordCloseDuringConnectRejectsAndLeavesNoSession904(t *testing.T) {
	a := newIssue904DiscordInteractionsAdapter(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHook)
	a.mu.Lock()
	a.beforeSessionInit = func() {
		close(entered)
		<-release
	}
	a.mu.Unlock()
	result := make(chan error, 1)
	go func() { result <- a.Connect(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not reach session init hook")
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	closeErr := a.Close(closeCtx)
	cancel()
	if closeErr != nil {
		releaseHook()
		t.Fatalf("Close during Connect: %v", closeErr)
	}
	releaseHook()
	select {
	case err := <-result:
		if !errors.Is(err, errDiscordClosed) {
			t.Fatalf("Connect err after Close during Connect = %v, want errDiscordClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not return after Close during Connect")
	}
	a.mu.Lock()
	session, connecting, closed := a.session, a.connecting, a.closed
	a.mu.Unlock()
	if session != nil || connecting || !closed {
		t.Fatalf("state after Close during Connect: session=%v connecting=%v closed=%v", session != nil, connecting, closed)
	}
	if a.Addr() != "" {
		t.Fatalf("Addr after Close during Connect = %q, want empty", a.Addr())
	}
	if err := a.Connect(context.Background()); !errors.Is(err, errDiscordClosed) {
		t.Fatalf("Connect after Close err = %v, want errDiscordClosed", err)
	}
}
