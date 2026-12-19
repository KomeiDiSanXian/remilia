package telegram

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newTelegramMediaAdapter(t *testing.T, serverURL, token string, client *http.Client) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:      token,
		BaseURL:    serverURL,
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestDownloadInboundMediaResolvesFileIDAndRedactsToken 验证 file_id -> getFile
// -> 文件下载成功路径与元数据，并确保 server 使用正确路径。
func TestDownloadInboundMediaResolvesFileIDAndRedactsToken(t *testing.T) {
	const token = "SECRET-TOKEN"
	plain := []byte("\x89PNG\r\n\x1a\ntelegram-media")
	var getFileCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + token + "/getFile":
			getFileCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
		case "/file/bot" + token + "/photos/a.jpg":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(plain)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a := newTelegramMediaAdapter(t, srv.URL, token, nil)
	result, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1"})
	if err != nil {
		t.Fatalf("DownloadInboundMedia: %v", err)
	}
	if !bytes.Equal(result.Data, plain) {
		t.Fatalf("data = %q", result.Data)
	}
	want := transport.NewMediaDownloadResult(plain, "image/png", "a.jpg")
	if result.Hash != want.Hash || result.Size != want.Size || result.MIME != "image/png" || result.Filename != "a.jpg" {
		t.Fatalf("result = %+v, want %+v", result, want)
	}
	if getFileCalls.Load() != 1 {
		t.Fatalf("getFile calls = %d, want 1", getFileCalls.Load())
	}
}

// TestDownloadInboundMediaInvalidFileIDIsTypedAndRedacted 验证过期/无效 file_id
// 返回 ErrMediaInvalid，且错误不包含 bot token。
func TestDownloadInboundMediaInvalidFileIDIsTypedAndRedacted(t *testing.T) {
	const token = "SECRET-TOKEN"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: invalid file_id"}`))
	}))
	t.Cleanup(srv.Close)
	a := newTelegramMediaAdapter(t, srv.URL, token, nil)
	_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "expired"})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("invalid file_id err = %v, want ErrMediaInvalid", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("error leaked token: %v", err)
	}
}

// TestDownloadInboundMediaNetworkErrorRedactsToken 验证 getFile 网络错误中的
// bot token 会被脱敏并归类为 ErrMediaDownload。
func TestDownloadInboundMediaNetworkErrorRedactsToken(t *testing.T) {
	const token = "SECRET-TOKEN"
	client := &http.Client{Transport: roundTripErrorFunc(func(req *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: errors.New("dial failed")}
	})}
	a := newTelegramMediaAdapter(t, "http://example.test", token, client)
	_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1"})
	if !errors.Is(err, transport.ErrMediaDownload) {
		t.Fatalf("network err = %v, want ErrMediaDownload", err)
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "bot"+token) {
		t.Fatalf("network error leaked token: %v", err)
	}
}

type roundTripErrorFunc func(*http.Request) (*http.Response, error)

func (f roundTripErrorFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestDownloadInboundMediaFileFailureOversizeAndCancel 验证文件下载 500 脱敏、
// 超限与读取中取消。
func TestDownloadInboundMediaFileFailureOversizeAndCancel(t *testing.T) {
	const token = "SECRET-TOKEN"
	const responseSecret = "telegram-response-secret"
	t.Run("download-500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getFile") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(responseSecret))
		}))
		t.Cleanup(srv.Close)
		a := newTelegramMediaAdapter(t, srv.URL, token, nil)
		_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1"})
		if !errors.Is(err, transport.ErrMediaDownload) {
			t.Fatalf("download 500 err = %v, want ErrMediaDownload", err)
		}
		if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), responseSecret) {
			t.Fatalf("download error leaked secret: %v", err)
		}
	})

	t.Run("oversize", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getFile") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
				return
			}
			_, _ = w.Write(bytes.Repeat([]byte("x"), 64))
		}))
		t.Cleanup(srv.Close)
		a := newTelegramMediaAdapter(t, srv.URL, token, nil)
		_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{MediaID: "file-1", MaxBytes: 8})
		if !errors.Is(err, transport.ErrMediaTooLarge) {
			t.Fatalf("oversize err = %v, want ErrMediaTooLarge", err)
		}
	})

	t.Run("cancel-mid-stream", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getFile") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			close(started)
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)
		a := newTelegramMediaAdapter(t, srv.URL, token, nil)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{MediaID: "file-1"})
			errCh <- err
		}()
		<-started
		cancel()
		err := <-errCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel err = %v, want context.Canceled", err)
		}
	})
}

// TestEffectiveMediaDownloadTimeout 验证总超时预算计算：<=0 使用默认值，
// 正值只能收紧默认上限，避免调用方绕过适配器边界。
func TestEffectiveMediaDownloadTimeout(t *testing.T) {
	cases := []struct {
		name      string
		requested time.Duration
		want      time.Duration
	}{
		{name: "zero-default", requested: 0, want: telegramMediaDownloadTimeout},
		{name: "negative-default", requested: -time.Second, want: telegramMediaDownloadTimeout},
		{name: "short-tightens", requested: 100 * time.Millisecond, want: 100 * time.Millisecond},
		{name: "default-value", requested: telegramMediaDownloadTimeout, want: telegramMediaDownloadTimeout},
		{name: "longer-capped", requested: telegramMediaDownloadTimeout + time.Second, want: telegramMediaDownloadTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveMediaDownloadTimeout(tc.requested); got != tc.want {
				t.Fatalf("effectiveMediaDownloadTimeout(%s) = %s, want %s", tc.requested, got, tc.want)
			}
		})
	}
}

type mediaCallResult struct {
	result transport.MediaDownloadResult
	err    error
}

func assertMediaErrorRedacted(t *testing.T, err error, token, serverURL string) {
	t.Helper()
	if err == nil {
		t.Fatal("DownloadInboundMedia err = nil, want timeout error")
	}
	for _, secret := range []string{token, "bot" + token, serverURL, "/bot"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked %q: %v", secret, err)
		}
	}
}

// TestDownloadInboundMediaTimeoutBoundsGetFileResolution 对应 #544：req.Timeout
// 短于 getFile 延迟时，必须在请求超时内返回 typed deadline 错误并取消 getFile；
// 旧实现会继续使用 adapter client（5s）阻塞直到客户端超时。
func TestDownloadInboundMediaTimeoutBoundsGetFileResolution(t *testing.T) {
	const token = "SECRET-TOKEN-544"
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	var startedOnce, canceledOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/getFile") {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		startedOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
			canceledOnce.Do(func() { close(canceled) })
		case <-release:
			http.Error(w, "released", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	// client 超时远大于 req.Timeout：旧实现忽略 req.Timeout 时会阻塞到 5s。
	client := &http.Client{Timeout: 5 * time.Second}
	a := newTelegramMediaAdapter(t, srv.URL, token, client)
	done := make(chan mediaCallResult, 1)
	go func() {
		result, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
			MediaID: "file-544",
			Timeout: 100 * time.Millisecond,
		})
		done <- mediaCallResult{result: result, err: err}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("getFile request did not reach fake server")
	}
	var got mediaCallResult
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("DownloadInboundMedia ignored req.Timeout and stayed blocked in getFile")
	}
	if !errors.Is(got.err, transport.ErrMediaDownload) || !errors.Is(got.err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v, want ErrMediaDownload wrapping context.DeadlineExceeded", got.err)
	}
	assertMediaErrorRedacted(t, got.err, token, srv.URL)
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("getFile request was not canceled at req.Timeout")
	}
}

// TestDownloadInboundMediaClientTimeoutRedactsTokenAndURL 验证 adapter client
// 自身超时也必须返回规范化 typed deadline 错误，不能把 *url.Error 中带 token
// 的 Bot API URL 暴露到错误文本。
func TestDownloadInboundMediaClientTimeoutRedactsTokenAndURL(t *testing.T) {
	const token = "SECRET-TOKEN-544"
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	var startedOnce, canceledOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/getFile") {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		startedOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
			canceledOnce.Do(func() { close(canceled) })
		case <-release:
			http.Error(w, "released", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	client := &http.Client{Timeout: 50 * time.Millisecond}
	a := newTelegramMediaAdapter(t, srv.URL, token, client)
	done := make(chan mediaCallResult, 1)
	go func() {
		result, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
			MediaID: "file-544",
			Timeout: 5 * time.Second,
		})
		done <- mediaCallResult{result: result, err: err}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("getFile request did not reach fake server")
	}
	var got mediaCallResult
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("DownloadInboundMedia did not return at adapter client timeout")
	}
	if !errors.Is(got.err, transport.ErrMediaDownload) || !errors.Is(got.err, context.DeadlineExceeded) {
		t.Fatalf("client timeout err = %v, want ErrMediaDownload wrapping context.DeadlineExceeded", got.err)
	}
	assertMediaErrorRedacted(t, got.err, token, srv.URL)
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("getFile request was not canceled at adapter client timeout")
	}
}

// mediaDeadlineRecorder 记录每个 HTTP 阶段请求上下文的 deadline，转发到真实
// transport 访问本地 fake server。
type mediaDeadlineRecorder struct {
	mu        sync.Mutex
	deadlines map[string]time.Time
	has       map[string]bool
}

func (r *mediaDeadlineRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	phase := "download"
	if strings.HasSuffix(req.URL.Path, "/getFile") {
		phase = "getFile"
	}
	deadline, ok := req.Context().Deadline()
	r.mu.Lock()
	if r.deadlines == nil {
		r.deadlines = make(map[string]time.Time)
		r.has = make(map[string]bool)
	}
	r.deadlines[phase] = deadline
	r.has[phase] = ok
	r.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

func (r *mediaDeadlineRecorder) deadline(phase string) (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deadlines[phase], r.has[phase]
}

func runTelegramMediaDeadlineCase(t *testing.T, reqTimeout time.Duration) time.Time {
	t.Helper()
	const token = "SECRET-TOKEN-544"
	plain := []byte("\x89PNG\r\n\x1a\ntelegram-deadline-media")
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			_, _ = io.Copy(io.Discard, r.Body)
			startedOnce.Do(func() { close(started) })
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
		case strings.HasSuffix(r.URL.Path, "/file/bot"+token+"/photos/a.jpg"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(plain)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		closeRelease()
		srv.Close()
	})
	recorder := &mediaDeadlineRecorder{}
	// 不设置 http.Client.Timeout，避免 Client 按请求改写 context deadline
	// 掩盖适配器自身的总预算；recorder 观察到的就是适配器传入的截止时间。
	a := newTelegramMediaAdapter(t, srv.URL, token, &http.Client{Transport: recorder})
	done := make(chan mediaCallResult, 1)
	go func() {
		result, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
			MediaID: "file-544",
			Timeout: reqTimeout,
		})
		done <- mediaCallResult{result: result, err: err}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("getFile request did not reach fake server")
	}
	closeRelease()
	var got mediaCallResult
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("DownloadInboundMedia blocked after getFile released")
	}
	if got.err != nil {
		t.Fatalf("DownloadInboundMedia: %v", got.err)
	}
	if !bytes.Equal(got.result.Data, plain) {
		t.Fatalf("data = %q, want %q", got.result.Data, plain)
	}
	getFileDeadline, getFileOK := recorder.deadline("getFile")
	downloadDeadline, downloadOK := recorder.deadline("download")
	if !getFileOK || !downloadOK {
		t.Fatalf("phase deadlines missing: getFile=(%v,%v) download=(%v,%v)", getFileDeadline, getFileOK, downloadDeadline, downloadOK)
	}
	if !getFileDeadline.Equal(downloadDeadline) {
		t.Fatalf("getFile deadline %s != download deadline %s (timeout reset per phase)", getFileDeadline, downloadDeadline)
	}
	return getFileDeadline
}

// TestDownloadInboundMediaTimeoutIsSingleTotalDeadline 对应 #544：getFile 解析与
// 文件下载必须共享同一个总截止时间而不是每阶段重置；0/负 Timeout 使用默认 60s，
// 且默认预算同样覆盖两个阶段。
func TestDownloadInboundMediaTimeoutIsSingleTotalDeadline(t *testing.T) {
	t.Run("requested-budget", func(t *testing.T) {
		deadline := runTelegramMediaDeadlineCase(t, 2*time.Second)
		remaining := time.Until(deadline)
		if remaining <= 0 || remaining > 2*time.Second {
			t.Fatalf("total deadline remaining = %s, want (0, 2s]", remaining)
		}
	})
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{name: "zero-default", timeout: 0},
		{name: "negative-default", timeout: -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deadline := runTelegramMediaDeadlineCase(t, tc.timeout)
			remaining := time.Until(deadline)
			if remaining < telegramMediaDownloadTimeout-5*time.Second || remaining > telegramMediaDownloadTimeout {
				t.Fatalf("default deadline remaining = %s, want about %s", remaining, telegramMediaDownloadTimeout)
			}
		})
	}
}

// TestDownloadInboundMediaDownloadTimeoutAndCallerCancel 验证下载阶段超时与
// getFile 阶段调用方取消都返回 typed error、脱敏并及时取消请求。
func TestDownloadInboundMediaDownloadTimeoutAndCallerCancel(t *testing.T) {
	const token = "SECRET-TOKEN-544"
	t.Run("download-timeout", func(t *testing.T) {
		started := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		var startedOnce, canceledOnce sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getFile") {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			startedOnce.Do(func() { close(started) })
			select {
			case <-r.Context().Done():
				canceledOnce.Do(func() { close(canceled) })
			case <-release:
			}
		}))
		t.Cleanup(func() {
			close(release)
			srv.Close()
		})
		a := newTelegramMediaAdapter(t, srv.URL, token, &http.Client{Timeout: 5 * time.Second})
		done := make(chan mediaCallResult, 1)
		go func() {
			result, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
				MediaID: "file-544",
				Timeout: 100 * time.Millisecond,
			})
			done <- mediaCallResult{result: result, err: err}
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("file download did not reach fake server")
		}
		var got mediaCallResult
		select {
		case got = <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("DownloadInboundMedia did not time out during file download")
		}
		if !errors.Is(got.err, transport.ErrMediaDownload) || !errors.Is(got.err, context.DeadlineExceeded) {
			t.Fatalf("download timeout err = %v, want ErrMediaDownload wrapping context.DeadlineExceeded", got.err)
		}
		assertMediaErrorRedacted(t, got.err, token, srv.URL)
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("file download request was not canceled at timeout")
		}
	})

	t.Run("caller-cancel-during-getfile", func(t *testing.T) {
		started := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		var startedOnce, canceledOnce sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			startedOnce.Do(func() { close(started) })
			select {
			case <-r.Context().Done():
				canceledOnce.Do(func() { close(canceled) })
			case <-release:
			}
		}))
		t.Cleanup(func() {
			close(release)
			srv.Close()
		})
		a := newTelegramMediaAdapter(t, srv.URL, token, &http.Client{Timeout: 5 * time.Second})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan mediaCallResult, 1)
		go func() {
			result, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{MediaID: "file-544"})
			done <- mediaCallResult{result: result, err: err}
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("getFile request did not reach fake server")
		}
		cancel()
		var got mediaCallResult
		select {
		case got = <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("DownloadInboundMedia did not return on caller context cancel")
		}
		if !errors.Is(got.err, transport.ErrMediaDownload) || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("caller cancel err = %v, want ErrMediaDownload wrapping context.Canceled", got.err)
		}
		assertMediaErrorRedacted(t, got.err, token, srv.URL)
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("getFile request was not canceled on caller context cancel")
		}
	})
}
