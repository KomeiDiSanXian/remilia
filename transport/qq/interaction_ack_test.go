package qq

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func newQQInteractionAdapter828(t *testing.T, now time.Time, handler func(w http.ResponseWriter, r *http.Request)) *Adapter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
			_, _ = w.Write([]byte(`{"access_token":"tok-828","expires_in":"7200"}`))
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret-828",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// #828：互动事件 ACK 调用 PUT /interactions/{id} {"code":0}，带 QQBot 鉴权。
// 同一 interaction id 幂等去重；空/非交互事件 no-op。
func TestQQAckInteraction828(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var (
		mu       sync.Mutex
		requests []struct {
			Method string
			Path   string
			Auth   string
			Body   map[string]any
		}
	)
	a := newQQInteractionAdapter828(t, now, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		mu.Lock()
		requests = append(requests, struct {
			Method string
			Path   string
			Auth   string
			Body   map[string]any
		}{r.Method, r.URL.Path, r.Header.Get("Authorization"), body})
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	})
	if got := a.Capabilities().AckDeadline; got != 3*time.Second {
		t.Fatalf("AckDeadline = %s, want 3s", got)
	}
	ev := event.Event{Kind: event.KindInteraction, NativeID: "int-828"}
	for range 2 {
		if err := a.AckInteraction(context.Background(), ev); err != nil {
			t.Fatalf("AckInteraction: %v", err)
		}
	}
	if err := a.AckInteraction(context.Background(), event.Event{}); err != nil {
		t.Fatalf("empty event ACK = %v, want nil", err)
	}
	if err := a.AckInteraction(context.Background(), event.Event{Kind: event.KindInteraction, NativeID: ""}); err != nil {
		t.Fatalf("empty native id ACK = %v, want nil", err)
	}
	if err := a.AckInteraction(context.Background(), event.Event{Kind: event.KindGroupMessage, NativeID: "msg-1"}); err != nil {
		t.Fatalf("non-interaction ACK = %v, want nil", err)
	}
	mu.Lock()
	got := append([]struct {
		Method string
		Path   string
		Auth   string
		Body   map[string]any
	}(nil), requests...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("requests = %+v, want 1", got)
	}
	if got[0].Method != http.MethodPut || got[0].Path != "/interactions/int-828" ||
		got[0].Auth != "QQBot tok-828" || got[0].Body["code"] != float64(0) {
		t.Fatalf("ACK request = %+v", got[0])
	}
}

// #828：并发 ACK 同一 interaction 只发一次请求，全部得到 nil。
func TestQQAckInteractionConcurrent828(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	a := newQQInteractionAdapter828(t, now, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		_, _ = w.Write([]byte(`{}`))
	})
	const workers = 12
	entered := make(chan struct{}, workers)
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	ev := event.Event{Kind: event.KindInteraction, NativeID: "int-concurrent"}
	for range workers {
		wg.Go(func() {
			entered <- struct{}{}
			if err := a.AckInteraction(context.Background(), ev); err != nil {
				errs <- err
			}
		})
	}
	for range workers {
		<-entered
	}
	<-started
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("AckInteraction: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("interaction requests = %d, want 1", got)
	}
}

// #828：失败不缓存，允许后续重试；HTTP/err_code 错误返回非 nil 且不泄露凭据。
func TestQQAckInteractionFailure828(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	t.Run("RetryAfterHTTPFailure", func(t *testing.T) {
		var calls atomic.Int32
		a := newQQInteractionAdapter828(t, now, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				http.Error(w, "temporary "+"secret-828", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		})
		ev := event.Event{Kind: event.KindInteraction, NativeID: "int-retry"}
		if err := a.AckInteraction(context.Background(), ev); err == nil {
			t.Fatal("first ACK should fail")
		}
		if err := a.AckInteraction(context.Background(), ev); err != nil {
			t.Fatalf("retry ACK: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
	})

	t.Run("BusinessError", func(t *testing.T) {
		a := newQQInteractionAdapter828(t, now, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"err_code":630001,"message":"param invalid"}`))
		})
		err := a.AckInteraction(context.Background(), event.Event{Kind: event.KindInteraction, NativeID: "int-biz"})
		if err == nil || !strings.Contains(err.Error(), "630001") {
			t.Fatalf("err = %v, want business error 630001", err)
		}
	})

	t.Run("ContextCanceled", func(t *testing.T) {
		a := newQQInteractionAdapter828(t, now, func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := a.AckInteraction(ctx, event.Event{Kind: event.KindInteraction, NativeID: "int-cancel"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}
