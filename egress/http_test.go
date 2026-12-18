package egress

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

var fixedEgressTestNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

// newWebhookDispatcher 构造一个指向 httptest 服务器的 HTTP 出口。
func newWebhookDispatcher(t *testing.T, url, secret string, max int) (*Dispatcher, *DLQ) {
	t.Helper()
	sub := testSubscription("webhook")
	sub.URL = url
	sub.Secret = secret
	sub.Timeout = 2 * time.Second
	sub.Retry = RetryPolicy{Max: max, Backoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}
	dir := t.TempDir()
	cfg := Config{
		Enabled:       true,
		QueueSize:     8,
		Workers:       1,
		DropPolicy:    DropOldest,
		DLQDir:        dir,
		Subscriptions: []Subscription{sub},
	}
	d, err := New(cfg, WithSinkFactory(func(sub Subscription) (Sink, error) {
		return NewHTTP(HTTPConfig{
			URL:    sub.URL,
			Secret: sub.Secret,
			Now:    func() time.Time { return fixedEgressTestNow },
		})
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.Close(ctx)
	})
	return d, d.DLQ()
}

func TestHTTPWebhookSignedDelivery(t *testing.T) {
	const secret = "hook-secret"
	var saw atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("content-type = %q", got)
		}
		if got := r.Header.Get(HeaderEvent); got != "event.group_message" {
			t.Errorf("event header = %q", got)
		}
		if got := r.Header.Get(HeaderSchema); got != "1" {
			t.Errorf("schema header = %q", got)
		}
		if got := r.Header.Get(HeaderDelivery); got != "e1" {
			t.Errorf("delivery header = %q", got)
		}
		if err := VerifySignature(
			r.Header.Get(HeaderSignature),
			r.Header.Get(HeaderTimestamp),
			body,
			fixedEgressTestNow,
			time.Minute,
			secret,
		); err != nil {
			t.Errorf("signature: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		saw.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	d, _ := newWebhookDispatcher(t, server.URL, secret, 3)
	d.PublishEvent(context.Background(), testEvent("e1"))
	waitFor(t, "signed webhook delivery", func() bool {
		st := statsFor(d, "webhook")
		return st.Delivered == 1 && saw.Load()
	})
}

func TestHTTPWebhookSignedEffect(t *testing.T) {
	const secret = "hook-secret"
	var saw atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Header.Get(HeaderEvent); got != "effect.send" {
			t.Errorf("event header = %q", got)
		}
		if err := VerifySignature(
			r.Header.Get(HeaderSignature),
			r.Header.Get(HeaderTimestamp),
			body,
			fixedEgressTestNow,
			time.Minute,
			secret,
		); err != nil {
			t.Errorf("signature: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var env Envelope
		if err := jsonx.Unmarshal(body, &env); err != nil {
			t.Errorf("decode envelope: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if env.Type != TypeEffect || env.Kind != string(effect.ActionSend) || env.Account != "a" {
			t.Errorf("unexpected envelope: %+v", env)
		}
		saw.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	d, _ := newWebhookDispatcher(t, server.URL, secret, 3)
	d.PublishEffect(context.Background(), testIdentity(), testEffect())
	waitFor(t, "signed effect delivery", func() bool {
		st := statsFor(d, "webhook")
		return st.Delivered == 1 && saw.Load()
	})
}

func TestFlakyReceiverRetriesThenSucceeds(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	d, _ := newWebhookDispatcher(t, server.URL, "secret", 3)
	d.PublishEvent(context.Background(), testEvent("e1"))
	waitFor(t, "flaky receiver success", func() bool {
		return statsFor(d, "webhook").Delivered == 1
	})
	st := statsFor(d, "webhook")
	if st.Failed != 2 || st.DLQ != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if attempts.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", attempts.Load())
	}
}

func TestHTTPNonRetryable4xxGoesToDLQ(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		attempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	d, dlq := newWebhookDispatcher(t, server.URL, "secret", 5)
	d.PublishEvent(context.Background(), testEvent("e1"))
	waitFor(t, "4xx dead letter", func() bool { return statsFor(d, "webhook").DLQ == 1 })
	if attempts.Load() != 1 {
		t.Fatalf("4xx must not retry, attempts = %d", attempts.Load())
	}
	records, err := dlq.List(context.Background(), "webhook")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(records) != 1 || records[0].Status != http.StatusBadRequest || records[0].Attempts != 1 {
		t.Fatalf("unexpected dlq record: %+v", records)
	}
}

func TestHTTP5xxExhaustionGoesToDLQ(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	d, dlq := newWebhookDispatcher(t, server.URL, "secret", 2)
	d.PublishEvent(context.Background(), testEvent("e1"))
	waitFor(t, "5xx dead letter", func() bool { return statsFor(d, "webhook").DLQ == 1 })
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want retry.max=2", attempts.Load())
	}
	records, err := dlq.List(context.Background(), "webhook")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(records) != 1 || records[0].Status != http.StatusServiceUnavailable || records[0].Attempts != 2 {
		t.Fatalf("unexpected dlq record: %+v", records)
	}
}

func TestHTTP429Retries(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	d, _ := newWebhookDispatcher(t, server.URL, "secret", 2)
	d.PublishEvent(context.Background(), testEvent("e1"))
	waitFor(t, "429 retry", func() bool { return statsFor(d, "webhook").Delivered == 1 })
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
}

func TestBlockedHTTPReceiverDoesNotBlockPublisher(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	releaseReceiver := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	sub := testSubscription("webhook")
	sub.URL = server.URL
	sub.Secret = "secret"
	sub.Timeout = 5 * time.Second
	sub.Retry = RetryPolicy{Max: 1, Backoff: time.Millisecond, MaxBackoff: time.Millisecond}
	cfg := Config{
		Enabled:       true,
		QueueSize:     2,
		Workers:       1,
		DropPolicy:    DropOldest,
		DLQDir:        t.TempDir(),
		Subscriptions: []Subscription{sub},
	}
	d, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := d.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	t.Cleanup(releaseReceiver)
	d.PublishEvent(context.Background(), testEvent("e0"))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked receiver did not receive first delivery (deadlock guard)")
	}
	published := make(chan struct{})
	go func() {
		for i := range 100 {
			d.PublishEvent(context.Background(), testEvent("e"+string(rune('0'+i%10))))
		}
		close(published)
	}()
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Fatal("publishing blocked on receiver (deadlock guard)")
	}
	if dropped := statsFor(d, "webhook").Dropped; dropped == 0 {
		t.Fatal("expected queue drops with blocked receiver")
	}
	releaseReceiver()
}
