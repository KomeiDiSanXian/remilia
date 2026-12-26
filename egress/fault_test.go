package egress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func testDelivery(t *testing.T, id string) Delivery {
	t.Helper()
	env := EnvelopeForEvent(testEvent(id))
	body, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal envelope: %v", err)
	}
	return Delivery{Envelope: env, Body: body}
}

type blockingCtxSink struct {
	started chan struct{}
	once    sync.Once
	closes  atomic.Int32
}

func (s *blockingCtxSink) Deliver(ctx context.Context, _ Delivery) error {
	s.once.Do(func() { close(s.started) })
	<-ctx.Done()
	return ctx.Err()
}

func (s *blockingCtxSink) Close(context.Context) error {
	s.closes.Add(1)
	return nil
}

// TestDispatcherCloseTimeoutDeadLettersInFlightAndQueued 覆盖 Close 超时：
// 取消在途投递把当前项与队列剩余项都写入 DLQ（reason 含 shutdown），并关闭 sink。
func TestDispatcherCloseTimeoutDeadLettersInFlightAndQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		sink := &blockingCtxSink{started: make(chan struct{})}
		sub := testSubscription("webhook")
		sub.Timeout = 10 * time.Second
		sub.Retry = RetryPolicy{Max: 3, Backoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond}
		d, err := New(Config{
			Enabled:       true,
			QueueSize:     8,
			Workers:       1,
			DropPolicy:    DropOldest,
			DLQDir:        dir,
			Subscriptions: []Subscription{sub},
		}, WithSinkFactory(func(Subscription) (Sink, error) { return sink, nil }))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = d.Close(context.Background()) }()
		d.PublishEvent(context.Background(), testEvent("e1"))
		select {
		case <-sink.started:
		case <-time.After(5 * time.Second):
			t.Fatal("first delivery did not start")
		}
		synctest.Wait()
		d.PublishEvent(context.Background(), testEvent("e2"))

		closeCtx, cancel := context.WithCancel(context.Background())
		cancel()
		done := make(chan error, 1)
		go func() { done <- d.Close(closeCtx) }()
		var closeErr error
		select {
		case closeErr = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not return after timeout (deadlock guard)")
		}
		if !errors.Is(closeErr, context.Canceled) {
			t.Fatalf("Close error = %v, want context.Canceled", closeErr)
		}
		if sink.closes.Load() != 1 {
			t.Fatalf("sink closes = %d, want 1", sink.closes.Load())
		}
		stats := statsFor(d, "webhook")
		if stats.DLQ != 2 {
			t.Fatalf("stats after timeout close = %+v, want DLQ=2", stats)
		}
		reopened, err := OpenDLQ(d.DLQ().Dir())
		if err != nil {
			t.Fatalf("reopen DLQ: %v", err)
		}
		records, err := reopened.List(context.Background(), "webhook")
		if err != nil {
			t.Fatalf("DLQ List after reopen: %v", err)
		}
		if len(records) != 2 {
			t.Fatalf("DLQ records = %d, want 2: %+v", len(records), records)
		}
		seen := make(map[string]DLQRecord, 2)
		for _, rec := range records {
			seen[rec.DeliveryID] = rec
			if !strings.Contains(rec.Reason, "shutdown") {
				t.Fatalf("DLQ %s reason = %q, want shutdown reason", rec.DeliveryID, rec.Reason)
			}
			if rec.BodyHash == "" || BodyHash(rec.Body) != rec.BodyHash {
				t.Fatalf("DLQ %s body hash invalid", rec.DeliveryID)
			}
		}
		if seen["e1"].Attempts != 1 || seen["e2"].Attempts != 0 {
			t.Fatalf("DLQ attempts = e1:%d e2:%d, want 1/0", seen["e1"].Attempts, seen["e2"].Attempts)
		}
		// Close 之后发布必须被忽略，不产生新的 DLQ/投递。
		d.PublishEvent(context.Background(), testEvent("late"))
		if got := statsFor(d, "webhook").DLQ; got != 2 {
			t.Fatalf("DLQ after late publish = %d, want 2", got)
		}
	})
}

type failingSink struct {
	attempts atomic.Int32
	closes   atomic.Int32
}

func (s *failingSink) Deliver(context.Context, Delivery) error {
	s.attempts.Add(1)
	return errors.New("receiver unreachable")
}

func (s *failingSink) Close(context.Context) error {
	s.closes.Add(1)
	return nil
}

// TestDispatcherShutdownDuringRetryDeadLetters 覆盖退避重试期间关闭：
// Close 取消重试计时并把当前项以 shutdown 原因写入 DLQ，不等待退避时长。
func TestDispatcherShutdownDuringRetryDeadLetters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		sink := &failingSink{}
		sub := testSubscription("sub")
		sub.Retry = RetryPolicy{Max: 5, Backoff: 30 * time.Second, MaxBackoff: 30 * time.Second}
		d, err := New(Config{
			Enabled:       true,
			QueueSize:     8,
			Workers:       1,
			DropPolicy:    DropOldest,
			DLQDir:        dir,
			Subscriptions: []Subscription{sub},
		}, WithSinkFactory(func(Subscription) (Sink, error) { return sink, nil }))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = d.Close(context.Background()) }()
		d.PublishEvent(context.Background(), testEvent("retry-shutdown"))
		// #729：worker 首次失败后持久阻塞在 30s 虚拟退避计时器；Wait 返回即表示进入重试等待。
		synctest.Wait()
		if got := statsFor(d, "sub").Failed; got != 1 {
			t.Fatalf("failed after first attempt = %d, want 1", got)
		}
		closeCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- d.Close(closeCtx) }()
		synctest.Wait()
		if !d.closed.Load() {
			t.Fatal("Close did not begin")
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Close error = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not cancel retry wait (deadlock guard)")
		}
		stats := statsFor(d, "sub")
		if stats.DLQ != 1 || stats.Failed != 1 {
			t.Fatalf("stats = %+v, want DLQ=1 failed=1", stats)
		}
		if sink.attempts.Load() != 1 || sink.closes.Load() != 1 {
			t.Fatalf("sink attempts=%d closes=%d, want 1/1", sink.attempts.Load(), sink.closes.Load())
		}
		reopened, err := OpenDLQ(d.DLQ().Dir())
		if err != nil {
			t.Fatalf("reopen DLQ: %v", err)
		}
		records, err := reopened.List(context.Background(), "sub")
		if err != nil {
			t.Fatalf("DLQ List after reopen: %v", err)
		}
		if len(records) != 1 || records[0].DeliveryID != "retry-shutdown" || records[0].Attempts != 1 ||
			!strings.Contains(records[0].Reason, "shutdown") {
			t.Fatalf("DLQ records = %+v, want single shutdown record", records)
		}
	})
}

type errorDoer struct {
	err   error
	calls atomic.Int32
}

func (d *errorDoer) Do(*http.Request) (*http.Response, error) {
	d.calls.Add(1)
	return nil, d.err
}

// TestHTTPNetworkErrorRedactsURL 覆盖网络错误分类与 URL/userinfo 脱敏：
// 返回可重试错误，但不得携带完整 URL 或查询参数中的敏感信息。
func TestHTTPNetworkErrorRedactsURL(t *testing.T) {
	cfgURL := "https://example.com/hook?token=super-secret&x=1"
	leakedURL := "https://user:password@example.com/hook?token=super-secret&x=1"
	doer := &errorDoer{err: &url.Error{
		Op:  "Post",
		URL: leakedURL,
		Err: errors.New("dial tcp: connection refused"),
	}}
	h, err := NewHTTP(HTTPConfig{URL: cfgURL, Secret: "hook-secret", Client: doer})
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	err = h.Deliver(context.Background(), testDelivery(t, "e1"))
	if err == nil {
		t.Fatal("Deliver with network error succeeded")
	}
	if !IsRetryable(err) {
		t.Fatalf("network error not retryable: %v", err)
	}
	if doer.calls.Load() != 1 {
		t.Fatalf("doer calls = %d, want 1", doer.calls.Load())
	}
	msg := err.Error()
	for _, secret := range []string{"super-secret", "user:password", "https://example.com/hook", leakedURL, cfgURL} {
		if strings.Contains(msg, secret) {
			t.Fatalf("network error leaked %q: %s", secret, msg)
		}
	}
	if !strings.Contains(msg, "connection refused") {
		t.Fatalf("network error lost cause: %v", err)
	}
	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestParseRetryAfterSecondsHTTPDateAndInvalid(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"empty", "", 0},
		{"invalid", "soon", 0},
		{"zero", "0", 0},
		{"negative", "-5", 0},
		{"seconds", "120", 2 * time.Minute},
		{"http date future", now.Add(45 * time.Second).Format(http.TimeFormat), 45 * time.Second},
		{"http date past", now.Add(-time.Minute).Format(http.TimeFormat), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRetryAfter(tc.value, now); got != tc.want {
				t.Fatalf("parseRetryAfter(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

// TestDispatcherCapsRetryAfterHTTPDate 覆盖端到端 Retry-After HTTP-date：
// 接收方返回 1 小时后的日期仍被 MaxBackoff 截断，重试很快成功（以死锁超时边界验证）。
func TestDispatcherCapsRetryAfterHTTPDate(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC).Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	sub := testSubscription("webhook")
	sub.URL = server.URL
	sub.Secret = "hook-secret"
	sub.Timeout = 2 * time.Second
	sub.Retry = RetryPolicy{Max: 2, Backoff: 10 * time.Millisecond, MaxBackoff: 30 * time.Millisecond}
	d, err := New(Config{
		Enabled:       true,
		QueueSize:     4,
		Workers:       1,
		DropPolicy:    DropOldest,
		DLQDir:        t.TempDir(),
		Subscriptions: []Subscription{sub},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.Close(ctx)
	})
	d.PublishEvent(context.Background(), testEvent("e1"))
	deadline := time.Now().Add(5 * time.Second)
	for statsFor(d, "webhook").Delivered == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("Retry-After HTTP-date was not capped by MaxBackoff: attempts=%d stats=%+v",
				attempts.Load(), statsFor(d, "webhook"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	stats := statsFor(d, "webhook")
	if stats.Failed != 1 || stats.Delivered != 1 || stats.DLQ != 0 {
		t.Fatalf("stats = %+v, want failed=1 delivered=1 dlq=0", stats)
	}
}

// TestDispatcherDLQAppendFailureDoesNotStopWorker 覆盖 DLQ 文件不可写时
// 死信处理失败不 panic/不杀 worker；修复路径后后续投递仍能写入 DLQ。
func TestDispatcherDLQAppendFailureDoesNotStopWorker(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "sub.jsonl")
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatalf("MkdirAll blocker: %v", err)
	}
	var attempts atomic.Int32
	sub := testSubscription("sub")
	sub.Retry = RetryPolicy{Max: 1, Backoff: time.Millisecond, MaxBackoff: time.Millisecond}
	d, err := New(Config{
		Enabled:       true,
		QueueSize:     8,
		Workers:       1,
		DropPolicy:    DropOldest,
		DLQDir:        dir,
		Subscriptions: []Subscription{sub},
	}, WithSinkFactory(func(Subscription) (Sink, error) {
		return &permanentSink{attempts: &attempts}, nil
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.Close(ctx)
	})
	d.PublishEvent(context.Background(), testEvent("e1"))
	deadline := time.Now().Add(5 * time.Second)
	for statsFor(d, "sub").Failed == 0 {
		if time.Now().After(deadline) {
			t.Fatal("first permanent failure not recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Append 失败：DLQ 计数不增加，但 worker 仍存活。
	if got := statsFor(d, "sub").DLQ; got != 0 {
		t.Fatalf("DLQ count on blocked DLQ file = %d, want 0", got)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatalf("Remove blocker dir: %v", err)
	}
	d.PublishEvent(context.Background(), testEvent("e2"))
	deadline = time.Now().Add(5 * time.Second)
	for statsFor(d, "sub").DLQ == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("worker did not recover after DLQ unblocked: %+v", statsFor(d, "sub"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	records, err := d.DLQ().List(context.Background(), "sub")
	if err != nil {
		t.Fatalf("DLQ List: %v", err)
	}
	if len(records) != 1 || records[0].DeliveryID != "e2" {
		t.Fatalf("DLQ records after recovery = %+v, want e2", records)
	}
}

type permanentSink struct {
	attempts *atomic.Int32
}

func (s *permanentSink) Deliver(context.Context, Delivery) error {
	s.attempts.Add(1)
	return &PermanentError{Err: errors.New("receiver rejected")}
}

func (s *permanentSink) Close(context.Context) error { return nil }
