package telegram

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type telegramDurableSpool struct {
	*spool.Memory
	calls     atomic.Int32
	appendErr error
	onAppend  func()
}

func newTelegramDurableSpool(err error) *telegramDurableSpool {
	return &telegramDurableSpool{Memory: spool.NewMemory(), appendErr: err}
}

func (s *telegramDurableSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.calls.Add(1)
	if s.onAppend != nil {
		s.onAppend()
	}
	if s.appendErr != nil {
		return spool.Stored{}, s.appendErr
	}
	return s.Memory.Append(ctx, d)
}

type telegramTestResponseWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
	wrote  chan struct{}
	once   sync.Once
}

func newTelegramTestResponseWriter() *telegramTestResponseWriter {
	return &telegramTestResponseWriter{header: make(http.Header), wrote: make(chan struct{})}
}

func (w *telegramTestResponseWriter) Header() http.Header { return w.header }
func (w *telegramTestResponseWriter) WriteHeader(code int) {
	w.code = code
	w.once.Do(func() { close(w.wrote) })
}
func (w *telegramTestResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	w.once.Do(func() { close(w.wrote) })
	return w.body.Write(p)
}

func newTelegramDurableAdapter(t *testing.T, sp spool.Spool) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:      "TOKEN",
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
		Spool:      sp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func telegramDurableRequest(t *testing.T) *http.Request {
	t.Helper()
	const body = `{"update_id":9,"message":{"message_id":44,"date":1700000000,"chat":{"id":1,"type":"private"},"from":{"id":2,"first_name":"Bob"},"text":"hi"}}`
	return httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(body))
}

// TestWebhookAdapterDoesNotAckBeforeDurableAppend 回归 #349：Telegram webhook 必须
// 先完成 spool durable append 再回 200；append 失败返回可重试的 503，不能成功
// ACK 后丢事件。#729：叶子子测试在 synctest bubble 中以通道同步验证顺序。
func TestWebhookAdapterDoesNotAckBeforeDurableAppend(t *testing.T) {
	t.Run("AppendFailureReturns503WithoutACK", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newTelegramDurableSpool(errors.New("spool: disk full"))
			a := newTelegramDurableAdapter(t, sp)
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, telegramDurableRequest(t))

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("append failure status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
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
			sp := newTelegramDurableSpool(nil)
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseFn()
			sp.onAppend = func() {
				close(started)
				<-release
			}
			a := newTelegramDurableAdapter(t, sp)
			req := telegramDurableRequest(t)
			w := newTelegramTestResponseWriter()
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

			if w.code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", w.code, w.body.String())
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
