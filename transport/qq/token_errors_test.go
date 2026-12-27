package qq

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// #823：默认 token 地址必须与官方 access-token 文档一致。
func TestQQDefaultTokenURL823(t *testing.T) {
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if a.cfg.TokenURL != "https://api.bot.qq.com/app/getAppAccessToken" {
		t.Fatalf("default token URL = %q", a.cfg.TokenURL)
	}
}

// #823：token 端点失败时 HTTP 仍为 200，错误通过响应体 code 返回；
// 必须返回带错误码的错误、不缓存失败结果，且不泄露 AppSecret。
func TestQQTokenBusinessError823(t *testing.T) {
	const secret = "SUPER_SECRET_823"
	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if fail.Load() {
			_, _ = w.Write([]byte(`{"code":100016,"message":"invalid appid or secret ` + secret + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok-ok","expires_in":"7200"}`))
	}))
	defer srv.Close()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: secret,
		Mode:      "ws",
		BaseURL:   srv.URL,
		TokenURL:  srv.URL + "/app/getAppAccessToken",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = a.accessToken(context.Background())
	if err == nil || !strings.Contains(err.Error(), "100016") {
		t.Fatalf("err = %v, want token error code 100016", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("token error leaked secret: %v", err)
	}
	// 失败结果不得缓存，下一次调用应重新请求并成功。
	fail.Store(false)
	tok, err := a.accessToken(context.Background())
	if err != nil || tok != "tok-ok" {
		t.Fatalf("accessToken after failure = %q %v", tok, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("token calls = %d, want 2", got)
	}
}

// #823：并发获取 token 共享同一次进行中的请求，避免请求放大。
func TestQQTokenConcurrentSingleflight823(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		_, _ = w.Write([]byte(`{"access_token":"tok-shared","expires_in":"7200"}`))
	}))
	defer srv.Close()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:     "app",
		AppSecret: "secret",
		Mode:      "ws",
		BaseURL:   srv.URL,
		TokenURL:  srv.URL + "/app/getAppAccessToken",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	const workers = 16
	entered := make(chan struct{}, workers)
	results := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			entered <- struct{}{}
			tok, err := a.accessToken(context.Background())
			if err != nil {
				errs <- err
				return
			}
			results <- tok
		})
	}
	for range workers {
		<-entered
	}
	<-started
	close(release)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("accessToken: %v", err)
	}
	count := 0
	for tok := range results {
		count++
		if tok != "tok-shared" {
			t.Fatalf("token = %q", tok)
		}
	}
	if count != workers {
		t.Fatalf("results = %d, want %d", count, workers)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("token requests = %d, want 1 (singleflight)", got)
	}
}

// #823：OpenAPI 失败可能仍返回 HTTP 200，响应体 err_code 必须被视为失败，
// 不能被当作成功回执。
func TestQQAPIErrorHTTP200823(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		case strings.HasPrefix(r.URL.Path, "/v2/groups/"):
			_, _ = w.Write([]byte(`{"err_code":40034005,"message":"回复消息msg_id已过期","trace_id":"trace-823"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.putTicket("r", "msg-1", "", time.Minute)
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(context.Background(), cmd)
	if err == nil || !strings.Contains(err.Error(), "40034005") {
		t.Fatalf("Send = %q %v, want api error 40034005", receipt, err)
	}
	if receipt != "" {
		t.Fatalf("receipt on error = %q, want empty", receipt)
	}
	if _, err := a.GetGroupInfo(context.Background(), "g1"); err == nil || !strings.Contains(err.Error(), "40034005") {
		t.Fatalf("GetGroupInfo err = %v, want api error 40034005", err)
	}
	var apiErr *qqAPIError
	if !errors.As(err, &apiErr) || apiErr.Code != 40034005 || apiErr.TraceID != "trace-823" {
		t.Fatalf("err = %#v, want qqAPIError code=40034005 trace=trace-823", err)
	}
}

// #823：err_code=40011027 时刷新 token 并最多重试一次；持续失败不得无限重试。
func TestQQAPIErrorTokenInvalidRetry823(t *testing.T) {
	t.Run("RefreshAndRetryOnce", func(t *testing.T) {
		var tokenCalls, apiCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
				n := tokenCalls.Add(1)
				_, _ = w.Write([]byte(`{"access_token":"tok-` + string(rune('0'+n)) + `","expires_in":"7200"}`))
			case strings.HasPrefix(r.URL.Path, "/v2/groups/"):
				n := apiCalls.Add(1)
				if n == 1 {
					if got := r.Header.Get("Authorization"); got != "QQBot tok-1" {
						t.Errorf("first auth = %q, want QQBot tok-1", got)
					}
					_, _ = w.Write([]byte(`{"err_code":40011027,"message":"AccessToken无效或过期"}`))
					return
				}
				if got := r.Header.Get("Authorization"); got != "QQBot tok-2" {
					t.Errorf("second auth = %q, want QQBot tok-2", got)
				}
				_, _ = w.Write([]byte(`{"id":"sent-823"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		a, err := New(Config{
			Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:      "app",
			AppSecret:  "secret",
			BaseURL:    srv.URL,
			TokenURL:   srv.URL + "/app/getAppAccessToken",
			ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.putTicket("r", "msg-1", "", time.Minute)
		cmd, err := a.Encode(effect.Effect{
			Action:  effect.ActionSend,
			ReplyTo: "r",
			Chat:    event.Chat{ID: "g1", IsGroup: true},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
		})
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		receipt, err := a.Send(context.Background(), cmd)
		if err != nil || receipt != "sent-823" {
			t.Fatalf("Send = %q %v, want sent-823", receipt, err)
		}
		if tokenCalls.Load() != 2 || apiCalls.Load() != 2 {
			t.Fatalf("calls token=%d api=%d, want 2/2", tokenCalls.Load(), apiCalls.Load())
		}
	})

	t.Run("PersistentErrorBounded", func(t *testing.T) {
		var tokenCalls, apiCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
				n := tokenCalls.Add(1)
				_, _ = w.Write([]byte(`{"access_token":"tok-` + string(rune('0'+n)) + `","expires_in":"7200"}`))
			case strings.HasPrefix(r.URL.Path, "/v2/groups/"):
				apiCalls.Add(1)
				_, _ = w.Write([]byte(`{"err_code":40011027,"message":"AccessToken无效或过期"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		a, err := New(Config{
			Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:      "app",
			AppSecret:  "secret",
			BaseURL:    srv.URL,
			TokenURL:   srv.URL + "/app/getAppAccessToken",
			ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		raw, err := a.doJSON(context.Background(), http.MethodGet, "/v2/groups/g1/info", map[string]any{})
		if err == nil || raw != nil || !strings.Contains(err.Error(), "40011027") {
			t.Fatalf("doJSON = %s %v, want single business error", raw, err)
		}
		if tokenCalls.Load() != 2 || apiCalls.Load() != 2 {
			t.Fatalf("calls token=%d api=%d, want bounded 2/2", tokenCalls.Load(), apiCalls.Load())
		}
	})
}

// #823：成功响应 err_code=0 及缺失 err_code 时保持原有成功路径。
func TestQQAPISuccessWithoutErrorCode823(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200","code":0}`))
		case r.URL.Path == "/v2/groups/g1/info":
			_, _ = w.Write([]byte(`{"err_code":0,"group_openid":"g1","group_name":"G"}`))
		case strings.HasPrefix(r.URL.Path, "/v2/groups/"):
			_, _ = w.Write([]byte(`{"id":"ok-1"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gi, err := a.GetGroupInfo(context.Background(), "g1")
	if err != nil || gi.Name != "G" {
		t.Fatalf("GetGroupInfo = %+v %v", gi, err)
	}
	a.putTicket("r", "msg-1", "", time.Minute)
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	receipt, err := a.Send(context.Background(), cmd)
	if err != nil || receipt != "ok-1" {
		t.Fatalf("Send = %q %v, want ok-1", receipt, err)
	}
}
