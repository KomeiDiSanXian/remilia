package qq

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type qqDurableSpool struct {
	*spool.Memory
	calls     atomic.Int32
	appendErr error
	onAppend  func()
}

func newQQDurableSpool(err error) *qqDurableSpool {
	return &qqDurableSpool{Memory: spool.NewMemory(), appendErr: err}
}

func (s *qqDurableSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.calls.Add(1)
	if s.onAppend != nil {
		s.onAppend()
	}
	if s.appendErr != nil {
		return spool.Stored{}, s.appendErr
	}
	return s.Memory.Append(ctx, d)
}

type qqTestResponseWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
	wrote  chan struct{}
	once   sync.Once
}

func newQQTestResponseWriter() *qqTestResponseWriter {
	return &qqTestResponseWriter{header: make(http.Header), wrote: make(chan struct{})}
}

func (w *qqTestResponseWriter) Header() http.Header { return w.header }
func (w *qqTestResponseWriter) WriteHeader(code int) {
	w.code = code
	w.once.Do(func() { close(w.wrote) })
}
func (w *qqTestResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	w.once.Do(func() { close(w.wrote) })
	return w.body.Write(p)
}

func newQQDurableAdapter(t *testing.T, sp spool.Spool) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:      identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:        "app",
		AppSecret:    "secret",
		Mode:         "webhook",
		ListenAddr:   "127.0.0.1:0",
		ReplayWindow: 5 * time.Minute,
		Now:          func() time.Time { return time.Unix(1700000000, 0) },
		Spool:        sp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func qqDurableRequest(t *testing.T, body []byte) *http.Request {
	t.Helper()
	const ts = "1700000000"
	req := httptest.NewRequest(http.MethodPost, "/qq/webhook", bytes.NewReader(body))
	sig := ed25519.Sign(testKey("secret"), append([]byte(ts), body...))
	req.Header.Set(headerSignature, hex.EncodeToString(sig))
	req.Header.Set(headerTimestamp, ts)
	return req
}

// TestWebhookAdapterDoesNotAckBeforeDurableAppend 回归 #349：QQ webhook 必须
// 先完成 spool durable append 再回 {"op":12}；append 失败返回可重试的 503，
// 不能成功 ACK 后丢事件。#729：叶子子测试在 synctest bubble 中以通道同步验证顺序。
func TestWebhookAdapterDoesNotAckBeforeDurableAppend(t *testing.T) {
	body := []byte(`{"op":0,"t":"GROUP_AT_MESSAGE_CREATE","id":"evt-1","d":{"id":"msg-1","content":"<@!bot> /ping","timestamp":"2023-11-15T06:13:20Z","group_openid":"g1","author":{"member_openid":"u1"}}}`)

	t.Run("AppendFailureReturns503WithoutACK", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newQQDurableSpool(errors.New("spool: disk full"))
			a := newQQDurableAdapter(t, sp)
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, qqDurableRequest(t, body))

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("append failure status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), `"op":12`) {
				t.Fatalf("append failure must not return op=12 ACK: %s", rec.Body.String())
			}
			if got := sp.calls.Load(); got != 1 {
				t.Fatalf("Spool.Append calls = %d, want 1", got)
			}
			if got := len(a.events); got != 0 {
				t.Fatalf("append failure enqueued %d event(s)", got)
			}
		})
	})

	t.Run("AppendBeforeACK", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newQQDurableSpool(nil)
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseFn()
			sp.onAppend = func() {
				close(started)
				<-release
			}
			a := newQQDurableAdapter(t, sp)
			w := newQQTestResponseWriter()
			req := qqDurableRequest(t, body)
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.handleWebhook(w, req)
			}()

			synctest.Wait()
			select {
			case <-started:
			default:
				t.Fatal("Spool.Append was not called")
			}
			select {
			case <-w.wrote:
				t.Fatal("platform ACK written before durable append completed")
			default:
			}
			releaseFn()
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatal("webhook handler did not finish after append")
			}

			if w.code != http.StatusOK || !strings.Contains(w.body.String(), `{"op":12,"d":0}`) {
				t.Fatalf("response = %d %q, want 200 op=12 ACK", w.code, w.body.String())
			}
			if got := sp.calls.Load(); got != 1 {
				t.Fatalf("Spool.Append calls = %d, want 1", got)
			}
			stats := sp.Stats()
			if stats.Appended != 1 || stats.Deduped != 0 {
				t.Fatalf("spool stats = %+v, want appended=1 deduped=0", stats)
			}
			items, err := sp.Read(context.Background(), "")
			if err != nil || len(items) != 1 {
				t.Fatalf("spool read = %d %v, want 1 persisted delivery", len(items), err)
			}
			var delivered transport.Delivery
			select {
			case delivered = <-a.events:
			default:
				t.Fatal("delivery not enqueued after append")
			}
			if items[0].Receipt != delivered.Receipt || delivered.Receipt == "" {
				t.Fatalf("persisted receipt = %q, enqueued receipt = %q", items[0].Receipt, delivered.Receipt)
			}
		})
	})
}
