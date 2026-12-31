package transport

// #897：默认 HTTP Transport 共享复用、自定义 Transport 隔离与 per-call
// 客户端复制/重定向策略的确定性行为回归测试。

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mediaReuseRoundTripper struct{}

func (*mediaReuseRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("mediaReuseRoundTripper must not be called")
}

func closeMediaTestIdleConnections() {
	if tr, ok := hardenedMediaTransport(nil).(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	}
}

func waitForMediaConnectionIdle897(t *testing.T, idle <-chan struct{}) {
	t.Helper()
	select {
	case <-idle:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for HTTP connection to become idle")
	}
}

// TestMediaHTTPClientSharedDefaultTransportReusesConnection897 验证 nil 客户端与
// 适配器风格（nil Transport）客户端连续下载复用同一条 TCP 连接；若每次下载都
// 克隆默认 Transport，第二次请求会新建连接并被连接计数捕获。
func TestMediaHTTPClientSharedDefaultTransportReusesConnection897(t *testing.T) {
	payload := []byte("\x89PNG\r\n\x1a\nshared-transport-reuse-897")
	cases := []struct {
		name   string
		client func() *http.Client
	}{
		{name: "nil-client", client: func() *http.Client { return nil }},
		{name: "adapter-like-client", client: func() *http.Client {
			return &http.Client{Timeout: 5 * time.Second}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var newConns atomic.Int32
			idle := make(chan struct{}, 8)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(payload)
			}))
			srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				switch state {
				case http.StateNew:
					newConns.Add(1)
				case http.StateIdle:
					select {
					case idle <- struct{}{}:
					default:
					}
				}
			}
			srv.Start()
			t.Cleanup(func() {
				srv.Close()
				closeMediaTestIdleConnections()
			})

			client := tc.client()
			for i := range 2 {
				if i > 0 {
					waitForMediaConnectionIdle897(t, idle)
				}
				got, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
					Client: client,
					URL:    srv.URL + "/a.png",
				})
				if err != nil {
					t.Fatalf("download %d: %v", i+1, err)
				}
				if !bytes.Equal(got.Data, payload) {
					t.Fatalf("download %d data = %q, want %q", i+1, got.Data, payload)
				}
			}
			waitForMediaConnectionIdle897(t, idle)
			if got := newConns.Load(); got != 1 {
				t.Fatalf("sequential downloads opened %d TCP connections, want 1 shared pooled connection", got)
			}
		})
	}
}

// TestHTTPMediaDownloadSharedTransportParallelRaceClean897 验证共享默认
// Transport 在并发下载下返回完整内容且 race-clean（配合 -race 运行）；不同
// goroutine 使用独立适配器风格客户端，只共享包级 Transport 连接池。
func TestHTTPMediaDownloadSharedTransportParallelRaceClean897(t *testing.T) {
	payload := bytes.Repeat([]byte("parallel-media-897"), 256)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(func() {
		srv.Close()
		closeMediaTestIdleConnections()
	})

	const (
		workers    = 8
		perWorker  = 3
		totalCalls = workers * perWorker
	)
	errCh := make(chan error, totalCalls)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			client := &http.Client{Timeout: 5 * time.Second}
			for range perWorker {
				got, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
					Client: client,
					URL:    srv.URL + "/parallel.png",
				})
				if err != nil {
					errCh <- err
					return
				}
				if !bytes.Equal(got.Data, payload) {
					errCh <- errors.New("parallel download payload mismatch")
					return
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("parallel download failed: %v", err)
	}
}

// TestHardenedMediaTransportSharesDefaultClonesCustom897 验证共享默认
// Transport 只初始化一次且 TLS 最低版本 >= 1.2；自定义 *http.Transport 每次
// 调用都克隆（不缓存任意指针、不修改调用方配置），非 *http.Transport 保持原样。
func TestHardenedMediaTransportSharesDefaultClonesCustom897(t *testing.T) {
	if _, ok := http.DefaultTransport.(*http.Transport); !ok {
		t.Fatalf("http.DefaultTransport type = %T, want *http.Transport", http.DefaultTransport)
	}

	shared := hardenedMediaTransport(nil)
	if shared == nil {
		t.Fatal("hardenedMediaTransport(nil) returned nil")
	}
	if again := hardenedMediaTransport(nil); again != shared {
		t.Fatal("hardenedMediaTransport(nil) did not reuse shared default transport across calls")
	}
	if viaDefault := hardenedMediaTransport(http.DefaultTransport); viaDefault != shared {
		t.Fatal("hardenedMediaTransport(http.DefaultTransport) did not reuse shared default transport")
	}
	if shared == http.DefaultTransport {
		t.Fatal("shared hardened transport must not alias http.DefaultTransport")
	}
	sharedTransport, ok := shared.(*http.Transport)
	if !ok {
		t.Fatalf("shared hardened transport type = %T, want *http.Transport", shared)
	}
	if sharedTransport.TLSClientConfig == nil || sharedTransport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("shared hardened transport TLS min = %+v, want >= TLS1.2", sharedTransport.TLSClientConfig)
	}

	customTLS := &tls.Config{MinVersion: tls.VersionTLS10}
	custom := &http.Transport{TLSClientConfig: customTLS}
	cloneA := hardenedMediaTransport(custom).(*http.Transport)
	cloneB := hardenedMediaTransport(custom).(*http.Transport)
	if cloneA == custom || cloneB == custom {
		t.Fatal("hardenedMediaTransport returned custom transport without cloning")
	}
	if cloneA == cloneB {
		t.Fatal("hardenedMediaTransport cached a clone by caller pointer; custom transports must clone per call")
	}
	if custom.TLSClientConfig != customTLS || customTLS.MinVersion != tls.VersionTLS10 {
		t.Fatal("hardenedMediaTransport mutated caller custom transport TLS config")
	}
	for name, clone := range map[string]*http.Transport{"cloneA": cloneA, "cloneB": cloneB} {
		if clone.TLSClientConfig == customTLS {
			t.Fatalf("%s reused caller TLS config instead of cloning", name)
		}
		if clone.TLSClientConfig == nil || clone.TLSClientConfig.MinVersion < tls.VersionTLS12 {
			t.Fatalf("%s TLS min = %+v, want >= TLS1.2", name, clone.TLSClientConfig)
		}
	}

	unsetTLS := &tls.Config{}
	unset := &http.Transport{TLSClientConfig: unsetTLS}
	unsetClone := hardenedMediaTransport(unset).(*http.Transport)
	if unset.TLSClientConfig != unsetTLS || unsetTLS.MinVersion != 0 {
		t.Fatal("hardenedMediaTransport mutated caller TLS config with unset MinVersion")
	}
	if unsetClone.TLSClientConfig == unsetTLS || unsetClone.TLSClientConfig == nil ||
		unsetClone.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("unset TLS clone min = %+v, want cloned config adjusted to >= TLS1.2", unsetClone.TLSClientConfig)
	}

	empty := &http.Transport{}
	emptyClone := hardenedMediaTransport(empty).(*http.Transport)
	if emptyClone == empty {
		t.Fatal("hardenedMediaTransport did not clone zero-value transport")
	}
	if emptyClone.TLSClientConfig == nil || emptyClone.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("zero-value transport clone TLS min = %+v, want >= TLS1.2", emptyClone.TLSClientConfig)
	}

	highTLS := &tls.Config{MinVersion: tls.VersionTLS13}
	high := &http.Transport{TLSClientConfig: highTLS}
	highClone := hardenedMediaTransport(high).(*http.Transport)
	if highClone == high {
		t.Fatal("hardenedMediaTransport did not clone custom transport with TLS config")
	}
	if high.TLSClientConfig != highTLS || highTLS.MinVersion != tls.VersionTLS13 {
		t.Fatal("hardenedMediaTransport mutated caller higher TLS MinVersion")
	}
	if highClone.TLSClientConfig == highTLS {
		t.Fatal("hardenedMediaTransport did not clone caller TLS config")
	}
	if highClone.TLSClientConfig.MinVersion != tls.VersionTLS13 {
		t.Fatalf("cloned TLS min = %d, want TLS1.3 preserved", highClone.TLSClientConfig.MinVersion)
	}

	wrapper := &mediaReuseRoundTripper{}
	if got := hardenedMediaTransport(wrapper); got != http.RoundTripper(wrapper) {
		t.Fatalf("hardenedMediaTransport(wrapper) = %T, want original wrapper", got)
	}
}

// TestMediaHTTPClientPerCallCopyAndRedirectPolicy897 验证每次下载复制调用方
// 客户端、不修改其 Transport/CheckRedirect，自定义 CheckRedirect 仍被调用且
// 拒绝时映射为 typed ErrMediaDownload。
func TestMediaHTTPClientPerCallCopyAndRedirectPolicy897(t *testing.T) {
	var redirectHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer same-host-897" {
			http.Error(w, "missing same-host header", http.StatusBadRequest)
			return
		}
		redirectHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("redirected-ok"))
	}))
	t.Cleanup(func() {
		srv.Close()
		closeMediaTestIdleConnections()
	})

	customClient := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			redirectHits.Add(1)
			return nil
		},
	}
	origRedirectPtr := reflect.ValueOf(customClient.CheckRedirect).Pointer()
	payload, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
		Client:  customClient,
		URL:     srv.URL + "/start",
		Headers: map[string]string{"Authorization": "Bearer same-host-897"},
	})
	if err != nil {
		t.Fatalf("custom redirect download: %v", err)
	}
	if string(payload.Data) != "redirected-ok" {
		t.Fatalf("payload = %q, want redirected-ok", payload.Data)
	}
	if customClient.Transport != nil {
		t.Fatal("HTTPMediaDownload mutated caller client Transport")
	}
	if customClient.CheckRedirect == nil || reflect.ValueOf(customClient.CheckRedirect).Pointer() != origRedirectPtr {
		t.Fatal("HTTPMediaDownload mutated caller CheckRedirect")
	}

	var rejected atomic.Int32
	rejectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			rejected.Add(1)
			return errors.New("caller policy rejects redirect")
		},
	}
	_, err = HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
		Client: rejectClient,
		URL:    srv.URL + "/start",
	})
	if !errors.Is(err, ErrMediaDownload) || !strings.Contains(err.Error(), "redirect rejected") {
		t.Fatalf("custom redirect rejection err = %v, want typed ErrMediaDownload redirect rejected", err)
	}
	if rejected.Load() != 1 {
		t.Fatalf("custom CheckRedirect calls = %d, want 1", rejected.Load())
	}
	if rejectClient.Transport != nil || rejectClient.CheckRedirect == nil {
		t.Fatal("rejected redirect download mutated caller client")
	}

	nilRedirectClient := &http.Client{Timeout: 5 * time.Second}
	okPayload, err := HTTPMediaDownload(context.Background(), HTTPMediaDownloadOptions{
		Client:  nilRedirectClient,
		URL:     srv.URL + "/start",
		Headers: map[string]string{"Authorization": "Bearer same-host-897"},
	})
	if err != nil || string(okPayload.Data) != "redirected-ok" {
		t.Fatalf("nil-CheckRedirect download = %q, %v", okPayload.Data, err)
	}
	if nilRedirectClient.Transport != nil || nilRedirectClient.CheckRedirect != nil {
		t.Fatal("HTTPMediaDownload mutated nil-Transport/nil-CheckRedirect caller client")
	}
}
