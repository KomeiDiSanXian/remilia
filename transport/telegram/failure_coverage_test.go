package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestTelegramPollingErrorPathsAndCancel(t *testing.T) {
	t.Run("Permanent400ReturnsError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"bad request"}`))
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
			Token:   "TOKEN",
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := a.Connect(context.Background()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if _, err := a.Recv(context.Background()); err == nil {
			t.Fatal("permanent 400 getUpdates should fail")
		}
	})

	t.Run("429HonorsRetryAfterDuringCancel", func(t *testing.T) {
		var calls atomic.Int32
		got429 := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/getMe"):
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
			case strings.HasSuffix(r.URL.Path, "/getUpdates"):
				n := calls.Add(1)
				if n == 1 {
					close(got429)
					_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":3600}}`))
					return
				}
				_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
			default:
				_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			}
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
			Token:   "TOKEN",
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.retryBase = time.Millisecond
		a.retryMax = 5 * time.Millisecond
		if err := a.Connect(context.Background()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := a.Recv(ctx)
			done <- err
		}()
		<-got429
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Recv err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Recv did not return after cancel during 429 retry wait")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("getUpdates calls = %d, want 1 (retry_after 3600s must delay retry)", got)
		}
	})

	t.Run("CancelDuringBackoff", func(t *testing.T) {
		gotErr := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
				return
			}
			close(gotErr)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":500,"description":"boom"}`))
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
			Token:   "TOKEN",
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.retryBase = time.Hour
		a.retryMax = time.Hour
		if err := a.Connect(context.Background()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := a.Recv(ctx)
			done <- err
		}()
		<-gotErr
		// 等后台进入退避等待后取消；无论是否进入，取消都必须让 Recv 返回。
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Recv err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Recv did not honor ctx cancel during backoff")
		}
	})
}

func TestTelegramWebhookNegativePaths(t *testing.T) {
	newWebhook := func(t *testing.T, secret string) *Adapter {
		t.Helper()
		api := &fakeAPI{}
		srv := httptest.NewServer(http.HandlerFunc(api.handler))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account:       identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
			Token:         "TOKEN",
			BaseURL:       srv.URL,
			Mode:          "webhook",
			ListenAddr:    "127.0.0.1:0",
			WebhookSecret: secret,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return a
	}
	valid := `{"update_id":9,"message":{"message_id":44,"date":1700000000,"chat":{"id":1,"type":"private"},"from":{"id":2,"first_name":"Bob"},"text":"hi"}}`

	t.Run("WrongSecretAndMalformed", func(t *testing.T) {
		a := newWebhook(t, "s3cret")
		do := func(method, body, secret string) int {
			req := httptest.NewRequest(method, "/telegram/webhook", strings.NewReader(body))
			if secret != "" {
				req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
			}
			rec := httptest.NewRecorder()
			a.handleWebhook(rec, req)
			return rec.Code
		}
		if code := do(http.MethodGet, "", ""); code != http.StatusMethodNotAllowed {
			t.Fatalf("GET status = %d, want 405", code)
		}
		if code := do(http.MethodPost, valid, "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("wrong secret status = %d, want 401", code)
		}
		if code := do(http.MethodPost, "{", "s3cret"); code != http.StatusBadRequest {
			t.Fatalf("malformed body status = %d, want 400", code)
		}
		if code := do(http.MethodPost, `{"update_id":0}`, "s3cret"); code != http.StatusBadRequest {
			t.Fatalf("missing update_id status = %d, want 400", code)
		}
		if code := do(http.MethodPost, strings.Repeat("x", maxWebhookBody+1), "s3cret"); code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized body status = %d, want 413", code)
		}
		if code := do(http.MethodPost, valid, "s3cret"); code != http.StatusOK {
			t.Fatalf("valid webhook status = %d, want 200", code)
		}
	})

	t.Run("QueueFullReturns503", func(t *testing.T) {
		a := newWebhook(t, "")
		for len(a.events) < cap(a.events) {
			a.events <- transport.Delivery{Receipt: "prefill"}
		}
		req := httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(valid))
		rec := httptest.NewRecorder()
		a.handleWebhook(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("queue full status = %d, want 503", rec.Code)
		}
	})
}

func TestTelegramSendErrorPaths(t *testing.T) {
	t.Run("InvalidCommandPayload", func(t *testing.T) {
		api := &fakeAPI{}
		a, _ := newAdapter(t, api)
		if _, err := a.Send(context.Background(), transport.RawCommand{Payload: []byte("{")}); err == nil {
			t.Fatal("Send invalid command JSON should fail")
		}
	})

	t.Run("APIErrorResponse", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch strings.TrimPrefix(r.URL.Path, "/botTOKEN/") {
			case "sendMessage":
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`))
			case "sendChatAction":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`unauthorized`))
			case "getMe":
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
			default:
				_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			}
		}))
		t.Cleanup(srv.Close)
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
			Token:   "TOKEN",
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		raw, err := a.Encode(effect.Effect{
			Action:  effect.ActionSend,
			Chat:    event.Chat{ID: "1"},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
		})
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if _, err := a.Send(context.Background(), raw); err == nil || !strings.Contains(err.Error(), "chat not found") {
			t.Fatalf("Send err = %v, want api error", err)
		}
		typingErr := a.SendTyping(context.Background(), "1")
		var apiErr *apiError
		if !errors.As(typingErr, &apiErr) || apiErr.Code != http.StatusUnauthorized {
			t.Fatalf("SendTyping err = %v, want apiError 401", typingErr)
		}
	})

	t.Run("MissingLocalFile", func(t *testing.T) {
		api := &fakeAPI{}
		a, _ := newAdapter(t, api)
		raw, err := a.Encode(effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "1"},
			Message: effect.Message{Segments: []event.Segment{{
				Type:  event.SegmentImage,
				Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(`"C:/no/such/file.png"`)},
			}}},
		})
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if _, err := a.Send(context.Background(), raw); err == nil {
			t.Fatal("Send with missing local file should fail")
		}
	})
}

func TestTelegramAckCommitCursorAndCloseEdges(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	ctx := context.Background()

	// 无效 receipt / cursor 都是 no-op，不改变 offset。
	for _, receipt := range []transport.Receipt{"", "bad:1", "tg:not-a-number"} {
		if err := a.Ack(ctx, receipt); err != nil {
			t.Fatalf("Ack(%q) = %v", receipt, err)
		}
	}
	for _, cursor := range []transport.Cursor{"", "bad", "tg:x", "tg:-3"} {
		if err := a.CommitCursor(ctx, cursor); err != nil {
			t.Fatalf("CommitCursor(%q) = %v", cursor, err)
		}
	}
	if a.offset != 0 {
		t.Fatalf("offset after invalid receipts = %d, want 0", a.offset)
	}
	if err := a.CommitCursor(ctx, "tg:9"); err != nil {
		t.Fatalf("CommitCursor(tg:9): %v", err)
	}
	if a.offset != 10 {
		t.Fatalf("offset after CommitCursor(tg:9) = %d, want 10", a.offset)
	}
	// 回退的 receipt 不得让 offset 倒退。
	if err := a.Ack(ctx, "tg:3"); err != nil {
		t.Fatalf("Ack(tg:3): %v", err)
	}
	if a.offset != 10 {
		t.Fatalf("offset after stale Ack = %d, want 10", a.offset)
	}

	t.Run("CloseIdempotentPolling", func(t *testing.T) {
		pollAPI := &fakeAPI{}
		pa, _ := newAdapter(t, pollAPI)
		if err := pa.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if err := pa.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := pa.Close(ctx); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if _, err := pa.Recv(ctx); err == nil {
			t.Fatal("Recv after Close should fail")
		}
	})

	t.Run("CloseIdempotentWebhook", func(t *testing.T) {
		hookAPI := &fakeAPI{}
		srv := httptest.NewServer(http.HandlerFunc(hookAPI.handler))
		t.Cleanup(srv.Close)
		wa, err := New(Config{
			Account:    identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
			Token:      "TOKEN",
			BaseURL:    srv.URL,
			Mode:       "webhook",
			ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("New webhook: %v", err)
		}
		if err := wa.Connect(ctx); err != nil {
			t.Fatalf("Connect webhook: %v", err)
		}
		if err := wa.Close(ctx); err != nil {
			t.Fatalf("Close webhook: %v", err)
		}
		if err := wa.Close(ctx); err != nil {
			t.Fatalf("second Close webhook: %v", err)
		}
	})
}
