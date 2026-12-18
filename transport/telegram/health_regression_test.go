package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func telegramHTTPGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return resp.StatusCode, string(body)
}

func startRuntimeReadyControl(t *testing.T, rt *runtime.Runtime, account identity.AccountRef) string {
	t.Helper()
	admin, err := control.New(control.Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Ready: func(context.Context) error {
			if rt.Ready() {
				return nil
			}
			h := rt.Health()
			detail := strings.TrimSpace(h.Reason)
			if h.LastError != "" {
				if detail != "" {
					detail += ": "
				}
				detail += h.LastError
			}
			if detail == "" {
				detail = "runtime not ready"
			}
			return fmt.Errorf("account %s owned but not ready: %s", account.Key(), detail)
		},
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := admin.Start(); err != nil {
		t.Fatalf("control.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = admin.Stop(ctx)
	})
	return "http://" + admin.Addr()
}

func newAuthFailServer(t *testing.T, status int, path string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, path):
			calls.Add(1)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":` + strconv.Itoa(status) + `,"description":"auth failed"}`))
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"bot"}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// TestTransientPollErrorClassification 覆盖 #267：409/429/5xx/网络错误必须
// 保持可重试；400/401/403 等请求/鉴权错误必须判定为不可重试，否则轮询
// 会把永久错误当成瞬时故障无限重试，永远不会暴露给 readiness。
func TestTransientPollErrorClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "400 bad request", err: &apiError{Code: http.StatusBadRequest, Description: "bad request"}, want: false},
		{name: "401 unauthorized", err: &apiError{Code: http.StatusUnauthorized, Description: "unauthorized"}, want: false},
		{name: "403 forbidden", err: &apiError{Code: http.StatusForbidden, Description: "forbidden"}, want: false},
		{name: "409 conflict", err: &apiError{Code: http.StatusConflict, Description: "conflict"}, want: true},
		{name: "429 rate limited", err: &apiError{Code: http.StatusTooManyRequests, Description: "too many requests"}, want: true},
		{name: "429 transport rate limit", err: &transport.RateLimitedError{After: time.Second}, want: true},
		{name: "500 internal", err: &apiError{Code: http.StatusInternalServerError, Description: "internal"}, want: true},
		{name: "503 unavailable", err: &apiError{Code: http.StatusServiceUnavailable, Description: "unavailable"}, want: true},
		{name: "network error", err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, want: true},
		{name: "decode error", err: errors.New("telegram: decode response (status 502): unexpected EOF"), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := transientPollError(tc.err); got != tc.want {
				t.Fatalf("transientPollError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestPollingPermanentErrorMarksNotReady 覆盖 #267：getUpdates 返回 401/403
// 后 Recv 必须立即返回错误且不重试，记录 LastError/LastErrorAt；接入 runtime
// 后 Ready()/Health() 与 /readyz 变为不可用，/healthz 仍保持 200。
func TestPollingPermanentErrorMarksNotReady(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Run("adapter recv", func(t *testing.T) {
				srv, calls := newAuthFailServer(t, status, "/getUpdates")
				a, err := New(Config{
					Account:     identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
					Token:       "TOKEN",
					BaseURL:     srv.URL,
					PollTimeout: 100 * time.Millisecond,
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				if err := a.Connect(context.Background()); err != nil {
					t.Fatalf("Connect: %v", err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, err = a.Recv(ctx)
				if err == nil {
					t.Fatal("Recv = nil error, want permanent getUpdates error")
				}
				if !strings.Contains(err.Error(), strconv.Itoa(status)) {
					t.Fatalf("Recv error = %v, want status %d", err, status)
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("getUpdates calls = %d, want 1 (permanent error must not retry)", got)
				}
				if last := a.LastError(); last == nil || !strings.Contains(last.Error(), strconv.Itoa(status)) {
					t.Fatalf("LastError = %v, want status %d", last, status)
				}
				if a.LastErrorAt().IsZero() {
					t.Fatal("LastErrorAt is zero after permanent poll error")
				}
			})

			t.Run("runtime readiness", func(t *testing.T) {
				srv, calls := newAuthFailServer(t, status, "/getUpdates")
				account := identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"}
				a, err := New(Config{
					Account:     account,
					Token:       "TOKEN",
					BaseURL:     srv.URL,
					PollTimeout: 100 * time.Millisecond,
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				errCh := make(chan error, 1)
				rt, err := runtime.New(runtime.Config{
					Account: account,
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
				case <-errCh:
				case <-time.After(3 * time.Second):
					t.Fatal("runtime did not report permanent getUpdates error")
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("getUpdates calls = %d, want 1 (permanent error must not retry)", got)
				}
				if rt.Ready() {
					t.Fatal("runtime Ready = true after permanent getUpdates error")
				}
				health := rt.Health()
				if health.Ready || health.Reason == "" || health.LastError == "" ||
					!strings.Contains(health.LastError, strconv.Itoa(status)) {
					t.Fatalf("runtime health = %+v, want unready with permanent error", health)
				}
				if health.LastErrorAt.IsZero() || health.SourceErrors == 0 {
					t.Fatalf("runtime health = %+v, want LastErrorAt/SourceErrors set", health)
				}
				if last := a.LastError(); last == nil || a.LastErrorAt().IsZero() {
					t.Fatalf("adapter LastError=%v LastErrorAt=%s, want recorded", last, a.LastErrorAt())
				}
				base := startRuntimeReadyControl(t, rt, account)
				httpStatus, body := telegramHTTPGet(t, base+"/readyz")
				if httpStatus != http.StatusServiceUnavailable ||
					!strings.Contains(body, "not_ready") || !strings.Contains(body, strconv.Itoa(status)) {
					t.Fatalf("readyz = %d %s, want 503 with permanent error detail", httpStatus, body)
				}
				if httpStatus, body := telegramHTTPGet(t, base+"/healthz"); httpStatus != http.StatusOK {
					t.Fatalf("healthz = %d %s, want 200 liveness", httpStatus, body)
				}
			})
		})
	}
}

// TestTelegramConnectPermanentAuthFailure 覆盖 #267：getMe 返回 401 时
// Connect/Start 必须失败并记录 LastError/LastErrorAt，runtime 不能保持 ready。
func TestTelegramConnectPermanentAuthFailure(t *testing.T) {
	var pollCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"unauthorized"}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			pollCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer srv.Close()

	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:   "TOKEN",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	connectErr := a.Connect(context.Background())
	if connectErr == nil || !strings.Contains(connectErr.Error(), "401") {
		t.Fatalf("Connect error = %v, want 401 auth failure", connectErr)
	}
	if last := a.LastError(); last == nil || !strings.Contains(last.Error(), "401") {
		t.Fatalf("LastError = %v, want 401 auth failure", last)
	}
	if a.LastErrorAt().IsZero() {
		t.Fatal("LastErrorAt is zero after permanent getMe auth failure")
	}
	if got := pollCalls.Load(); got != 0 {
		t.Fatalf("getUpdates calls = %d, want 0 after failed Connect", got)
	}

	account := identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "2"}
	a2, err := New(Config{Account: account, Token: "TOKEN", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New(a2): %v", err)
	}
	rt, err := runtime.New(runtime.Config{
		Account: account,
		Sources: []transport.Source{a2},
		Codec:   a2,
		Spool:   spool.NewMemory(),
		Handler: runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	startErr := rt.Start(context.Background())
	if startErr == nil || !strings.Contains(startErr.Error(), "401") {
		t.Fatalf("runtime.Start error = %v, want 401 auth failure", startErr)
	}
	if rt.Ready() {
		t.Fatal("runtime Ready = true after permanent auth failure")
	}
	if health := rt.Health(); health.Ready || !strings.Contains(health.LastError, "401") {
		t.Fatalf("runtime health after auth failure = %+v, want unready with 401", health)
	}
	if got := pollCalls.Load(); got != 0 {
		t.Fatalf("getUpdates calls = %d, want 0 after failed Start", got)
	}
}
