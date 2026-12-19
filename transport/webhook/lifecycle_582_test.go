package webhook

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func receiverDoneChannels(r *Receiver) (waiter, serve chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waiterDone, r.serveDone
}

func waitReceiverChannelClosed(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	if ch == nil {
		t.Fatalf("%s channel is nil", what)
	}
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

func assertNoReceiverStartGoroutines(t *testing.T) {
	t.Helper()
	var stack string
	for range 500 {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		stack = string(buf[:n])
		if !strings.Contains(stack, "transport/webhook.(*Receiver).Start.") {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("webhook Receiver Start goroutine still alive after Close:\n%s", stack)
}

// TestWebhookReceiverCloseStopsStartGoroutine582 覆盖 #582 回归：
// Close 在调用方 ctx 取消前被调用时，Start 的内部等待 goroutine 必须退出，
// 后续取消 ctx/重复 Close/Start 行为保持幂等与拒绝语义。
func TestWebhookReceiverCloseStopsStartGoroutine582(t *testing.T) {
	r := newEdgeReceiver(t, Config{Addr: "127.0.0.1:0"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if r.Addr() == "" {
		t.Fatal("Addr empty after Start")
	}
	fullStack := make([]byte, 1<<20)
	if n := runtime.Stack(fullStack, true); !strings.Contains(string(fullStack[:n]), "transport/webhook.(*Receiver).Start.") {
		t.Fatal("expected Start goroutine visible before Close")
	}
	if err := r.Start(ctx); err == nil {
		t.Fatal("second Start should fail")
	}
	closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelClose()
	if err := r.Close(closeCtx); err != nil {
		t.Fatalf("Close before ctx cancellation: %v", err)
	}
	waiter, serve := receiverDoneChannels(r)
	select {
	case <-waiter:
	default:
		t.Fatal("waiter goroutine did not exit before Close returned")
	}
	select {
	case <-serve:
	default:
		t.Fatal("Serve goroutine did not exit before Close returned")
	}
	assertNoReceiverStartGoroutines(t)

	// Close 之后取消调用方 ctx：不得双重关闭/panic，仍保持幂等。
	cancel()
	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("second Close after ctx cancel: %v", err)
	}
	if err := r.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "webhook: closed") {
		t.Fatalf("Start after Close err = %v, want webhook: closed", err)
	}
	assertNoReceiverStartGoroutines(t)

	t.Run("listen failure leaves no waiter", func(t *testing.T) {
		bad := newEdgeReceiver(t, Config{Addr: "127.0.0.1:-1"})
		if err := bad.Start(context.Background()); err == nil {
			t.Fatal("Start with invalid addr should fail")
		}
		waiter, serve := receiverDoneChannels(bad)
		if waiter != nil || serve != nil {
			t.Fatalf("listen failure created goroutine channels: waiter=%v serve=%v", waiter != nil, serve != nil)
		}
		if err := bad.Close(context.Background()); err != nil {
			t.Fatalf("Close after failed Start: %v", err)
		}
	})
}

// TestWebhookReceiverContextCancelClosesAndCleansUp582 验证原有 ctx 取消关闭路径
// 仍能优雅关闭、释放 goroutine，并保留请求处理/幂等 Close 语义。
func TestWebhookReceiverContextCancelClosesAndCleansUp582(t *testing.T) {
	s := spool.NewMemory()
	r := newReceiver(t, s, nil)
	r.cfg.Addr = "127.0.0.1:0"
	ctx, cancel := context.WithCancel(context.Background())
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waiter, serve := receiverDoneChannels(r)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+r.Addr()+"/", strings.NewReader("ctx-cancel-event"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST before cancel: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST before cancel status = %d, want 200", resp.StatusCode)
	}
	if stats := s.Stats(); stats.Appended != 1 {
		t.Fatalf("spool stats = %+v, want 1 appended", stats)
	}

	cancel()
	waitReceiverChannelClosed(t, waiter, "waiter goroutine after ctx cancel")
	waitReceiverChannelClosed(t, serve, "Serve goroutine after ctx cancel")
	assertNoReceiverStartGoroutines(t)
	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("Close after ctx cancel: %v", err)
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("repeated Close: %v", err)
	}
	if err := r.Start(ctx); err == nil || !strings.Contains(err.Error(), "webhook: closed") {
		t.Fatalf("Start after ctx-canceled close err = %v, want webhook: closed", err)
	}
}

// TestWebhookReceiverConcurrentCloseAndCancelRace582 验证 Close 与 ctx 取消并发/
// 重复 Close 时只安全关闭一次，无 double-close/panic，等待 goroutine 全部退出。
func TestWebhookReceiverConcurrentCloseAndCancelRace582(t *testing.T) {
	for range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		r := newEdgeReceiver(t, Config{Addr: "127.0.0.1:0"})
		if err := r.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		waiter, serve := receiverDoneChannels(r)
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		for range 2 {
			wg.Go(func() {
				<-start
				errs <- r.Close(context.Background())
			})
		}
		wg.Go(func() {
			<-start
			cancel()
		})
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent Close error = %v", err)
			}
		}
		waitReceiverChannelClosed(t, waiter, "waiter goroutine after close/cancel race")
		waitReceiverChannelClosed(t, serve, "Serve goroutine after close/cancel race")
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("repeated Close error = %v", err)
		}
		assertNoReceiverStartGoroutines(t)
		cancel()
	}
}

// TestWebhookReceiverRepeatedStartCloseCycles582 验证重复 Start/Close 不累积
// goroutine，且 Close 释放监听地址后下一实例可在同一地址启动。
func TestWebhookReceiverRepeatedStartCloseCycles582(t *testing.T) {
	first := newEdgeReceiver(t, Config{Addr: "127.0.0.1:0"})
	if err := first.Start(context.Background()); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	addr := first.Addr()
	if err := first.Close(context.Background()); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	waitReceiverChannelClosed(t, func() chan struct{} { w, _ := receiverDoneChannels(first); return w }(), "first waiter")
	assertNoReceiverStartGoroutines(t)

	for i := range 20 {
		r := newEdgeReceiver(t, Config{Addr: addr})
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("cycle %d Start on %s: %v", i, addr, err)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("cycle %d Close: %v", i, err)
		}
		waiter, serve := receiverDoneChannels(r)
		waitReceiverChannelClosed(t, waiter, "cycle waiter")
		waitReceiverChannelClosed(t, serve, "cycle serve")
	}
	assertNoReceiverStartGoroutines(t)
}

// TestWebhookReceiverCloseTimeoutWithInFlightRequest582 验证关闭期间仍有阻塞请求时
// Close 遵守 ctx 截止时间，停止 waiter/serve 后释放资源，不遗留 Start goroutine。
func TestWebhookReceiverCloseTimeoutWithInFlightRequest582(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	parseDone := make(chan struct{})
	r := newEdgeReceiver(t, Config{
		Addr:  "127.0.0.1:0",
		Spool: spool.NewMemory(),
		Parse: func(*http.Request, []byte) ([]transport.Delivery, error) {
			close(entered)
			<-release
			close(parseDone)
			return []transport.Delivery{{Receipt: "in-flight"}}, nil
		},
	})
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waiter, serve := receiverDoneChannels(r)
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, err := http.Post("http://"+r.Addr()+"/", "text/plain", strings.NewReader("blocking"))
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not enter handler (deadlock guard)")
	}
	closeCtx, cancelClose := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelClose()
	if err := r.Close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close during blocked request = %v, want context.DeadlineExceeded", err)
	}
	waitReceiverChannelClosed(t, waiter, "waiter after shutdown timeout")
	waitReceiverChannelClosed(t, serve, "serve after shutdown timeout")
	close(release)
	select {
	case <-reqDone:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked request did not finish (deadlock guard)")
	}
	select {
	case <-parseDone:
	default:
		t.Fatal("handler Parse did not finish")
	}
	assertNoReceiverStartGoroutines(t)
}
