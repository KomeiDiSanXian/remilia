package wechat

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type wechatDurableSpool struct {
	*spool.Memory
	calls     atomic.Int32
	appendErr error
	onAppend  func()
}

func newWechatDurableSpool(err error) *wechatDurableSpool {
	return &wechatDurableSpool{Memory: spool.NewMemory(), appendErr: err}
}

func (s *wechatDurableSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	s.calls.Add(1)
	if s.onAppend != nil {
		s.onAppend()
	}
	if s.appendErr != nil {
		return spool.Stored{}, s.appendErr
	}
	return s.Memory.Append(ctx, d)
}

type wechatTestResponseWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
	wrote  chan struct{}
	once   sync.Once
}

func newWechatTestResponseWriter() *wechatTestResponseWriter {
	return &wechatTestResponseWriter{header: make(http.Header), wrote: make(chan struct{})}
}

func (w *wechatTestResponseWriter) Header() http.Header { return w.header }
func (w *wechatTestResponseWriter) WriteHeader(code int) {
	w.code = code
	w.once.Do(func() { close(w.wrote) })
}
func (w *wechatTestResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	w.once.Do(func() { close(w.wrote) })
	return w.body.Write(p)
}

func newWechatDurableAdapter(t *testing.T, sp spool.Spool) (*Adapter, *wxCrypt) {
	t.Helper()
	crypt, aesKey := testCrypt(t)
	a, err := New(Config{
		Account:        identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:          "bot",
		Mode:           ModeWebhook,
		Token:          "token",
		EncodingAESKey: aesKey,
		ListenAddr:     "127.0.0.1:0",
		ReplayWindow:   5 * time.Minute,
		Now:            func() time.Time { return time.Unix(1700000001, 0) },
		Spool:          sp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a, crypt
}

func wechatDurableRequest(t *testing.T, crypt *wxCrypt) *http.Request {
	t.Helper()
	payload := `{"msgid":"m1","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"response_url":"http://example.invalid/hook","msgtype":"text","text":{"content":"/ping"}}`
	enc, err := crypt.Encrypt(payload)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	env, err := jsonx.Marshal(map[string]string{"encrypt": enc})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	q := url.Values{}
	q.Set("msg_signature", crypt.Signature("1700000001", "nonce", enc))
	q.Set("timestamp", "1700000001")
	q.Set("nonce", "nonce")
	return httptest.NewRequest(http.MethodPost, "/wechat/webhook?"+q.Encode(), bytes.NewReader(env))
}

// TestWebhookAdapterDoesNotAckBeforeDurableAppend 回归 #349：WeChat webhook 必须
// 先完成 spool durable append 再回 200；append 失败返回可重试的 503，不能成功
// ACK 后丢事件。#729：叶子子测试在 synctest bubble 中以通道同步验证顺序。
func TestWebhookAdapterDoesNotAckBeforeDurableAppend(t *testing.T) {
	t.Run("AppendFailureReturns503WithoutACK", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sp := newWechatDurableSpool(errors.New("spool: disk full"))
			a, crypt := newWechatDurableAdapter(t, sp)
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, wechatDurableRequest(t, crypt))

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
			sp := newWechatDurableSpool(nil)
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseFn()
			sp.onAppend = func() {
				close(started)
				<-release
			}
			a, crypt := newWechatDurableAdapter(t, sp)
			req := wechatDurableRequest(t, crypt)
			w := newWechatTestResponseWriter()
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
