package onebot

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
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type onebotRoundTripFunc func(*http.Request) (*http.Response, error)

func (f onebotRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type onebotTrackingBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *onebotTrackingBody) Close() error {
	b.closed.Store(true)
	return nil
}

func onebotHTTPPostCommand(t *testing.T) transport.RawCommand {
	t.Helper()
	raw, err := jsonx.Marshal(map[string]any{
		"action": "send_group_msg",
		"params": map[string]any{"group_id": "1", "message": []any{map[string]any{
			"type": "text", "data": map[string]any{"text": "hi"},
		}}},
	})
	if err != nil {
		t.Fatalf("marshal command: %v", err)
	}
	return transport.RawCommand{Payload: raw}
}

func newOneBotHTTPPostTestAdapter(t *testing.T, cfg Config, connect bool) *Adapter {
	t.Helper()
	cfg.Account = identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"}
	cfg.Mode = "http_post"
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:0"
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if connect {
		if err := a.Connect(t.Context()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = a.Close(closeCtx)
		})
	}
	return a
}

// TestOneBotHTTPPostSendUsesConfiguredHTTPClient678 回归 #678：http_post Send 必须
// 使用注入的 HTTPClient（保留自定义 RoundTripper/传输策略），同时保持 Authorization、
// Content-Type、echo 注入、retcode 校验与响应体关闭语义。
func TestOneBotHTTPPostSendUsesConfiguredHTTPClient678(t *testing.T) {
	var calls atomic.Int32
	var gotAuth, gotContentType, gotMethod, gotURL string
	var gotAction string
	var gotEcho string
	body := &onebotTrackingBody{Reader: strings.NewReader(`{"status":"ok","retcode":0}`)}
	client := &http.Client{Transport: onebotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		gotMethod = req.Method
		gotURL = req.URL.String()
		gotAuth = req.Header.Get("Authorization")
		gotContentType = req.Header.Get("Content-Type")
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		var obj struct {
			Action string `json:"action"`
			Echo   string `json:"echo"`
		}
		if err := jsonx.Unmarshal(raw, &obj); err != nil {
			return nil, err
		}
		gotAction = obj.Action
		gotEcho = obj.Echo
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       body,
			Request:    req,
		}, nil
	})}

	a := newOneBotHTTPPostTestAdapter(t, Config{
		APIURL:      "http://onebot.invalid/api",
		AccessToken: "onebot-access-token-678",
		HTTPClient:  client,
		APITimeout:  time.Second,
	}, true)

	receipt, err := a.Send(t.Context(), onebotHTTPPostCommand(t))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("custom RoundTripper calls = %d, want 1 (http_post ignored configured HTTPClient)", calls.Load())
	}
	if gotMethod != http.MethodPost || gotURL != "http://onebot.invalid/api" {
		t.Fatalf("request = %s %s, want POST http://onebot.invalid/api", gotMethod, gotURL)
	}
	if gotAuth != "Bearer onebot-access-token-678" {
		t.Fatalf("Authorization = %q, want bearer token", gotAuth)
	}
	if gotContentType != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", gotContentType)
	}
	if gotAction != "send_group_msg" {
		t.Fatalf("action = %q, want send_group_msg", gotAction)
	}
	if gotEcho == "" || gotEcho != string(receipt) {
		t.Fatalf("echo = %q, receipt = %q, want equal non-empty", gotEcho, receipt)
	}
	if !body.closed.Load() {
		t.Fatal("response body was not closed after Send")
	}
}

// TestOneBotHTTPPostClientSelectionAndErrorMapping678 回归 #678：nil HTTPClient
// 必须构造带 APITimeout 的有界默认客户端，注入客户端保持原指针；retcode 与传输
// 错误继续返回给调用方/outbox。
func TestOneBotHTTPPostClientSelectionAndErrorMapping678(t *testing.T) {
	t.Run("NilUsesBoundedDefaultClient", func(t *testing.T) {
		a := newOneBotHTTPPostTestAdapter(t, Config{
			APIURL:     "http://127.0.0.1:1",
			APITimeout: 3 * time.Second,
		}, false)
		if a.client == nil || a.httpClient() != a.client {
			t.Fatal("adapter client not initialized")
		}
		if a.client == http.DefaultClient || a.httpClient() == http.DefaultClient {
			t.Fatal("nil HTTPClient fell back to unbounded http.DefaultClient")
		}
		if a.client.Timeout != 3*time.Second {
			t.Fatalf("default client timeout = %v, want 3s (APITimeout)", a.client.Timeout)
		}
	})

	t.Run("ZeroAPITimeoutUsesSafeDefault", func(t *testing.T) {
		a := newOneBotHTTPPostTestAdapter(t, Config{APIURL: "http://127.0.0.1:1"}, false)
		if a.cfg.APITimeout != 10*time.Second {
			t.Fatalf("APITimeout default = %v, want 10s", a.cfg.APITimeout)
		}
		if a.client == nil || a.client.Timeout != 10*time.Second {
			t.Fatalf("default client = %+v, want timeout 10s", a.client)
		}
	})

	t.Run("InjectedClientPreserved", func(t *testing.T) {
		custom := &http.Client{Timeout: 7 * time.Second}
		a := newOneBotHTTPPostTestAdapter(t, Config{
			APIURL:     "http://127.0.0.1:1",
			HTTPClient: custom,
		}, false)
		if a.httpClient() != custom {
			t.Fatal("injected HTTPClient was not preserved")
		}
	})

	t.Run("NonZeroRetcodeReturnsErrorAndClosesBody", func(t *testing.T) {
		body := &onebotTrackingBody{Reader: strings.NewReader(`{"status":"failed","retcode":1404,"message":"bad"}`)}
		client := &http.Client{Transport: onebotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}, nil
		})}
		a := newOneBotHTTPPostTestAdapter(t, Config{
			APIURL:     "http://127.0.0.1:1",
			HTTPClient: client,
			APITimeout: time.Second,
		}, false)
		_, err := a.Send(t.Context(), onebotHTTPPostCommand(t))
		if err == nil || !strings.Contains(err.Error(), "retcode 1404") {
			t.Fatalf("Send error = %v, want retcode 1404", err)
		}
		if !body.closed.Load() {
			t.Fatal("response body was not closed on retcode error")
		}
	})

	t.Run("TransportErrorSurfaces", func(t *testing.T) {
		boom := errors.New("custom transport failure 678")
		client := &http.Client{Transport: onebotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, boom
		})}
		a := newOneBotHTTPPostTestAdapter(t, Config{
			APIURL:     "http://127.0.0.1:1",
			HTTPClient: client,
			APITimeout: time.Second,
		}, false)
		_, err := a.Send(t.Context(), onebotHTTPPostCommand(t))
		if !errors.Is(err, boom) {
			t.Fatalf("Send error = %v, want custom transport error", err)
		}
		if !effect.Retryable(err) {
			t.Fatalf("effect.Retryable(%v) = false, want retryable", err)
		}
	})
}

// TestOneBotHTTPPostSendAPITimeoutPropagation678 使用 synctest 虚拟时钟与可注入
// RoundTripper：sendHTTP 必须给请求上下文设置有界 deadline，到期后取消请求并返回
// context.DeadlineExceeded，不依赖真实等待或机器性能。
func TestOneBotHTTPPostSendAPITimeoutPropagation678(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadlineSeen := make(chan struct{})
		client := &http.Client{Transport: onebotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if _, ok := req.Context().Deadline(); !ok {
				return nil, errors.New("request context has no deadline")
			}
			close(deadlineSeen)
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		a := newOneBotHTTPPostTestAdapter(t, Config{
			APIURL:     "http://onebot.invalid/api",
			HTTPClient: client,
			APITimeout: 30 * time.Second,
		}, false)
		_, err := a.Send(context.Background(), onebotHTTPPostCommand(t))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Send error = %v, want context.DeadlineExceeded", err)
		}
		select {
		case <-deadlineSeen:
		default:
			t.Fatal("RoundTripper did not observe request deadline")
		}
	})
}

// TestOneBotHTTPPostSendContextCancellation678 验证调用方取消上下文会中止阻塞请求，
// 传输层观察到取消并返回 context.Canceled，资源可回收。
func TestOneBotHTTPPostSendContextCancellation678(t *testing.T) {
	entered := make(chan struct{})
	client := &http.Client{Transport: onebotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		close(entered)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	a := newOneBotHTTPPostTestAdapter(t, Config{
		APIURL:     "http://onebot.invalid/api",
		HTTPClient: client,
		APITimeout: time.Hour,
	}, false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := a.Send(ctx, onebotHTTPPostCommand(t))
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach RoundTripper")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Send error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send did not abort after context cancellation")
	}

	// 已取消的上下文必须在发起请求前/传输边界立即失败，不产生成功结果。
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	preClient := &http.Client{Transport: onebotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return nil, errors.New("transport called with active context")
	})}
	pre := newOneBotHTTPPostTestAdapter(t, Config{
		APIURL:     "http://onebot.invalid/api",
		HTTPClient: preClient,
		APITimeout: time.Second,
	}, false)
	if _, err := pre.Send(preCtx, onebotHTTPPostCommand(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled Send error = %v, want context.Canceled", err)
	}
}

// TestOneBotHTTPPostSendBlockedServerTimeout678 使用真实 httptest 阻塞服务与有界
// APITimeout：nil HTTPClient 时 Send 必须在超时后返回错误，服务端观察到请求上下文
// 取消，Send 返回后 handler goroutine 退出、无资源泄漏。测试只验证结果与显式超时
// 边界，不断言耗时。
func TestOneBotHTTPPostSendBlockedServerTimeout678(t *testing.T) {
	started := make(chan struct{})
	handlerDone := make(chan struct{})
	release := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-release:
		}
		close(handlerDone)
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		srv.Close()
	})

	a := newOneBotHTTPPostTestAdapter(t, Config{
		APIURL:     srv.URL,
		APITimeout: 150 * time.Millisecond,
	}, true)

	result := make(chan error, 1)
	go func() {
		_, err := a.Send(context.Background(), onebotHTTPPostCommand(t))
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		releaseOnce.Do(func() { close(release) })
		t.Fatal("blocked server did not receive request")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			releaseOnce.Do(func() { close(release) })
			t.Fatalf("Send error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(5 * time.Second):
		releaseOnce.Do(func() { close(release) })
		t.Fatal("Send blocked beyond explicit APITimeout boundary")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked server handler did not exit after release")
	}
}

// TestOneBotHTTPPostBlockedServerCancel678 验证调用方取消会及时打断真实阻塞请求并
// 释放服务端 handler。
func TestOneBotHTTPPostBlockedServerCancel678(t *testing.T) {
	started := make(chan struct{})
	handlerDone := make(chan struct{})
	release := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-release:
		}
		close(handlerDone)
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		srv.Close()
	})

	a := newOneBotHTTPPostTestAdapter(t, Config{
		APIURL:     srv.URL,
		APITimeout: time.Hour,
	}, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := a.Send(ctx, onebotHTTPPostCommand(t))
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		releaseOnce.Do(func() { close(release) })
		t.Fatal("blocked server did not receive request")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			releaseOnce.Do(func() { close(release) })
			t.Fatalf("Send error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		releaseOnce.Do(func() { close(release) })
		t.Fatal("Send did not abort after context cancellation")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked server handler did not exit after release")
	}
}

// TestOneBotHTTPPostStalledServerFileOutboxDeadLetters678 集成 fileoutbox：detached
// context 下 Send 仍受 APITimeout 约束，停滞 API 错误按有限次数重试后进入 DLQ，
// WaitIdle/Close 不被永久阻塞；随后验证瞬态停滞恢复后下一次尝试成功提交。
func TestOneBotHTTPPostStalledServerFileOutboxDeadLetters678(t *testing.T) {
	t.Run("DeadLetterAfterAttempts", func(t *testing.T) {
		release := make(chan struct{})
		var releaseOnce sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(release) })
			srv.Close()
		})
		a := newOneBotHTTPPostTestAdapter(t, Config{
			APIURL:     srv.URL,
			APITimeout: 60 * time.Millisecond,
		}, false)

		var errMu sync.Mutex
		var sendErrors []error
		deadLetters := make(chan error, 1)
		outbox, err := fileoutbox.OpenAndStart(context.Background(), fileoutbox.Config{
			Dir:         t.TempDir(),
			Workers:     1,
			QueueSize:   8,
			MaxAttempts: 2,
			RetryDelay:  0,
			ReplyPolicy: effect.ReplyPolicyFail,
			Send: func(ctx context.Context, e effect.Effect) error {
				cmd, err := a.Encode(e)
				if err != nil {
					return err
				}
				_, err = a.Send(ctx, cmd)
				return err
			},
			OnError: func(_ effect.Effect, err error) {
				errMu.Lock()
				sendErrors = append(sendErrors, err)
				errMu.Unlock()
			},
			OnDeadLetter: func(_ effect.Effect, err error) {
				select {
				case deadLetters <- err:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("OpenAndStart: %v", err)
		}
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(release) })
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = outbox.Close(closeCtx)
		})

		eff := effect.Effect{
			ID:       "effect-stalled-678",
			DedupKey: "effect:stalled-678",
			ShardKey: "shard:g1",
			Action:   effect.ActionSend,
			Chat:     event.Chat{ID: "g1", IsGroup: true},
			Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
		}
		if err := outbox.Enqueue(context.Background(), eff); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := outbox.WaitIdle(waitCtx); err != nil {
			releaseOnce.Do(func() { close(release) })
			t.Fatalf("WaitIdle: %v (stalled Send blocked outbox worker)", err)
		}
		select {
		case err := <-deadLetters:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("dead-letter error = %v, want context.DeadlineExceeded", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stalled send did not reach dead-letter callback")
		}
		errMu.Lock()
		gotErrors := append([]error(nil), sendErrors...)
		errMu.Unlock()
		if len(gotErrors) != 2 {
			t.Fatalf("OnError calls = %d, want 2 attempts before DLQ", len(gotErrors))
		}
		for i, sendErr := range gotErrors {
			if !errors.Is(sendErr, context.DeadlineExceeded) {
				t.Fatalf("attempt %d error = %v, want context.DeadlineExceeded", i+1, sendErr)
			}
		}
	})

	t.Run("TransientStallRecoversOnNextAttempt", func(t *testing.T) {
		var attempts atomic.Int32
		release := make(chan struct{})
		var releaseOnce sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0}`))
		}))
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(release) })
			srv.Close()
		})
		a := newOneBotHTTPPostTestAdapter(t, Config{
			APIURL:     srv.URL,
			APITimeout: 150 * time.Millisecond,
		}, false)

		deadLettered := make(chan error, 1)
		outbox, err := fileoutbox.OpenAndStart(context.Background(), fileoutbox.Config{
			Dir:         t.TempDir(),
			Workers:     1,
			QueueSize:   8,
			MaxAttempts: 2,
			RetryDelay:  0,
			ReplyPolicy: effect.ReplyPolicyFail,
			Send: func(ctx context.Context, e effect.Effect) error {
				cmd, err := a.Encode(e)
				if err != nil {
					return err
				}
				_, err = a.Send(ctx, cmd)
				return err
			},
			OnDeadLetter: func(_ effect.Effect, err error) {
				select {
				case deadLettered <- err:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("OpenAndStart: %v", err)
		}
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(release) })
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = outbox.Close(closeCtx)
		})

		eff := effect.Effect{
			ID:       "effect-transient-678",
			DedupKey: "effect:transient-678",
			ShardKey: "shard:g1",
			Action:   effect.ActionSend,
			Chat:     event.Chat{ID: "g1", IsGroup: true},
			Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
		}
		if err := outbox.Enqueue(context.Background(), eff); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := outbox.WaitIdle(waitCtx); err != nil {
			releaseOnce.Do(func() { close(release) })
			t.Fatalf("WaitIdle: %v", err)
		}
		select {
		case err := <-deadLettered:
			t.Fatalf("unexpected dead-letter after recovery: %v", err)
		default:
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("HTTP attempts = %d, want 2 (timeout then success)", got)
		}
	})
}
