package qq

// api_retry_test.go 锁定 #868：OpenAPI 5xx err_code 有界指数退避重试、
// token 端点 100001/429 重试、不可重试错误立即失败与 ctx 取消。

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
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

type qqRetryRecorder868 struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (r *qqRetryRecorder868) sleep(_ context.Context, delay time.Duration) error {
	r.mu.Lock()
	r.delays = append(r.delays, delay)
	r.mu.Unlock()
	return nil
}

func (r *qqRetryRecorder868) snapshot() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.delays...)
}

func newQQRetryAdapter868(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Adapter, *qqRetryRecorder868) {
	t.Helper()
	rec := &qqRetryRecorder868{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
			handler(w, r)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret-retry-868",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
		Now:        func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.retryBase = 10 * time.Millisecond
	a.retryJitter = func() float64 { return 0 }
	a.retrySleep = rec.sleep
	return a, rec
}

func TestQQRetryHelpers868(t *testing.T) {
	if !isRetryableQQAPICode(50000000) || !isRetryableQQAPICode(59999999) {
		t.Fatal("5xx err_code boundaries should be retryable")
	}
	for _, code := range []int64{0, 49999999, 60000000, 40011027, 40011028} {
		if isRetryableQQAPICode(code) {
			t.Fatalf("code %d should not be retryable by 5xx rule", code)
		}
	}
	a := &Adapter{retryBase: 10 * time.Millisecond, retryJitter: func() float64 { return 0.5 }}
	if got := a.retryDelay(0); got != 12500*time.Microsecond {
		t.Fatalf("retryDelay(0) = %v, want 12.5ms", got)
	}
	if got := a.retryDelay(1); got != 25*time.Millisecond {
		t.Fatalf("retryDelay(1) = %v, want 25ms", got)
	}
	if got := a.retryDelay(2); got != 50*time.Millisecond {
		t.Fatalf("retryDelay(2) = %v, want 50ms", got)
	}
	defaultDelay := (&Adapter{}).retryDelay(0)
	if defaultDelay < defaultQQRetryBase || defaultDelay > defaultQQRetryBase+defaultQQRetryBase/2 {
		t.Fatalf("default retryDelay(0) = %v outside [base, base*1.5]", defaultDelay)
	}
	if isRetryableTokenError(errors.New("other")) {
		t.Fatal("plain error must not be retryable")
	}
	if !isRetryableTokenError(&qqTokenError{Code: 100001}) {
		t.Fatal("token code 100001 must be retryable")
	}
	if !isRetryableTokenError(&qqHTTPStatusError{status: http.StatusTooManyRequests}) {
		t.Fatal("token HTTP 429 must be retryable")
	}
	for _, err := range []error{
		&qqTokenError{Code: 100016},
		&qqHTTPStatusError{status: http.StatusUnauthorized},
	} {
		if isRetryableTokenError(err) {
			t.Fatalf("%v must not be retryable", err)
		}
	}
}

func TestQQAPIRetryServerErrors868(t *testing.T) {
	ctx := context.Background()

	t.Run("RetryThenSuccessWithSameBody", func(t *testing.T) {
		var calls atomic.Int32
		var mu sync.Mutex
		var bodies []string
		a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
				_, _ = w.Write([]byte(`{"access_token":"tok-868","expires_in":"7200"}`))
				return
			}
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(raw))
			mu.Unlock()
			switch calls.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`{"err_code":50000000,"message":"internal"}`))
			case 2:
				_, _ = w.Write([]byte(`{"err_code":59999999,"message":"internal max"}`))
			default:
				_, _ = w.Write([]byte(`{"id":"ok"}`))
			}
		})
		raw, err := a.doJSON(ctx, http.MethodPost, "/v2/users/u1/messages", map[string]any{"content": "hi", "msg_type": 0})
		if err != nil {
			t.Fatalf("doJSON: %v", err)
		}
		if string(raw) != `{"id":"ok"}` {
			t.Fatalf("response = %s", raw)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("API calls = %d, want 3 (2 retries)", got)
		}
		if delays := rec.snapshot(); len(delays) != 2 || delays[0] != 10*time.Millisecond || delays[1] != 20*time.Millisecond {
			t.Fatalf("delays = %v, want [10ms 20ms]", delays)
		}
		if len(bodies) != 3 || bodies[0] != bodies[1] || bodies[1] != bodies[2] {
			t.Fatalf("retry bodies changed: %v", bodies)
		}
	})

	t.Run("ExhaustedRedactsMessage", func(t *testing.T) {
		var calls atomic.Int32
		a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
				_, _ = w.Write([]byte(`{"access_token":"tok-868","expires_in":"7200"}`))
				return
			}
			calls.Add(1)
			_, _ = w.Write([]byte(`{"err_code":50000001,"message":"failed secret-retry-868","trace_id":"trace-868"}`))
		})
		_, err := a.doJSON(ctx, http.MethodPost, "/v2/users/u1/messages", map[string]any{})
		var apiErr *qqAPIError
		if !errors.As(err, &apiErr) || apiErr.Code != 50000001 || apiErr.TraceID != "trace-868" {
			t.Fatalf("err = %v, want *qqAPIError 50000001 with trace", err)
		}
		if strings.Contains(err.Error(), "secret-retry-868") {
			t.Fatalf("app secret leaked in error: %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("API calls = %d, want 3", got)
		}
		if delays := rec.snapshot(); len(delays) != 2 || delays[0] != 10*time.Millisecond || delays[1] != 20*time.Millisecond {
			t.Fatalf("delays = %v", delays)
		}
	})

	t.Run("NonRetryableAndHTTPStatuses", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			body   string
			want   string
		}{
			{"BelowRange", http.StatusOK, `{"err_code":49999999,"message":"x"}`, "49999999"},
			{"AboveRange", http.StatusOK, `{"err_code":60000000,"message":"x"}`, "60000000"},
			{"BusinessError", http.StatusOK, `{"err_code":40011028,"message":"denied"}`, "40011028"},
			{"HTTP401", http.StatusUnauthorized, `unauthorized`, "unauthorized"},
			{"HTTP500", http.StatusInternalServerError, `boom`, "500"},
			{"HTTP404", http.StatusNotFound, `missing`, "404"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
						_, _ = w.Write([]byte(`{"access_token":"tok-868","expires_in":"7200"}`))
						return
					}
					calls.Add(1)
					if tc.status != http.StatusOK {
						w.WriteHeader(tc.status)
					}
					_, _ = w.Write([]byte(tc.body))
				})
				_, err := a.doJSON(ctx, http.MethodPost, "/v2/users/u1/messages", map[string]any{})
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want containing %q", err, tc.want)
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("API calls = %d, want 1 (no retry)", got)
				}
				if delays := rec.snapshot(); len(delays) != 0 {
					t.Fatalf("unexpected delays = %v", delays)
				}
			})
		}
	})

	t.Run("TokenRefreshAndServerRetryShareBudget", func(t *testing.T) {
		var tokenCalls, apiCalls atomic.Int32
		a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
				n := tokenCalls.Add(1)
				_, _ = w.Write([]byte(`{"access_token":"tok-` + string(rune('0'+n)) + `","expires_in":"7200"}`))
				return
			}
			switch apiCalls.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`{"err_code":40011027,"message":"token invalid"}`))
			case 2:
				_, _ = w.Write([]byte(`{"err_code":50000000,"message":"internal"}`))
			default:
				_, _ = w.Write([]byte(`{"id":"ok"}`))
			}
		})
		raw, err := a.doJSON(ctx, http.MethodPost, "/v2/users/u1/messages", map[string]any{"content": "hi"})
		if err != nil || string(raw) != `{"id":"ok"}` {
			t.Fatalf("doJSON = %s, %v", raw, err)
		}
		if apiCalls.Load() != 3 || tokenCalls.Load() != 2 {
			t.Fatalf("api=%d token=%d, want api=3 token=2 (shared 2-retry budget)", apiCalls.Load(), tokenCalls.Load())
		}
		if delays := rec.snapshot(); len(delays) != 1 || delays[0] != 10*time.Millisecond {
			t.Fatalf("delays = %v, want [10ms] (40011027 refresh has no backoff)", delays)
		}
	})

	t.Run("TokenRefreshOnlyOnce", func(t *testing.T) {
		var tokenCalls, apiCalls atomic.Int32
		a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
				n := tokenCalls.Add(1)
				_, _ = w.Write([]byte(`{"access_token":"tok-` + string(rune('0'+n)) + `","expires_in":"7200"}`))
				return
			}
			apiCalls.Add(1)
			_, _ = w.Write([]byte(`{"err_code":40011027,"message":"token invalid"}`))
		})
		_, err := a.doJSON(ctx, http.MethodPost, "/v2/users/u1/messages", map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "40011027") {
			t.Fatalf("err = %v, want 40011027", err)
		}
		if apiCalls.Load() != 2 || tokenCalls.Load() != 2 {
			t.Fatalf("api=%d token=%d, want api=2 token=2", apiCalls.Load(), tokenCalls.Load())
		}
		if delays := rec.snapshot(); len(delays) != 0 {
			t.Fatalf("delays = %v, want none", delays)
		}
	})

	t.Run("CancelDuringBackoff", func(t *testing.T) {
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		a, _ := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
				_, _ = w.Write([]byte(`{"access_token":"tok-868","expires_in":"7200"}`))
				return
			}
			calls.Add(1)
			_, _ = w.Write([]byte(`{"err_code":50000000,"message":"internal"}`))
		})
		a.retrySleep = func(ctx context.Context, delay time.Duration) error {
			if delay != 10*time.Millisecond {
				t.Errorf("delay = %v, want 10ms", delay)
			}
			cancel()
			return ctx.Err()
		}
		_, err := a.doJSON(ctx, http.MethodPost, "/v2/users/u1/messages", map[string]any{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("API calls = %d, want 1 after cancel during backoff", got)
		}
	})
}

func TestQQTokenRetry868(t *testing.T) {
	ctx := context.Background()

	t.Run("Business100001ThenSuccess", func(t *testing.T) {
		var calls atomic.Int32
		a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"code":100001,"message":"Too many requests"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"tok-100001","expires_in":"7200"}`))
		})
		tok, err := a.accessToken(ctx)
		if err != nil || tok != "tok-100001" {
			t.Fatalf("accessToken = %q, %v", tok, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("token calls = %d, want 2", calls.Load())
		}
		if delays := rec.snapshot(); len(delays) != 1 || delays[0] != 10*time.Millisecond {
			t.Fatalf("delays = %v, want [10ms]", delays)
		}
		// 成功后命中缓存，不再请求 token 端点。
		if tok2, err := a.accessToken(ctx); err != nil || tok2 != tok || calls.Load() != 2 {
			t.Fatalf("cached accessToken = %q, %v calls=%d", tok2, err, calls.Load())
		}
	})

	t.Run("HTTP429ThenSuccess", func(t *testing.T) {
		var calls atomic.Int32
		a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`rate limited secret-retry-868`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"tok-429","expires_in":"7200"}`))
		})
		tok, err := a.accessToken(ctx)
		if err != nil || tok != "tok-429" {
			t.Fatalf("accessToken = %q, %v", tok, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("token calls = %d, want 2", calls.Load())
		}
		if delays := rec.snapshot(); len(delays) != 1 || delays[0] != 10*time.Millisecond {
			t.Fatalf("delays = %v", delays)
		}
	})

	t.Run("Exhausted100001", func(t *testing.T) {
		var calls atomic.Int32
		a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":100001,"message":"Too many requests"}`))
		})
		_, err := a.accessToken(ctx)
		var tokenErr *qqTokenError
		if !errors.As(err, &tokenErr) || tokenErr.Code != 100001 {
			t.Fatalf("err = %v, want token error 100001", err)
		}
		if calls.Load() != 3 {
			t.Fatalf("token calls = %d, want 3", calls.Load())
		}
		if delays := rec.snapshot(); len(delays) != 2 || delays[0] != 10*time.Millisecond || delays[1] != 20*time.Millisecond {
			t.Fatalf("delays = %v", delays)
		}
	})

	t.Run("OtherTokenErrorsNoRetry", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			body   string
			want   string
		}{
			{"Code100016", http.StatusOK, `{"code":100016,"message":"invalid appid secret-retry-868"}`, "100016"},
			{"Code100007", http.StatusOK, `{"code":100007,"message":"appid invalid"}`, "100007"},
			{"HTTP400", http.StatusBadRequest, `bad`, "400"},
			{"HTTP401", http.StatusUnauthorized, `unauthorized`, "401"},
			{"InvalidJSON", http.StatusOK, `not-json`, "not valid JSON"},
			{"MissingToken", http.StatusOK, `{}`, "missing access_token"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					if tc.status != http.StatusOK {
						w.WriteHeader(tc.status)
					}
					_, _ = w.Write([]byte(tc.body))
				})
				_, err := a.accessToken(ctx)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want containing %q", err, tc.want)
				}
				if strings.Contains(err.Error(), "secret-retry-868") {
					t.Fatalf("secret leaked: %v", err)
				}
				if calls.Load() != 1 {
					t.Fatalf("token calls = %d, want 1", calls.Load())
				}
				if delays := rec.snapshot(); len(delays) != 0 {
					t.Fatalf("unexpected delays = %v", delays)
				}
			})
		}
	})

	t.Run("CancelDuringTokenBackoff", func(t *testing.T) {
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		a, _ := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":100001,"message":"Too many requests"}`))
		})
		a.retrySleep = func(ctx context.Context, delay time.Duration) error {
			cancel()
			return ctx.Err()
		}
		_, err := a.accessToken(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("token calls = %d, want 1", calls.Load())
		}
	})

	t.Run("ConcurrentRefreshSharesRetry", func(t *testing.T) {
		var tokenCalls atomic.Int32
		a, rec := newQQRetryAdapter868(t, func(w http.ResponseWriter, r *http.Request) {
			if tokenCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"code":100001,"message":"Too many requests"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"tok-shared","expires_in":"7200"}`))
		})
		const n = 8
		start := make(chan struct{})
		var wg sync.WaitGroup
		tokens := make([]string, n)
		errs := make([]error, n)
		for i := range n {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				tokens[i], errs[i] = a.accessToken(context.Background())
			}(i)
		}
		close(start)
		wg.Wait()
		for i := range n {
			if errs[i] != nil || tokens[i] != "tok-shared" {
				t.Fatalf("goroutine %d = %q, %v", i, tokens[i], errs[i])
			}
		}
		if got := tokenCalls.Load(); got != 2 {
			t.Fatalf("token calls = %d, want 2 (shared retry across concurrent callers)", got)
		}
		if delays := rec.snapshot(); len(delays) != 1 {
			t.Fatalf("delays = %v, want single retry delay", delays)
		}
	})
}
