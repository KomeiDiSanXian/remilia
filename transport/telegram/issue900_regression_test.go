package telegram

// 本文件是 #900 的确定性回归测试：
//   - Telegram 请求错误（含 *url.Error 包装）必须脱敏 bot token 与 endpoint URL，
//     并覆盖健康状态与 DLQ 错误文本；
//   - sendFile 与 call 必须共用 API 响应分类，429 retry_after 映射为
//     *transport.RateLimitedError，其余 API 错误保留状态/描述；
//   - stripBotCommand 只剥离首个命令 token 的 @bot 后缀，并按原始字节保留
//     其余空白（换行、制表符、连续空格与行尾空白）。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const issue900Token = "SUPER_SECRET_BOT_TOKEN"

func newIssue900Adapter(t *testing.T, token, baseURL string, client *http.Client) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "900"},
		Token:       token,
		BaseURL:     baseURL,
		HTTPClient:  client,
		PollTimeout: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func issue900MediaFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "issue900-media.bin")
	if err := os.WriteFile(path, []byte("issue-900-media-bytes"), 0o600); err != nil {
		t.Fatalf("write media: %v", err)
	}
	return path
}

func issue900TextCommand(t *testing.T, a *Adapter) transport.RawCommand {
	t.Helper()
	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "1"},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hello"}}},
	})
	if err != nil {
		t.Fatalf("Encode text: %v", err)
	}
	return raw
}

func issue900DocumentCommand(t *testing.T, a *Adapter, path string) transport.RawCommand {
	t.Helper()
	quoted, err := jsonx.Marshal(path)
	if err != nil {
		t.Fatalf("marshal path: %v", err)
	}
	raw, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "1"},
		Message: effect.Message{Segments: []event.Segment{{
			Type: event.SegmentFile,
			Name: filepath.Base(path),
			Extra: map[string]jsonx.RawMessage{
				"file_path": jsonx.RawMessage(quoted),
			},
		}}},
	})
	if err != nil {
		t.Fatalf("Encode document: %v", err)
	}
	return raw
}

// requireIssue900Redacted 断言错误顶层与可 Unwrap 链路都不含敏感文本，且错误链
// 不暴露携带完整请求 URL 的 *url.Error。
func requireIssue900Redacted(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("error = nil, want non-nil")
	}
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		for _, secret := range secrets {
			if secret != "" && strings.Contains(cur.Error(), secret) {
				t.Fatalf("error chain leaked %q in %q (top-level: %v)", secret, cur.Error(), err)
			}
		}
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		t.Fatalf("error chain exposes *url.Error with URL %q: %v", urlErr.URL, err)
	}
}

type issue900BlockingTransport struct {
	started chan struct{}
}

func (b *issue900BlockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// TestTelegramRequestErrorsRedactToken900 覆盖 #900 AC-1：网络/传输（含 *url.Error）、
// API 描述回显、非 JSON/损坏 JSON 解码与取消路径都不能泄漏 token 或 endpoint URL，
// 同时保留底层错误链（context 取消/超时）与 API 状态/描述语义。
func TestTelegramRequestErrorsRedactToken900(t *testing.T) {
	t.Run("network-error-methods", func(t *testing.T) {
		const token = issue900Token
		const baseURL = "http://127.0.0.1:1"
		client := &http.Client{Transport: roundTripErrorFunc(func(req *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: errors.New("dial failed")}
		})}
		a := newIssue900Adapter(t, token, baseURL, client)
		mediaPath := issue900MediaFile(t)
		textCmd := issue900TextCommand(t, a)
		docCmd := issue900DocumentCommand(t, a, mediaPath)
		cases := []struct {
			name string
			call func() error
		}{
			{"Send/sendMessage", func() error {
				_, err := a.Send(context.Background(), textCmd)
				return err
			}},
			{"Send/sendDocumentFile", func() error {
				_, err := a.Send(context.Background(), docCmd)
				return err
			}},
			{"Connect/getMe", func() error { return a.Connect(context.Background()) }},
			{"ResolveMedia/getFile", func() error {
				_, err := a.ResolveMedia(context.Background(), "file-1")
				return err
			}},
			{"GetUserInfo/getChat", func() error {
				_, err := a.GetUserInfo(context.Background(), "42")
				return err
			}},
			{"GetUserAvatarURL/getChat", func() error {
				_, err := a.GetUserAvatarURL(context.Background(), "42")
				return err
			}},
			{"SendTyping/sendChatAction", func() error {
				return a.SendTyping(context.Background(), "42")
			}},
			{"DownloadInboundMedia/getFile", func() error {
				_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1"})
				return err
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.call()
				requireIssue900Redacted(t, err, token, "bot"+token, baseURL, "/bot")
				if !strings.Contains(err.Error(), "dial failed") {
					t.Fatalf("error = %v, want underlying cause preserved", err)
				}
			})
		}
		if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1"}); !errors.Is(err, transport.ErrMediaDownload) {
			t.Fatalf("media network error = %v, want ErrMediaDownload", err)
		}
	})

	t.Run("network-cause-containing-url-and-query-base-url", func(t *testing.T) {
		const token = "123456:ABC-DEF_ghi"
		const baseURL = "http://example.test/prefix?probe=1"
		client := &http.Client{Transport: roundTripErrorFunc(func(req *http.Request) (*http.Response, error) {
			// 自定义 RoundTripper 自身把带 token 的请求 URL 拼进底层错误文本。
			return nil, fmt.Errorf("dial failed: %s", req.URL.String())
		})}
		a := newIssue900Adapter(t, token, baseURL, client)
		_, err := a.Send(context.Background(), issue900TextCommand(t, a))
		requireIssue900Redacted(t, err, token, "bot"+token, baseURL, "/bot", "/prefix", "probe=1")
		if !strings.Contains(err.Error(), "dial failed") {
			t.Fatalf("error = %v, want underlying cause preserved", err)
		}
	})

	t.Run("api-error-description-redacted", func(t *testing.T) {
		const token = "123456:ABC-DEF_ghi"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			desc := fmt.Sprintf("Bad Request: rejected %s at http://%s%s using %s",
				r.URL.Path, r.Host, r.URL.RequestURI(), token)
			body, err := jsonx.Marshal(map[string]any{
				"ok":          false,
				"error_code":  http.StatusBadRequest,
				"description": desc,
			})
			if err != nil {
				t.Errorf("marshal response: %v", err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)
		a := newIssue900Adapter(t, token, srv.URL, nil)
		mediaPath := issue900MediaFile(t)
		textCmd := issue900TextCommand(t, a)
		docCmd := issue900DocumentCommand(t, a, mediaPath)
		cases := []struct {
			name string
			call func() error
		}{
			{"Send/sendMessage", func() error {
				_, err := a.Send(context.Background(), textCmd)
				return err
			}},
			{"Send/sendDocumentFile", func() error {
				_, err := a.Send(context.Background(), docCmd)
				return err
			}},
			{"Connect/getMe", func() error { return a.Connect(context.Background()) }},
			{"ResolveMedia/getFile", func() error {
				_, err := a.ResolveMedia(context.Background(), "file-1")
				return err
			}},
			{"GetUserInfo/getChat", func() error {
				_, err := a.GetUserInfo(context.Background(), "42")
				return err
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.call()
				var apiErr *apiError
				if !errors.As(err, &apiErr) {
					t.Fatalf("err = %T %v, want *apiError", err, err)
				}
				if apiErr.Code != http.StatusBadRequest {
					t.Fatalf("apiError.Code = %d, want %d", apiErr.Code, http.StatusBadRequest)
				}
				if !strings.Contains(apiErr.Description, "Bad Request") {
					t.Fatalf("apiError.Description = %q, want preserved description", apiErr.Description)
				}
				requireIssue900Redacted(t, err, token, "bot"+token, srv.URL, "/bot")
			})
		}
	})

	t.Run("result-decode-error-redacted", func(t *testing.T) {
		const token = issue900Token
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			body, err := jsonx.Marshal(map[string]any{
				"ok":     true,
				"result": token + " http://" + r.Host + "/bot" + token + r.URL.Path,
			})
			if err != nil {
				t.Errorf("marshal response: %v", err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)
		a := newIssue900Adapter(t, token, srv.URL, nil)
		_, err := a.ResolveMedia(context.Background(), "file-1")
		if err == nil || !strings.Contains(err.Error(), "telegram: decode result") {
			t.Fatalf("ResolveMedia err = %v, want decode result error", err)
		}
		requireIssue900Redacted(t, err, token, "bot"+token, srv.URL, "/bot")
	})

	t.Run("invalid-base-url-request-error-redacted", func(t *testing.T) {
		const token = issue900Token
		const baseURL = "http://example.test/\nprefix"
		a := newIssue900Adapter(t, token, baseURL, nil)
		_, err := a.Send(context.Background(), issue900TextCommand(t, a))
		requireIssue900Redacted(t, err, token, "bot"+token, baseURL, "/bot")
	})

	t.Run("non-json-and-malformed-responses", func(t *testing.T) {
		const token = issue900Token
		mediaPath := issue900MediaFile(t)
		cases := []struct {
			name       string
			status     int
			body       string
			wantAPIErr bool
		}{
			{"non-json-500", http.StatusInternalServerError, "upstream failure " + token, true},
			{"malformed-json-502", http.StatusBadGateway, `{"ok":` + token, true},
			{"malformed-json-200", http.StatusOK, `{"ok":` + token, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				t.Cleanup(srv.Close)
				a := newIssue900Adapter(t, token, srv.URL, nil)
				textCmd := issue900TextCommand(t, a)
				docCmd := issue900DocumentCommand(t, a, mediaPath)
				for _, method := range []struct {
					name string
					cmd  transport.RawCommand
				}{
					{"sendMessage", textCmd},
					{"sendDocumentFile", docCmd},
				} {
					t.Run(method.name, func(t *testing.T) {
						_, err := a.Send(context.Background(), method.cmd)
						requireIssue900Redacted(t, err, token, "bot"+token, srv.URL, "/bot")
						var apiErr *apiError
						if tc.wantAPIErr {
							if !errors.As(err, &apiErr) {
								t.Fatalf("err = %T %v, want *apiError", err, err)
							}
							if apiErr.Code != tc.status {
								t.Fatalf("apiError.Code = %d, want %d", apiErr.Code, tc.status)
							}
							if !strings.Contains(apiErr.Description, "upstream failure") &&
								!strings.Contains(apiErr.Description, "ok") {
								t.Fatalf("apiError.Description = %q, want response description preserved", apiErr.Description)
							}
						} else {
							if errors.As(err, &apiErr) {
								t.Fatalf("malformed 200 err = %v, want decode error not apiError", err)
							}
							if !strings.Contains(err.Error(), "telegram: decode response (status 200)") {
								t.Fatalf("err = %v, want shared decode response error", err)
							}
						}
					})
				}
			})
		}
	})

	t.Run("canceled-request", func(t *testing.T) {
		const token = issue900Token
		const baseURL = "http://127.0.0.1:1"
		mediaPath := issue900MediaFile(t)
		for _, tc := range []struct {
			name  string
			media bool
		}{
			{"sendMessage", false},
			{"sendDocumentFile", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rt := &issue900BlockingTransport{started: make(chan struct{}, 1)}
				a := newIssue900Adapter(t, token, baseURL, &http.Client{Transport: rt})
				cmd := issue900TextCommand(t, a)
				if tc.media {
					cmd = issue900DocumentCommand(t, a, mediaPath)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, err := a.Send(ctx, cmd)
					done <- err
				}()
				select {
				case <-rt.started:
				case <-time.After(5 * time.Second):
					t.Fatal("request did not reach transport (deadlock guard)")
				}
				cancel()
				var err error
				select {
				case err = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("Send did not return after context cancel (deadlock guard)")
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v, want context.Canceled", err)
				}
				requireIssue900Redacted(t, err, token, "bot"+token, baseURL, "/bot")
				if !strings.Contains(err.Error(), "context canceled") {
					t.Fatalf("err = %v, want context canceled detail", err)
				}
			})
		}
	})
}

// TestTelegramConcurrentRequestErrorsRedacted900 覆盖 #900 并发行为矩阵：并发的
// 文本与媒体发送不共享可变错误状态，全部返回类型化且脱敏的错误。
func TestTelegramConcurrentRequestErrorsRedacted900(t *testing.T) {
	const token = issue900Token
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":30}}`))
	}))
	t.Cleanup(srv.Close)
	a := newIssue900Adapter(t, token, srv.URL, nil)
	mediaPath := issue900MediaFile(t)
	textCmd := issue900TextCommand(t, a)
	docCmd := issue900DocumentCommand(t, a, mediaPath)

	const workers = 8
	errs := make(chan error, workers*2)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := a.Send(context.Background(), textCmd)
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := a.Send(context.Background(), docCmd)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	got := 0
	for err := range errs {
		got++
		var limited *transport.RateLimitedError
		if !errors.As(err, &limited) || limited.After != 30*time.Second {
			t.Fatalf("concurrent Send err = %T %v, want RateLimitedError after 30s", err, err)
		}
		requireIssue900Redacted(t, err, token, "bot"+token, srv.URL, "/bot")
	}
	if got != workers*2 {
		t.Fatalf("received %d errors, want %d", got, workers*2)
	}
}

// TestTelegramHealthErrorsRedactToken900 覆盖 #900 AC-1 的健康/日志表面：
// LastError 与 runtime.Health().LastError 只能包含脱敏后的 Telegram API 错误。
func TestTelegramHealthErrorsRedactToken900(t *testing.T) {
	const token = issue900Token
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			body, err := jsonx.Marshal(map[string]any{
				"ok":          false,
				"error_code":  http.StatusUnauthorized,
				"description": "Unauthorized: bad token " + token + " at http://" + r.Host + r.URL.RequestURI(),
			})
			if err != nil {
				t.Errorf("marshal response: %v", err)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write(body)
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	t.Cleanup(srv.Close)

	t.Run("adapter-last-error", func(t *testing.T) {
		a := newIssue900Adapter(t, token, srv.URL, nil)
		if err := a.Connect(context.Background()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		_, err := a.Recv(context.Background())
		if err == nil {
			t.Fatal("Recv = nil error, want permanent 401")
		}
		var apiErr *apiError
		if !errors.As(err, &apiErr) || apiErr.Code != http.StatusUnauthorized {
			t.Fatalf("Recv err = %v, want *apiError 401", err)
		}
		requireIssue900Redacted(t, err, token, "bot"+token, srv.URL, "/bot")
		last := a.LastError()
		if last == nil {
			t.Fatal("LastError = nil, want recorded 401")
		}
		requireIssue900Redacted(t, last, token, "bot"+token, srv.URL, "/bot")
		if !strings.Contains(last.Error(), "401") {
			t.Fatalf("LastError = %v, want status 401", last)
		}
	})

	t.Run("runtime-health", func(t *testing.T) {
		a := newIssue900Adapter(t, token, srv.URL, nil)
		errCh := make(chan error, 1)
		rt, err := runtime.New(runtime.Config{
			Account: a.Identity(),
			Sources: []transport.Source{a},
			Codec:   a,
			Spool:   spool.NewMemory(),
			Handler: runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
			OnError: func(err error) {
				select {
				case errCh <- err:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("runtime.Start: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = rt.Stop(ctx)
		})
		select {
		case got := <-errCh:
			requireIssue900Redacted(t, got, token, "bot"+token, srv.URL, "/bot")
			if !strings.Contains(got.Error(), "401") {
				t.Fatalf("runtime OnError = %v, want 401 detail", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("runtime did not report permanent getUpdates error (deadlock guard)")
		}
		if rt.Ready() {
			t.Fatal("runtime Ready = true after permanent 401")
		}
		health := rt.Health()
		if health.LastError == "" || !strings.Contains(health.LastError, "401") {
			t.Fatalf("runtime health.LastError = %q, want 401 detail", health.LastError)
		}
		for _, secret := range []string{token, "bot" + token, srv.URL, "/bot"} {
			if strings.Contains(health.LastError, secret) {
				t.Fatalf("runtime health.LastError leaked %q: %q", secret, health.LastError)
			}
		}
	})
}

// TestTelegramOutboxDeadLetterErrorsRedactToken900 覆盖 #900 AC-1/AC-2 的 DLQ 与
// outbox 分类表面：死信保留错误类型（429 RateLimitedError / 400 apiError）但错误文本
// 不含 token/endpoint URL。
func TestTelegramOutboxDeadLetterErrorsRedactToken900(t *testing.T) {
	const token = issue900Token
	mediaPath := issue900MediaFile(t)

	runDeadLetter := func(t *testing.T, srv *httptest.Server, cmd transport.RawCommand) error {
		t.Helper()
		a := newIssue900Adapter(t, token, srv.URL, nil)
		deadCh := make(chan error, 1)
		o, err := effect.NewMemoryOutbox(context.Background(), effect.OutboxConfig{
			Workers:     1,
			MaxAttempts: 1,
			Send: func(ctx context.Context, _ effect.Effect) error {
				_, sendErr := a.Send(ctx, cmd)
				return sendErr
			},
			OnDeadLetter: func(_ effect.Effect, err error) {
				select {
				case deadCh <- err:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		t.Cleanup(func() { _ = o.Close(context.Background()) })
		if err := o.Enqueue(context.Background(), effect.Effect{
			ID:       "issue900",
			DedupKey: "issue900",
			ShardKey: "chat-1",
			Action:   effect.ActionSend,
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := o.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case deadErr := <-deadCh:
			return deadErr
		case <-time.After(5 * time.Second):
			t.Fatal("outbox did not produce a dead letter (deadlock guard)")
			return nil
		}
	}

	t.Run("api-error-dead-letter", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			body, err := jsonx.Marshal(map[string]any{
				"ok":          false,
				"error_code":  http.StatusBadRequest,
				"description": "Bad Request: chat not found for " + token + " at http://" + r.Host + r.URL.RequestURI(),
			})
			if err != nil {
				t.Errorf("marshal response: %v", err)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)
		a := newIssue900Adapter(t, token, srv.URL, nil)
		deadErr := runDeadLetter(t, srv, issue900TextCommand(t, a))
		var apiErr *apiError
		if !errors.As(deadErr, &apiErr) || apiErr.Code != http.StatusBadRequest {
			t.Fatalf("dead letter err = %v, want *apiError 400", deadErr)
		}
		if !strings.Contains(apiErr.Description, "chat not found") {
			t.Fatalf("dead letter description = %q, want chat not found preserved", apiErr.Description)
		}
		requireIssue900Redacted(t, deadErr, token, "bot"+token, srv.URL, "/bot")
	})

	t.Run("rate-limited-media-dead-letter", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":30}}`))
		}))
		t.Cleanup(srv.Close)
		a := newIssue900Adapter(t, token, srv.URL, nil)
		deadErr := runDeadLetter(t, srv, issue900DocumentCommand(t, a, mediaPath))
		var limited *transport.RateLimitedError
		if !errors.As(deadErr, &limited) {
			t.Fatalf("dead letter err = %T %v, want *transport.RateLimitedError", deadErr, deadErr)
		}
		if limited.After != 30*time.Second || limited.RetryAfter() != 30*time.Second {
			t.Fatalf("RateLimitedError.After = %s, want 30s", limited.After)
		}
		requireIssue900Redacted(t, deadErr, token, "bot"+token, srv.URL, "/bot")
	})
}

// TestTelegramSendFileRateLimitClassification900 覆盖 #900 AC-2：sendMessage 与
// sendDocumentFile 必须经过同一 API 响应分类器，429 retry_after 产生相同的
// *transport.RateLimitedError，其他错误保留状态/描述且错误类型一致。
func TestTelegramSendFileRateLimitClassification900(t *testing.T) {
	const token = issue900Token
	mediaPath := issue900MediaFile(t)

	type response struct {
		status int
		body   string
	}
	cases := []struct {
		name  string
		resp  response
		check func(t *testing.T, textErr, mediaErr error)
	}{
		{
			name: "http-429-with-retry-after",
			resp: response{
				status: http.StatusTooManyRequests,
				body:   `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":30}}`,
			},
			check: func(t *testing.T, textErr, mediaErr error) {
				for name, err := range map[string]error{"sendMessage": textErr, "sendDocumentFile": mediaErr} {
					var limited *transport.RateLimitedError
					if !errors.As(err, &limited) {
						t.Fatalf("%s err = %T %v, want *transport.RateLimitedError", name, err, err)
					}
					if limited.After != 30*time.Second || limited.RetryAfter() != 30*time.Second {
						t.Fatalf("%s After = %s, want 30s", name, limited.After)
					}
					if limited.Message != "Too Many Requests" {
						t.Fatalf("%s Message = %q, want Too Many Requests", name, limited.Message)
					}
				}
				if textErr.Error() != mediaErr.Error() {
					t.Fatalf("error mismatch: sendMessage=%q sendDocumentFile=%q", textErr, mediaErr)
				}
			},
		},
		{
			name: "json-429-at-http-200",
			resp: response{
				status: http.StatusOK,
				body:   `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":30}}`,
			},
			check: func(t *testing.T, textErr, mediaErr error) {
				for name, err := range map[string]error{"sendMessage": textErr, "sendDocumentFile": mediaErr} {
					var limited *transport.RateLimitedError
					if !errors.As(err, &limited) || limited.After != 30*time.Second {
						t.Fatalf("%s err = %T %v, want RateLimitedError after 30s", name, err, err)
					}
				}
			},
		},
		{
			name: "http-429-without-error-code",
			resp: response{
				status: http.StatusTooManyRequests,
				body:   `{"ok":false,"description":"Too Many Requests","parameters":{"retry_after":7}}`,
			},
			check: func(t *testing.T, textErr, mediaErr error) {
				for name, err := range map[string]error{"sendMessage": textErr, "sendDocumentFile": mediaErr} {
					var limited *transport.RateLimitedError
					if !errors.As(err, &limited) || limited.After != 7*time.Second {
						t.Fatalf("%s err = %T %v, want RateLimitedError after 7s", name, err, err)
					}
				}
			},
		},
		{
			name: "429-without-retry-after",
			resp: response{
				status: http.StatusTooManyRequests,
				body:   `{"ok":false,"error_code":429,"description":"Too Many Requests"}`,
			},
			check: func(t *testing.T, textErr, mediaErr error) {
				for name, err := range map[string]error{"sendMessage": textErr, "sendDocumentFile": mediaErr} {
					if _, ok := errors.AsType[*transport.RateLimitedError](err); ok {
						t.Fatalf("%s err = %v, unexpected RateLimitedError without retry_after", name, err)
					}
					var apiErr *apiError
					if !errors.As(err, &apiErr) || apiErr.Code != http.StatusTooManyRequests || apiErr.Description != "Too Many Requests" {
						t.Fatalf("%s err = %T %v, want *apiError 429 Too Many Requests", name, err, err)
					}
				}
				if textErr.Error() != mediaErr.Error() {
					t.Fatalf("error mismatch: sendMessage=%q sendDocumentFile=%q", textErr, mediaErr)
				}
			},
		},
		{
			name: "400-api-error",
			resp: response{
				status: http.StatusBadRequest,
				body:   `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`,
			},
			check: func(t *testing.T, textErr, mediaErr error) {
				for name, err := range map[string]error{"sendMessage": textErr, "sendDocumentFile": mediaErr} {
					var apiErr *apiError
					if !errors.As(err, &apiErr) || apiErr.Code != http.StatusBadRequest || apiErr.Description != "Bad Request: chat not found" {
						t.Fatalf("%s err = %T %v, want *apiError 400 with description", name, err, err)
					}
				}
				if textErr.Error() != mediaErr.Error() {
					t.Fatalf("error mismatch: sendMessage=%q sendDocumentFile=%q", textErr, mediaErr)
				}
			},
		},
		{
			name: "500-non-json",
			resp: response{
				status: http.StatusInternalServerError,
				body:   "upstream unavailable",
			},
			check: func(t *testing.T, textErr, mediaErr error) {
				for name, err := range map[string]error{"sendMessage": textErr, "sendDocumentFile": mediaErr} {
					var apiErr *apiError
					if !errors.As(err, &apiErr) || apiErr.Code != http.StatusInternalServerError || apiErr.Description != "upstream unavailable" {
						t.Fatalf("%s err = %T %v, want *apiError 500 with body description", name, err, err)
					}
				}
				if textErr.Error() != mediaErr.Error() {
					t.Fatalf("error mismatch: sendMessage=%q sendDocumentFile=%q", textErr, mediaErr)
				}
			},
		},
		{
			name: "200-malformed-json-with-token",
			resp: response{
				status: http.StatusOK,
				body:   `{"ok":` + token,
			},
			check: func(t *testing.T, textErr, mediaErr error) {
				for name, err := range map[string]error{"sendMessage": textErr, "sendDocumentFile": mediaErr} {
					if _, ok := errors.AsType[*apiError](err); ok {
						t.Fatalf("%s err = %v, malformed 200 must not classify as apiError", name, err)
					}
					if _, ok := errors.AsType[*transport.RateLimitedError](err); ok {
						t.Fatalf("%s err = %v, malformed 200 must not classify as RateLimitedError", name, err)
					}
					if !strings.Contains(err.Error(), "telegram: decode response (status 200)") {
						t.Fatalf("%s err = %v, want shared decode response error", name, err)
					}
				}
				if textErr.Error() != mediaErr.Error() {
					t.Fatalf("error mismatch: sendMessage=%q sendDocumentFile=%q", textErr, mediaErr)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paths := make(chan string, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				paths <- r.URL.Path
				w.WriteHeader(tc.resp.status)
				_, _ = w.Write([]byte(tc.resp.body))
			}))
			t.Cleanup(srv.Close)
			a := newIssue900Adapter(t, token, srv.URL, nil)
			textCmd := issue900TextCommand(t, a)
			docCmd := issue900DocumentCommand(t, a, mediaPath)

			_, textErr := a.Send(context.Background(), textCmd)
			if got := <-paths; got != "/bot"+token+"/sendMessage" {
				t.Fatalf("sendMessage request path = %q", got)
			}
			_, mediaErr := a.Send(context.Background(), docCmd)
			if got := <-paths; got != "/bot"+token+"/sendDocumentFile" {
				t.Fatalf("sendDocumentFile request path = %q", got)
			}
			if textErr == nil || mediaErr == nil {
				t.Fatalf("errors = (%v, %v), want non-nil for both", textErr, mediaErr)
			}
			requireIssue900Redacted(t, textErr, token, "bot"+token, srv.URL, "/bot")
			requireIssue900Redacted(t, mediaErr, token, "bot"+token, srv.URL, "/bot")
			tc.check(t, textErr, mediaErr)
		})
	}
}

// TestStripBotCommandPreservesWhitespace900 覆盖 #900 AC-3：只移除首个命令 token
// 上匹配的 @username 后缀，参数部分的换行/制表符/连续空格/行尾空白逐字节保留。
func TestStripBotCommandPreservesWhitespace900(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		username string
		want     string
	}{
		{
			name:     "issue-probe",
			text:     "/echo@mybot a\nb  c",
			username: "mybot",
			want:     "/echo a\nb  c",
		},
		{
			name:     "newlines-tabs-repeated-spaces-preserved",
			text:     "/echo@mybot\n\nline1\t line2  \tend\n",
			username: "mybot",
			want:     "/echo\n\nline1\t line2  \tend\n",
		},
		{
			name:     "crlf-preserved",
			text:     "/echo@MyBot\r\narg\t x",
			username: "mybot",
			want:     "/echo\r\narg\t x",
		},
		{
			name:     "no-suffix-unchanged",
			text:     "/echo a\nb  c",
			username: "mybot",
			want:     "/echo a\nb  c",
		},
		{
			name:     "no-args",
			text:     "/echo@mybot",
			username: "mybot",
			want:     "/echo",
		},
		{
			name:     "trailing-spaces",
			text:     "/echo@mybot   ",
			username: "mybot",
			want:     "/echo   ",
		},
		{
			name:     "case-insensitive-suffix",
			text:     "/echo@mYbOt\targ  x",
			username: "MyBot",
			want:     "/echo\targ  x",
		},
		{
			name:     "other-bot-suffix-unchanged",
			text:     "/echo@otherbot a  b",
			username: "mybot",
			want:     "/echo@otherbot a  b",
		},
		{
			name:     "suffix-in-argument-unchanged",
			text:     "/echo foo@mybot  bar",
			username: "mybot",
			want:     "/echo foo@mybot  bar",
		},
		{
			name:     "later-command-token-unchanged",
			text:     "/echo@mybot /other@mybot  x",
			username: "mybot",
			want:     "/echo /other@mybot  x",
		},
		{
			name:     "partial-suffix-unchanged",
			text:     "/echo@mybotx a",
			username: "mybot",
			want:     "/echo@mybotx a",
		},
		{
			name:     "suffix-inside-token-unchanged",
			text:     "/echo@mybot,arg  a",
			username: "mybot",
			want:     "/echo@mybot,arg  a",
		},
		{
			name:     "empty-username-unchanged",
			text:     "/echo@mybot a\nb",
			username: "",
			want:     "/echo@mybot a\nb",
		},
		{
			name:     "non-command-unchanged",
			text:     "hello /echo@mybot a",
			username: "mybot",
			want:     "hello /echo@mybot a",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripBotCommand(tc.text, tc.username); got != tc.want {
				t.Fatalf("stripBotCommand(%q, %q) = %q, want %q", tc.text, tc.username, got, tc.want)
			}
		})
	}

	t.Run("decode-preserves-command-remainder", func(t *testing.T) {
		a := newIssue900Adapter(t, issue900Token, "http://127.0.0.1:1", nil)
		a.botUsername = "mybot"
		payload, err := jsonx.Marshal(map[string]any{
			"update_id": 900,
			"message": map[string]any{
				"message_id": 1,
				"date":       1700000000,
				"chat":       map[string]any{"id": -1001, "type": "supergroup"},
				"from":       map[string]any{"id": 5, "first_name": "Alice"},
				"text":       "/echo@mybot a\nb  c",
			},
		})
		if err != nil {
			t.Fatalf("marshal update: %v", err)
		}
		ev, err := a.Decode(transport.Delivery{Receipt: "tg:900", Raw: transport.RawEvent{Payload: payload}})
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if len(ev.Segments) != 1 || ev.Segments[0].Type != event.SegmentText || ev.Segments[0].Text != "/echo a\nb  c" {
			t.Fatalf("segments = %+v, want text %q", ev.Segments, "/echo a\nb  c")
		}
	})
}
