package satori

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
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type satoriDurableSpool struct {
	*spool.Memory
	calls     atomic.Int32
	mu        sync.Mutex
	appendErr error
	onAppend  func(context.Context) error
}

func newSatoriDurableSpool(err error) *satoriDurableSpool {
	return &satoriDurableSpool{Memory: spool.NewMemory(), appendErr: err}
}

func (s *satoriDurableSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.calls.Add(1)
	s.mu.Lock()
	hook := s.onAppend
	appendErr := s.appendErr
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return spool.Stored{}, err
		}
	}
	if appendErr != nil {
		return spool.Stored{}, appendErr
	}
	return s.Memory.Append(ctx, d)
}

type satoriTestResponseWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
	wrote  chan struct{}
	once   sync.Once
}

func newSatoriTestResponseWriter() *satoriTestResponseWriter {
	return &satoriTestResponseWriter{header: make(http.Header), wrote: make(chan struct{})}
}

func (w *satoriTestResponseWriter) Header() http.Header { return w.header }
func (w *satoriTestResponseWriter) WriteHeader(code int) {
	w.code = code
	w.once.Do(func() { close(w.wrote) })
}
func (w *satoriTestResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	w.once.Do(func() { close(w.wrote) })
	return w.body.Write(p)
}

func satoriDurableRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/satori/webhook", strings.NewReader(body))
	req.Header.Set("Satori-Opcode", "0")
	req.Header.Set("Authorization", "Bearer tok")
	return req
}

func newSatoriDurableAdapter(t *testing.T, sp spool.Spool) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL:  "http://127.0.0.1:1",
		Token:      "tok",
		Mode:       "webhook",
		ListenAddr: "127.0.0.1:0",
		Spool:      sp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

// TestWebhookAdapterDoesNotAckBeforeDurableAppend 回归 #537：Satori webhook
// 配置 spool 时必须在返回 2xx 前完成 durable Append；append 失败返回可重试
// 的 503 且不把事件放入内存队列；未配置 spool 时保持旧参考行为。
// #729：叶子子测试在 synctest bubble 中以通道同步验证顺序，Close/Cleanup 也在
// bubble 内完成。
func TestWebhookAdapterDoesNotAckBeforeDurableAppend(t *testing.T) {
	t.Run("AppendFailureReturns503WithoutACK", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newSatoriDurableSpool(errors.New("spool: disk full"))
			a := newSatoriDurableAdapter(t, sp)
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, satoriDurableRequest(sampleEvent))

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("append failure status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
			}
			if got := sp.calls.Load(); got != 1 {
				t.Fatalf("Spool.Append calls = %d, want 1", got)
			}
			if got := len(a.events); got != 0 {
				t.Fatalf("append failure enqueued %d event(s)", got)
			}
			stats := sp.Stats()
			if stats.Appended != 0 || stats.Deduped != 0 {
				t.Fatalf("spool stats = %+v, want no persisted row", stats)
			}
		})
	})

	t.Run("AppendBeforeACK", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newSatoriDurableSpool(nil)
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseFn()
			sp.onAppend = func(context.Context) error {
				close(started)
				<-release
				return nil
			}
			a := newSatoriDurableAdapter(t, sp)
			w := newSatoriTestResponseWriter()
			req := satoriDurableRequest(sampleEvent)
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
				t.Fatalf("response = %d %q, want 200", w.code, w.body.String())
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
			if items[0].Receipt != delivered.Receipt || delivered.Receipt != "satori:11" {
				t.Fatalf("persisted receipt = %q, enqueued receipt = %q, want satori:11", items[0].Receipt, delivered.Receipt)
			}
			if delivered.Cursor == nil || *delivered.Cursor != "satori:11" {
				t.Fatalf("enqueued cursor = %v, want satori:11", delivered.Cursor)
			}
		})
	})

	t.Run("HashReceiptWhenSNMissingDeduplicatesRetry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newSatoriDurableSpool(nil)
			a := newSatoriDurableAdapter(t, sp)
			body := `{"type":"message-created","timestamp":1700000000,"message":{"id":"m-hash","content":"hi","channel":{"id":"c1","type":0},"user":{"id":"u1","name":"a"}}}`
			for range 2 {
				rec := httptest.NewRecorder()
				a.handleWebhook(rec, satoriDurableRequest(body))
				if rec.Code != http.StatusOK {
					t.Fatalf("hash receipt webhook status = %d, want 200", rec.Code)
				}
			}
			if got := sp.calls.Load(); got != 2 {
				t.Fatalf("Spool.Append calls = %d, want 2", got)
			}
			stats := sp.Stats()
			if stats.Appended != 1 || stats.Deduped != 1 {
				t.Fatalf("spool stats = %+v, want appended=1 deduped=1", stats)
			}
			var delivered transport.Delivery
			select {
			case delivered = <-a.events:
			default:
				t.Fatal("delivery not enqueued")
			}
			if !strings.HasPrefix(string(delivered.Receipt), "satori:hash:") {
				t.Fatalf("hash receipt = %q, want satori:hash: prefix", delivered.Receipt)
			}
			synctest.Wait()
			var second transport.Delivery
			select {
			case second = <-a.events:
			default:
				t.Fatal("retry delivery not enqueued")
			}
			if second.Receipt != delivered.Receipt {
				t.Fatalf("retry receipt = %q, want stable %q", second.Receipt, delivered.Receipt)
			}
		})
	})

	t.Run("CanceledAppendDoesNotACKOrEnqueue", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newSatoriDurableSpool(nil)
			started := make(chan struct{})
			sp.onAppend = func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			a := newSatoriDurableAdapter(t, sp)
			ctx, cancel := context.WithCancel(context.Background())
			req := satoriDurableRequest(sampleEvent).WithContext(ctx)
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.handleWebhook(rec, req)
			}()
			synctest.Wait()
			select {
			case <-started:
			default:
				t.Fatal("Spool.Append was not called")
			}
			cancel()
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatal("webhook handler did not return after cancellation")
			}
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("canceled append status = %d, want 503", rec.Code)
			}
			if got := len(a.events); got != 0 {
				t.Fatalf("canceled append enqueued %d event(s)", got)
			}
		})
	})

	t.Run("CloseBeforeDrainLeavesEventPersisted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newSatoriDurableSpool(nil)
			a := newSatoriDurableAdapter(t, sp)
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, satoriDurableRequest(sampleEvent))
			if rec.Code != http.StatusOK {
				t.Fatalf("webhook status = %d, want 200", rec.Code)
			}
			// 模拟进程关闭：平台已收到 200，但 runtime 尚未 Recv/Commit；事件必须
			// 已在 spool 中可恢复。
			if err := a.Close(context.Background()); err != nil {
				t.Fatalf("Close: %v", err)
			}
			items, err := sp.Read(context.Background(), "")
			if err != nil || len(items) != 1 || items[0].Receipt != "satori:11" {
				t.Fatalf("spool after close = %+v %v, want persisted satori:11", items, err)
			}
		})
	})

	t.Run("NoSpoolPreservesReferenceBehavior", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newSatoriDurableAdapter(t, nil)
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, satoriDurableRequest(sampleEvent))
			if rec.Code != http.StatusOK {
				t.Fatalf("no-spool webhook status = %d, want 200", rec.Code)
			}
			var delivered transport.Delivery
			select {
			case delivered = <-a.events:
			default:
				t.Fatal("no-spool delivery not enqueued")
			}
			if delivered.Receipt != "satori:11" {
				t.Fatalf("no-spool receipt = %q, want satori:11", delivered.Receipt)
			}
		})
	})
}

// TestWebhookEventReplaysAcrossCloseAndRuntimeRestart 集成测试 #537：webhook
// 返回 200 后、runtime 消费前关闭适配器模拟崩溃；同一 spool 上重启 runtime
// 必须 replay 已持久化的事件，证明平台 ACK 前已完成 durable append。
func TestWebhookEventReplaysAcrossCloseAndRuntimeRestart(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"}
	sp := newSatoriDurableSpool(nil)
	a := newSatoriDurableAdapter(t, sp)
	rec := httptest.NewRecorder()
	a.handleWebhook(rec, satoriDurableRequest(sampleEvent))
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook status = %d, want 200", rec.Code)
	}
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("Close before drain: %v", err)
	}
	if len(a.events) != 1 {
		t.Fatalf("event enqueued in memory = %d, want 1 (never drained)", len(a.events))
	}

	src := mock.NewSource(account)
	handled := make(chan event.Event, 1)
	rt, err := runtime.New(runtime.Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   a,
		Spool:   sp,
		Handler: runtime.HandlerFunc(func(_ context.Context, ev event.Event) error {
			handled <- ev
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("runtime.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	})
	select {
	case ev := <-handled:
		if ev.Platform != "satori" || ev.DedupKey != "satori:11" || ev.Chat.ID != "c1" || ev.Sender.ID != "u1" {
			t.Fatalf("replayed event = %+v, want satori:11 chat c1 sender u1", ev)
		}
	case <-ctx.Done():
		t.Fatal("persisted Satori webhook event was not replayed")
	}
}
