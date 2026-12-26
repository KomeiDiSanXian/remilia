package discord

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

	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type discordDurableSpool struct {
	*spool.Memory
	calls     atomic.Int32
	appendErr error
	onAppend  func()
}

func newDiscordDurableSpool(err error) *discordDurableSpool {
	return &discordDurableSpool{Memory: spool.NewMemory(), appendErr: err}
}

func (s *discordDurableSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.calls.Add(1)
	if s.onAppend != nil {
		s.onAppend()
	}
	if s.appendErr != nil {
		return spool.Stored{}, s.appendErr
	}
	return s.Memory.Append(ctx, d)
}

type discordTestResponseWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
	wrote  chan struct{}
	once   sync.Once
}

func newDiscordTestResponseWriter() *discordTestResponseWriter {
	return &discordTestResponseWriter{header: make(http.Header), wrote: make(chan struct{})}
}

func (w *discordTestResponseWriter) Header() http.Header { return w.header }
func (w *discordTestResponseWriter) WriteHeader(code int) {
	w.code = code
	w.once.Do(func() { close(w.wrote) })
}
func (w *discordTestResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	w.once.Do(func() { close(w.wrote) })
	return w.body.Write(p)
}

// TestWebhookAdapterDoesNotAckBeforeDurableAppend 回归 #349：Discord interactions
// 必须先把交互事件 durable append 到 spool，再入队并回 {"type":5} deferred ACK；
// append 失败返回可重试的 503，不能成功 ACK 后丢事件。
// #729：叶子子测试在 synctest bubble 中以通道同步验证顺序。
func TestWebhookAdapterDoesNotAckBeforeDurableAppend(t *testing.T) {
	t.Run("AppendFailureReturns503WithoutACK", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newDiscordDurableSpool(errors.New("spool: disk full"))
			a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 2, Spool: sp})
			rec := httptest.NewRecorder()
			a.handleInteraction(rec, signedInteractionRequest(t, priv, interactionQueueTestBody))

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("append failure status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), `"type":5`) {
				t.Fatalf("append failure must not return deferred ACK: %s", rec.Body.String())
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
			sp := newDiscordDurableSpool(nil)
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseFn()
			sp.onAppend = func() {
				close(started)
				<-release
			}
			a, priv := newInteractionTestAdapter(t, Config{EventBufferSize: 2, Spool: sp})
			req := signedInteractionRequest(t, priv, interactionQueueTestBody)
			w := newDiscordTestResponseWriter()
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.handleInteraction(w, req)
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

			if w.code != http.StatusOK || w.body.String() != `{"type":5}` {
				t.Fatalf("response = %d %q, want 200 deferred ACK", w.code, w.body.String())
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
