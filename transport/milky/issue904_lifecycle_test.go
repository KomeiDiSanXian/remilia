package milky

// issue904_lifecycle_test.go 覆盖 #904：Milky 的 Recv 生命周期守卫、
// Connect setup 对父 context 的传播以及 Close 后的 Connect 拒绝。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func newIssue904MilkyAdapter(t *testing.T, client *http.Client) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "milky", Account: "10001"},
		BaseURL:      "http://127.0.0.1:1",
		HTTPClient:   client,
		ReconnectMin: time.Second,
		ReconnectMax: time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestMilkyRecvBeforeConnectAndAfterCloseAreTyped904 回归 #904：
// Connect 之前 Recv 不得对 nil context panic，必须返回 ErrNotConnected；
// Close 之后 Recv/Connect 返回 ErrClosed，且重复 Close 幂等。
func TestMilkyRecvBeforeConnectAndAfterCloseAreTyped904(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc904(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected setup call")
	})}
	a := newIssue904MilkyAdapter(t, client)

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
	if got := calls.Load(); got != 0 {
		t.Fatalf("setup HTTP calls after Close = %d, want 0", got)
	}
}

type roundTripFunc904 func(*http.Request) (*http.Response, error)

func (f roundTripFunc904) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func blockingMilkyLoginRoundTripper904(ctxSeen chan struct{}) http.RoundTripper {
	var once sync.Once
	return roundTripFunc904(func(req *http.Request) (*http.Response, error) {
		once.Do(func() { close(ctxSeen) })
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
}

// TestMilkyConnectHonorsParentContextDuringSetup904 回归 #904：
// get_login_info 等 Connect setup 调用必须使用调用方 context；父 context
// 取消后阻塞的 HTTP 传输必须立即解除阻塞并返回 context 错误，而不是继续
// 悬挂或静默使用 context.Background()。
func TestMilkyConnectHonorsParentContextDuringSetup904(t *testing.T) {
	t.Run("AlreadyCanceled", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc904(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, errors.New("request should not be sent")
		})}
		a := newIssue904MilkyAdapter(t, client)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := a.Connect(ctx); err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("Connect with canceled ctx = %v, want context.Canceled", err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("setup HTTP calls with canceled ctx = %d, want 0", got)
		}
		// 失败的 Connect 必须清理 connecting/ctx，使适配器仍可识别为未连接。
		if _, err := a.Recv(context.Background()); !errors.Is(err, ErrNotConnected) {
			t.Fatalf("Recv after failed Connect err = %v, want ErrNotConnected", err)
		}
	})

	t.Run("CanceledDuringLoginInfo", func(t *testing.T) {
		seen := make(chan struct{})
		a := newIssue904MilkyAdapter(t, &http.Client{Transport: blockingMilkyLoginRoundTripper904(seen)})
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { result <- a.Connect(ctx) }()
		select {
		case <-seen:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("Connect did not reach get_login_info setup call")
		}
		cancel()
		select {
		case err := <-result:
			if err == nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("Connect err = %v, want wrapped context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Connect did not return after parent context cancellation")
		}
		a.mu.Lock()
		connecting := a.connecting
		ctxNil := a.ctx == nil
		cancelNil := a.cancel == nil
		a.mu.Unlock()
		if connecting || !ctxNil || !cancelNil {
			t.Fatalf("state after canceled Connect: connecting=%v ctxNil=%v cancelNil=%v, want false/true/true",
				connecting, ctxNil, cancelNil)
		}
		if _, err := a.Recv(context.Background()); !errors.Is(err, ErrNotConnected) {
			t.Fatalf("Recv after canceled Connect err = %v, want ErrNotConnected", err)
		}
	})
}

// TestMilkyConcurrentConnectIsSerialized904 验证并发 Connect 只允许一个 setup
// 进入 get_login_info；其他调用返回 already connected，不会覆盖生命周期上下文。
func TestMilkyConcurrentConnectIsSerialized904(t *testing.T) {
	seen := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	client := &http.Client{Transport: roundTripFunc904(func(req *http.Request) (*http.Response, error) {
		once.Do(func() { close(seen) })
		<-release
		body := `{"status":"ok","retcode":0,"data":{"user_id":123}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	a := newIssue904MilkyAdapter(t, client)
	ctx := context.Background()
	first := make(chan error, 1)
	go func() { first <- a.Connect(ctx) }()
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first Connect did not enter setup")
	}
	if err := a.Connect(ctx); err == nil || !strings.Contains(err.Error(), "already connected") {
		close(release)
		t.Fatalf("concurrent Connect err = %v, want already connected", err)
	}
	close(release)
	select {
	case err := <-first:
		// 127.0.0.1:1 的 WS dial 必然失败；关键是没有并发第二个 setup。
		if err == nil {
			t.Fatal("first Connect unexpectedly succeeded against unreachable WS")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first Connect did not finish after setup release")
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
}
