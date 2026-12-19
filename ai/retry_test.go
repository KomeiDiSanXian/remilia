package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type retryStubProvider struct {
	name        string
	caps        ProviderCapabilities
	chatFn      func(ctx context.Context, req Request) (Response, error)
	streamFn    func(ctx context.Context, req Request, fn func(Delta) error) error
	chatCalls   atomic.Int32
	streamCalls atomic.Int32
}

func (p *retryStubProvider) ProviderName() string {
	if p.name == "" {
		return "retry-stub"
	}
	return p.name
}
func (p *retryStubProvider) Capabilities() ProviderCapabilities { return p.caps }
func (p *retryStubProvider) Chat(ctx context.Context, req Request) (Response, error) {
	p.chatCalls.Add(1)
	if p.chatFn != nil {
		return p.chatFn(ctx, req)
	}
	return Response{Message: Message{Role: RoleAssistant, Content: "ok"}}, nil
}
func (p *retryStubProvider) Stream(ctx context.Context, req Request, fn func(Delta) error) error {
	p.streamCalls.Add(1)
	if p.streamFn != nil {
		return p.streamFn(ctx, req, fn)
	}
	return fn(Delta{Content: "ok", Done: true})
}

func TestRetryPolicyNormalizationAndDelay(t *testing.T) {
	defaults, err := NormalizeRetryPolicy(RetryPolicy{})
	if err != nil {
		t.Fatalf("Normalize default: %v", err)
	}
	if defaults.MaxAttempts != defaultRetryMaxAttempts || defaults.BaseDelay != defaultRetryBaseDelay ||
		defaults.MaxDelay != defaultRetryMaxDelay || defaults.MaxRetryAfter != defaultRetryMaxRetryAfter {
		t.Fatalf("defaults = %+v", defaults)
	}
	invalid := []RetryPolicy{
		{MaxAttempts: -1},
		{MaxAttempts: 6},
		{BaseDelay: -1},
		{BaseDelay: 11 * time.Second},
		{BaseDelay: 2 * time.Second, MaxDelay: time.Second},
		{MaxDelay: 61 * time.Second},
		{MaxRetryAfter: -1},
		{MaxRetryAfter: 6 * time.Minute},
	}
	for _, policy := range invalid {
		if _, err := NormalizeRetryPolicy(policy); err == nil {
			t.Fatalf("NormalizeRetryPolicy(%+v) accepted invalid policy", policy)
		}
	}
	policy := RetryPolicy{MaxAttempts: 4, BaseDelay: 100 * time.Millisecond, MaxDelay: 350 * time.Millisecond, MaxRetryAfter: 5 * time.Second}
	if delay, ok := policy.RetryDelay(0, 0); !ok || delay != 100*time.Millisecond {
		t.Fatalf("attempt0 delay = %s ok=%v", delay, ok)
	}
	if delay, ok := policy.RetryDelay(1, 0); !ok || delay != 200*time.Millisecond {
		t.Fatalf("attempt1 delay = %s ok=%v", delay, ok)
	}
	if delay, ok := policy.RetryDelay(2, 0); !ok || delay != 350*time.Millisecond {
		t.Fatalf("attempt2 capped delay = %s ok=%v", delay, ok)
	}
	if delay, ok := policy.RetryDelay(0, 2*time.Second); !ok || delay != 2*time.Second {
		t.Fatalf("Retry-After delay = %s ok=%v", delay, ok)
	}
	if delay, ok := policy.RetryDelay(2, 150*time.Millisecond); !ok || delay != 350*time.Millisecond {
		t.Fatalf("backoff above Retry-After delay = %s ok=%v", delay, ok)
	}
	if delay, ok := policy.RetryDelay(0, 10*time.Second); ok || delay != 0 {
		t.Fatalf("Retry-After above cap = (%s, %v), want no retry", delay, ok)
	}
	if got := parseRetryAfter("2", nil); got != 2*time.Second {
		t.Fatalf("parseRetryAfter(2) = %s", got)
	}
	fixed := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	if got := parseRetryAfter(fixed.Add(3*time.Second).Format(http.TimeFormat), func() time.Time { return fixed }); got != 3*time.Second {
		t.Fatalf("parseRetryAfter(http-date) = %s", got)
	}
	if got := parseRetryAfter("not-a-header", nil); got != 0 {
		t.Fatalf("parseRetryAfter(invalid) = %s", got)
	}
	if err := WaitRetry(context.Background(), 0); err != nil {
		t.Fatalf("WaitRetry zero duration: %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WaitRetry(canceled, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitRetry canceled context = %v", err)
	}
}

func TestIsTransientErrorClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"context canceled", context.Canceled, false},
		{"context deadline", context.DeadlineExceeded, false},
		{"408", &ProviderError{Status: 408}, true},
		{"425", &ProviderError{Status: 425}, true},
		{"429", &ProviderError{Status: 429}, true},
		{"500", &ProviderError{Status: 500}, true},
		{"502", &ProviderError{Status: 502}, true},
		{"503", &ProviderError{Status: 503}, true},
		{"504", &ProviderError{Status: 504}, true},
		{"529", &ProviderError{Status: 529}, true},
		{"transient flag", &ProviderError{Transient: true}, true},
		{"400", &ProviderError{Status: 400}, false},
		{"401", &ProviderError{Status: 401}, false},
		{"403", &ProviderError{Status: 403}, false},
		{"404", &ProviderError{Status: 404}, false},
		{"409", &ProviderError{Status: 409}, false},
		{"422", &ProviderError{Status: 422}, false},
		{"unsupported capability", &CapabilityError{Capability: CapabilityMultimodalInput}, false},
		{"invalid request", ErrInvalidRequest, false},
		{"stream protocol", ErrStreamProtocol, false},
		{"raw media", ErrRawMediaNotAllowed, false},
		{"unexpected eof", io.ErrUnexpectedEOF, true},
		{"connection reset", syscall.ECONNRESET, true},
		{"plain sentinel", errors.New("provider offline"), false},
	}
	for _, tc := range cases {
		if got := IsTransientError(tc.err); got != tc.want {
			t.Fatalf("%s: IsTransientError(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
	if !IsTransientError(&timeoutNetError{}) {
		t.Fatal("network timeout should be transient")
	}
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return false }

func TestResilientProviderChatRetryBackoffRetryAfterAndCancellation(t *testing.T) {
	transientErr := &ProviderError{Provider: "stub", Status: http.StatusServiceUnavailable, Message: "busy"}
	rateLimitErr := &ProviderError{Provider: "stub", Status: http.StatusTooManyRequests, Message: "slow down", RetryAfter: 2 * time.Second}
	authErr := &ProviderError{Provider: "stub", Status: http.StatusUnauthorized, Message: "bad key"}
	success := Response{Message: Message{Role: RoleAssistant, Content: "recovered"}}

	t.Run("transient retries honor backoff and Retry-After", func(t *testing.T) {
		errs := []error{transientErr, rateLimitErr, nil}
		var attempts atomic.Int32
		primary := &retryStubProvider{caps: ProviderCapabilities{Chat: true}, chatFn: func(context.Context, Request) (Response, error) {
			idx := int(attempts.Add(1)) - 1
			if idx < len(errs) && errs[idx] != nil {
				return Response{}, errs[idx]
			}
			return success, nil
		}}
		var sleeps []time.Duration
		policy := RetryPolicy{
			MaxAttempts:   3,
			BaseDelay:     100 * time.Millisecond,
			MaxDelay:      500 * time.Millisecond,
			MaxRetryAfter: 5 * time.Second,
			Sleep: func(ctx context.Context, d time.Duration) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				sleeps = append(sleeps, d)
				return nil
			},
		}
		provider, err := NewRetryProvider(primary, policy)
		if err != nil {
			t.Fatalf("NewRetryProvider: %v", err)
		}
		resp, err := provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if err != nil || resp.Message.Content != "recovered" {
			t.Fatalf("Chat = (%+v, %v)", resp, err)
		}
		if primary.chatCalls.Load() != 3 {
			t.Fatalf("chat calls = %d, want 3", primary.chatCalls.Load())
		}
		if len(sleeps) != 2 || sleeps[0] != 100*time.Millisecond || sleeps[1] != 2*time.Second {
			t.Fatalf("sleeps = %v, want [100ms 2s]", sleeps)
		}
	})

	t.Run("non-transient does not retry", func(t *testing.T) {
		primary := &retryStubProvider{caps: ProviderCapabilities{Chat: true}, chatFn: func(context.Context, Request) (Response, error) {
			return Response{}, authErr
		}}
		var sleeps int
		provider, err := NewRetryProvider(primary, RetryPolicy{
			MaxAttempts: 3, BaseDelay: time.Second, MaxDelay: 2 * time.Second, MaxRetryAfter: 5 * time.Second,
			Sleep: func(context.Context, time.Duration) error { sleeps++; return nil },
		})
		if err != nil {
			t.Fatalf("NewRetryProvider: %v", err)
		}
		_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if !errors.As(err, new(*ProviderError)) || primary.chatCalls.Load() != 1 || sleeps != 0 {
			t.Fatalf("401 = calls %d sleeps %d err %v", primary.chatCalls.Load(), sleeps, err)
		}
	})

	t.Run("Retry-After over cap fails without sleeping", func(t *testing.T) {
		longWait := &ProviderError{Status: http.StatusTooManyRequests, RetryAfter: 10 * time.Second}
		primary := &retryStubProvider{caps: ProviderCapabilities{Chat: true}, chatFn: func(context.Context, Request) (Response, error) {
			return Response{}, longWait
		}}
		var sleeps int
		provider, err := NewRetryProvider(primary, RetryPolicy{
			MaxAttempts: 3, BaseDelay: 100 * time.Millisecond, MaxDelay: 500 * time.Millisecond, MaxRetryAfter: 5 * time.Second,
			Sleep: func(context.Context, time.Duration) error { sleeps++; return nil },
		})
		if err != nil {
			t.Fatalf("NewRetryProvider: %v", err)
		}
		_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if !errors.Is(err, longWait) || primary.chatCalls.Load() != 1 || sleeps != 0 {
			t.Fatalf("over cap = calls %d sleeps %d err %v", primary.chatCalls.Load(), sleeps, err)
		}
	})

	t.Run("bounded attempts exhaust and return last error", func(t *testing.T) {
		last := &ProviderError{Status: http.StatusBadGateway, Message: "last"}
		attempt := atomic.Int32{}
		primary := &retryStubProvider{caps: ProviderCapabilities{Chat: true}, chatFn: func(context.Context, Request) (Response, error) {
			if attempt.Add(1) == 1 {
				return Response{}, transientErr
			}
			return Response{}, last
		}}
		var sleeps []time.Duration
		provider, err := NewRetryProvider(primary, RetryPolicy{
			MaxAttempts: 3, BaseDelay: 10 * time.Millisecond, MaxDelay: 50 * time.Millisecond, MaxRetryAfter: time.Second,
			Sleep: func(_ context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil },
		})
		if err != nil {
			t.Fatalf("NewRetryProvider: %v", err)
		}
		_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if !errors.Is(err, last) || primary.chatCalls.Load() != 3 || len(sleeps) != 2 {
			t.Fatalf("exhaust = calls %d sleeps %v err %v", primary.chatCalls.Load(), sleeps, err)
		}
	})

	t.Run("pre-canceled and cancel during sleep stop retries", func(t *testing.T) {
		primary := &retryStubProvider{caps: ProviderCapabilities{Chat: true}, chatFn: func(context.Context, Request) (Response, error) {
			return Response{}, transientErr
		}}
		provider, err := NewRetryProvider(primary, RetryPolicy{
			MaxAttempts: 3, BaseDelay: 100 * time.Millisecond, MaxDelay: time.Second, MaxRetryAfter: 5 * time.Second,
			Sleep: func(context.Context, time.Duration) error { return nil },
		})
		if err != nil {
			t.Fatalf("NewRetryProvider: %v", err)
		}
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := provider.Chat(canceled, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); !errors.Is(err, context.Canceled) || primary.chatCalls.Load() != 0 {
			t.Fatalf("pre-canceled = calls %d err %v", primary.chatCalls.Load(), err)
		}

		ctx, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		primary.chatCalls.Store(0)
		sleepProvider, err := NewRetryProvider(primary, RetryPolicy{
			MaxAttempts: 3, BaseDelay: 100 * time.Millisecond, MaxDelay: time.Second, MaxRetryAfter: 5 * time.Second,
			Sleep: func(ctx context.Context, _ time.Duration) error {
				cancel2()
				return ctx.Err()
			},
		})
		if err != nil {
			t.Fatalf("NewRetryProvider sleep: %v", err)
		}
		if _, err := sleepProvider.Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); !errors.Is(err, context.Canceled) || primary.chatCalls.Load() != 1 {
			t.Fatalf("cancel in sleep = calls %d err %v", primary.chatCalls.Load(), err)
		}
	})

	t.Run("httptest 429 Retry-After flows into policy sleep", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"rate limited","type":"rate_limit_error"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"after retry"},"finish_reason":"stop"}]}`)
		}))
		t.Cleanup(server.Close)
		openai, err := NewOpenAIProvider(OpenAIConfig{
			BaseURL: server.URL + "/v1",
			APIKey:  "sk-retry-http-secret",
			Model:   "m",
			Now:     func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) },
		})
		if err != nil {
			t.Fatalf("NewOpenAIProvider: %v", err)
		}
		var sleeps []time.Duration
		provider, err := NewRetryProvider(openai, RetryPolicy{
			MaxAttempts: 2, BaseDelay: 100 * time.Millisecond, MaxDelay: time.Second, MaxRetryAfter: 5 * time.Second,
			Sleep: func(_ context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil },
		})
		if err != nil {
			t.Fatalf("NewRetryProvider: %v", err)
		}
		resp, err := provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if err != nil || resp.Message.Content != "after retry" {
			t.Fatalf("Chat = (%+v, %v)", resp, err)
		}
		if hits.Load() != 2 || len(sleeps) != 1 || sleeps[0] != 2*time.Second {
			t.Fatalf("hits=%d sleeps=%v, want 2 and [2s]", hits.Load(), sleeps)
		}
	})
}

func TestResilientProviderFallbackPolicy(t *testing.T) {
	transientErr := &ProviderError{Status: http.StatusServiceUnavailable, Message: "busy"}
	authErr := &ProviderError{Status: http.StatusUnauthorized, Message: "bad key"}
	fallbackOK := func() *retryStubProvider {
		return &retryStubProvider{name: "fallback", caps: ProviderCapabilities{Chat: true, Stream: true}, chatFn: func(context.Context, Request) (Response, error) {
			return Response{Message: Message{Role: RoleAssistant, Content: "fallback-answer"}}, nil
		}}
	}
	fakeSleep := func(into *[]time.Duration) func(context.Context, time.Duration) error {
		return func(_ context.Context, d time.Duration) error {
			if into != nil {
				*into = append(*into, d)
			}
			return nil
		}
	}

	t.Run("fallback only after transient attempts exhausted", func(t *testing.T) {
		primary := &retryStubProvider{name: "primary", caps: ProviderCapabilities{Chat: true}, chatFn: func(context.Context, Request) (Response, error) {
			return Response{}, transientErr
		}}
		fallback := fallbackOK()
		var sleeps []time.Duration
		provider, err := NewResilientProvider(primary, fallback, RetryPolicy{
			MaxAttempts: 2, BaseDelay: 10 * time.Millisecond, MaxDelay: 100 * time.Millisecond, MaxRetryAfter: time.Second,
			Sleep: fakeSleep(&sleeps),
		})
		if err != nil {
			t.Fatalf("NewResilientProvider: %v", err)
		}
		resp, err := provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if err != nil || resp.Message.Content != "fallback-answer" {
			t.Fatalf("Chat = (%+v, %v)", resp, err)
		}
		if primary.chatCalls.Load() != 2 || fallback.chatCalls.Load() != 1 || len(sleeps) != 1 {
			t.Fatalf("calls primary=%d fallback=%d sleeps=%v", primary.chatCalls.Load(), fallback.chatCalls.Load(), sleeps)
		}
	})

	t.Run("non-transient does not use fallback", func(t *testing.T) {
		primary := &retryStubProvider{name: "primary", caps: ProviderCapabilities{Chat: true}, chatFn: func(context.Context, Request) (Response, error) {
			return Response{}, authErr
		}}
		fallback := fallbackOK()
		provider, err := NewResilientProvider(primary, fallback, RetryPolicy{
			MaxAttempts: 3, BaseDelay: 10 * time.Millisecond, MaxDelay: 100 * time.Millisecond, MaxRetryAfter: time.Second,
			Sleep: fakeSleep(nil),
		})
		if err != nil {
			t.Fatalf("NewResilientProvider: %v", err)
		}
		_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if !errors.Is(err, authErr) || primary.chatCalls.Load() != 1 || fallback.chatCalls.Load() != 0 {
			t.Fatalf("auth fallback = calls %d/%d err %v", primary.chatCalls.Load(), fallback.chatCalls.Load(), err)
		}
	})

	t.Run("fallback capabilities validated before fallback request", func(t *testing.T) {
		imagePart := ContentPart{Type: PartImage, URL: "https://example.com/a.png", MIME: "image/png", MediaHash: strings.Repeat("a", 64)}
		primary := &retryStubProvider{
			name: "primary",
			caps: ProviderCapabilities{Chat: true, Stream: true, MultimodalInput: true},
			chatFn: func(context.Context, Request) (Response, error) {
				return Response{}, transientErr
			},
		}
		fallback := fallbackOK() // legacy caps without multimodal
		provider, err := NewResilientProvider(primary, fallback, RetryPolicy{
			MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond, MaxRetryAfter: time.Second,
			Sleep: fakeSleep(nil),
		})
		if err != nil {
			t.Fatalf("NewResilientProvider: %v", err)
		}
		req := Request{Messages: []Message{{Role: RoleUser, Content: "x", Parts: []ContentPart{imagePart}}}}
		_, err = provider.Chat(context.Background(), req)
		if !errors.Is(err, ErrUnsupportedCapability) || fallback.chatCalls.Load() != 0 {
			t.Fatalf("fallback multimodal = fallback calls %d err %v", fallback.chatCalls.Load(), err)
		}
	})

	t.Run("stream retry before deltas and fallback without duplicate output", func(t *testing.T) {
		// 第一次失败（无 delta）后第二次成功。
		var primaryAttempts atomic.Int32
		primary := &retryStubProvider{
			name: "primary",
			caps: ProviderCapabilities{Chat: true, Stream: true},
			streamFn: func(_ context.Context, _ Request, fn func(Delta) error) error {
				if primaryAttempts.Add(1) == 1 {
					return transientErr
				}
				if err := fn(Delta{Content: "recovered"}); err != nil {
					return err
				}
				return fn(Delta{Done: true})
			},
		}
		var sleeps []time.Duration
		provider, err := NewResilientProvider(primary, nil, RetryPolicy{
			MaxAttempts: 2, BaseDelay: 10 * time.Millisecond, MaxDelay: 100 * time.Millisecond, MaxRetryAfter: time.Second,
			Sleep: fakeSleep(&sleeps),
		})
		if err != nil {
			t.Fatalf("NewResilientProvider: %v", err)
		}
		var content strings.Builder
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			content.WriteString(d.Content)
			return nil
		})
		if err != nil || content.String() != "recovered" || primary.streamCalls.Load() != 2 || len(sleeps) != 1 {
			t.Fatalf("stream retry = content %q calls %d sleeps %v err %v", content.String(), primary.streamCalls.Load(), sleeps, err)
		}

		// 已输出 delta 后失败：不重试、不 fallback、不重复内容。
		partialPrimary := &retryStubProvider{
			name: "primary",
			caps: ProviderCapabilities{Chat: true, Stream: true},
			streamFn: func(_ context.Context, _ Request, fn func(Delta) error) error {
				if err := fn(Delta{Content: "partial"}); err != nil {
					return err
				}
				return transientErr
			},
		}
		partialFallback := fallbackOK()
		partialFallback.streamFn = func(_ context.Context, _ Request, fn func(Delta) error) error {
			return fn(Delta{Content: "fallback-should-not-run", Done: true})
		}
		partialProvider, err := NewResilientProvider(partialPrimary, partialFallback, RetryPolicy{
			MaxAttempts: 3, BaseDelay: 10 * time.Millisecond, MaxDelay: 100 * time.Millisecond, MaxRetryAfter: time.Second,
			Sleep: fakeSleep(nil),
		})
		if err != nil {
			t.Fatalf("NewResilientProvider partial: %v", err)
		}
		var partialContent strings.Builder
		err = partialProvider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			partialContent.WriteString(d.Content)
			return nil
		})
		if !errors.Is(err, transientErr) || partialContent.String() != "partial" ||
			partialPrimary.streamCalls.Load() != 1 || partialFallback.streamCalls.Load() != 0 {
			t.Fatalf("partial stream = content %q primary %d fallback %d err %v",
				partialContent.String(), partialPrimary.streamCalls.Load(), partialFallback.streamCalls.Load(), err)
		}

		// 失败发生在无 delta 时走 fallback；callback 错误不重试也不 fallback。
		failPrimary := &retryStubProvider{name: "primary", caps: ProviderCapabilities{Chat: true, Stream: true}, streamFn: func(context.Context, Request, func(Delta) error) error {
			return transientErr
		}}
		streamFallback := fallbackOK()
		streamFallback.streamFn = func(_ context.Context, _ Request, fn func(Delta) error) error {
			if err := fn(Delta{Content: "fallback-stream"}); err != nil {
				return err
			}
			return fn(Delta{Done: true})
		}
		fallbackProvider, err := NewResilientProvider(failPrimary, streamFallback, RetryPolicy{
			MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond, MaxRetryAfter: time.Second,
			Sleep: fakeSleep(nil),
		})
		if err != nil {
			t.Fatalf("NewResilientProvider fallback stream: %v", err)
		}
		var fallbackContent strings.Builder
		err = fallbackProvider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			fallbackContent.WriteString(d.Content)
			return nil
		})
		if err != nil || fallbackContent.String() != "fallback-stream" || failPrimary.streamCalls.Load() != 1 || streamFallback.streamCalls.Load() != 1 {
			t.Fatalf("fallback stream = content %q primary %d fallback %d err %v",
				fallbackContent.String(), failPrimary.streamCalls.Load(), streamFallback.streamCalls.Load(), err)
		}

		stop := errors.New("callback stop")
		callbackPrimary := &retryStubProvider{
			name: "callback",
			caps: ProviderCapabilities{Chat: true, Stream: true},
			streamFn: func(_ context.Context, _ Request, fn func(Delta) error) error {
				if err := fn(Delta{Content: "first"}); err != nil {
					return err
				}
				return transientErr
			},
		}
		callbackFallback := fallbackOK()
		callbackProvider, err := NewResilientProvider(callbackPrimary, callbackFallback, RetryPolicy{
			MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond, MaxRetryAfter: time.Second,
			Sleep: fakeSleep(nil),
		})
		if err != nil {
			t.Fatalf("NewRetryProvider callback: %v", err)
		}
		err = callbackProvider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return stop })
		if !errors.Is(err, stop) || callbackPrimary.streamCalls.Load() != 1 || callbackFallback.streamCalls.Load() != 0 {
			t.Fatalf("callback stop = primary %d fallback %d err %v", callbackPrimary.streamCalls.Load(), callbackFallback.streamCalls.Load(), err)
		}
	})

	t.Run("cancellation during stream retry sleep stops attempts", func(t *testing.T) {
		primary := &retryStubProvider{name: "primary", caps: ProviderCapabilities{Chat: true, Stream: true}, streamFn: func(context.Context, Request, func(Delta) error) error {
			return transientErr
		}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		provider, err := NewResilientProvider(primary, nil, RetryPolicy{
			MaxAttempts: 3, BaseDelay: time.Second, MaxDelay: 2 * time.Second, MaxRetryAfter: 5 * time.Second,
			Sleep: func(ctx context.Context, _ time.Duration) error {
				cancel()
				return ctx.Err()
			},
		})
		if err != nil {
			t.Fatalf("NewResilientProvider: %v", err)
		}
		err = provider.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
		if !errors.Is(err, context.Canceled) || primary.streamCalls.Load() != 1 {
			t.Fatalf("stream cancel sleep = calls %d err %v", primary.streamCalls.Load(), err)
		}
	})
}

func TestResilientProviderForwardedCapabilitiesAndHelpers(t *testing.T) {
	echo := NewEchoProvider()
	resilient, err := NewResilientProvider(echo, nil, DefaultRetryPolicy())
	if err != nil {
		t.Fatalf("NewResilientProvider: %v", err)
	}
	models, err := ListModels(context.Background(), resilient)
	if err != nil || len(models) != 1 || models[0].ID != "echo" {
		t.Fatalf("ListModels = (%+v, %v)", models, err)
	}
	if _, err := EmbedTexts(context.Background(), resilient, EmbedTextsRequest{Inputs: []string{"x"}}); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("EmbedTexts unsupported = %v", err)
	}
	if _, err := NewResilientProvider(nil, nil, DefaultRetryPolicy()); err == nil {
		t.Fatal("nil primary accepted")
	}
	if _, err := NewResilientProvider(echo, nil, RetryPolicy{MaxAttempts: 99}); err == nil {
		t.Fatal("invalid retry policy accepted")
	}
}
