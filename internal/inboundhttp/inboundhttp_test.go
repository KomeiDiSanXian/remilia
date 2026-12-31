package inboundhttp

// #902 入站 HTTP 共享加固原语：默认超时/校验、请求体大小上限与请求级读取
// 截止时间（确定性假 deadline，不依赖真实 sleep/计时）。

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

func TestTimeoutsNormalizeDefaultsAndRejectNegative(t *testing.T) {
	got, err := (Timeouts{}).Normalize()
	if err != nil {
		t.Fatalf("Normalize zero: %v", err)
	}
	if got.ReadHeaderTimeout != DefaultReadHeaderTimeout || got.ReadTimeout != DefaultReadTimeout ||
		got.IdleTimeout != DefaultIdleTimeout || got.MaxHeaderBytes != DefaultMaxHeaderBytes {
		t.Fatalf("defaults = %+v", got)
	}
	for _, tc := range []Timeouts{
		{ReadHeaderTimeout: -time.Second},
		{ReadTimeout: -time.Second},
		{IdleTimeout: -time.Second},
	} {
		if _, err := tc.Normalize(); !errors.Is(err, ErrInvalidTimeout) {
			t.Fatalf("Normalize(%+v) err = %v, want ErrInvalidTimeout", tc, err)
		}
	}
}

func TestNewServerAppliesTimeoutsAndHeaderLimit(t *testing.T) {
	handler := http.NewServeMux()
	srv, err := NewServer(handler, Timeouts{
		ReadHeaderTimeout: 11 * time.Second,
		ReadTimeout:       22 * time.Second,
		IdleTimeout:       33 * time.Second,
		MaxHeaderBytes:    4096,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if srv.Handler != handler || srv.ReadHeaderTimeout != 11*time.Second ||
		srv.ReadTimeout != 22*time.Second || srv.IdleTimeout != 33*time.Second ||
		srv.MaxHeaderBytes != 4096 {
		t.Fatalf("server = %+v", srv)
	}
	if _, err := NewServer(handler, Timeouts{ReadTimeout: -time.Second}); !errors.Is(err, ErrInvalidTimeout) {
		t.Fatalf("negative NewServer err = %v, want ErrInvalidTimeout", err)
	}
}

type trackingBody struct {
	data []byte
	read bool
}

func (b *trackingBody) Read(p []byte) (int, error) {
	b.read = true
	if len(b.data) == 0 {
		return 0, errors.New("unexpected read")
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

func (b *trackingBody) Close() error { return nil }

func TestReadBodyContentLengthLimitSkipsRead(t *testing.T) {
	body := &trackingBody{data: []byte("x")}
	req := httptest.NewRequest(http.MethodPost, "/", body)
	req.ContentLength = 11
	rec := httptest.NewRecorder()
	_, err := ReadBody(rec, req, 10, time.Second)
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("ReadBody err = %v, want ErrBodyTooLarge", err)
	}
	if body.read {
		t.Fatal("body was read despite oversized Content-Length")
	}
}

func TestReadBodyUnknownLengthLimitAndSuccess(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("a", 11)))
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	if _, err := ReadBody(rec, req, 10, time.Second); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("unknown-length body err = %v, want ErrBodyTooLarge", err)
	}
	req = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte("hello")))
	got, err := ReadBody(rec, req, 10, time.Second)
	if err != nil || string(got) != "hello" {
		t.Fatalf("ReadBody = %q, %v; want hello", got, err)
	}
}

type fakeTimeoutError struct{}

func (fakeTimeoutError) Error() string   { return "fake read timeout" }
func (fakeTimeoutError) Timeout() bool   { return true }
func (fakeTimeoutError) Temporary() bool { return true }

type deadlineRecorder struct {
	header  http.Header
	once    sync.Once
	trigger chan struct{}
	mu      sync.Mutex
	calls   []time.Time
}

func newDeadlineRecorder() *deadlineRecorder {
	return &deadlineRecorder{header: make(http.Header), trigger: make(chan struct{})}
}

func (w *deadlineRecorder) Header() http.Header { return w.header }
func (w *deadlineRecorder) Write([]byte) (int, error) {
	return 0, nil
}
func (w *deadlineRecorder) WriteHeader(int) {}

func (w *deadlineRecorder) SetReadDeadline(t time.Time) error {
	w.mu.Lock()
	w.calls = append(w.calls, t)
	w.mu.Unlock()
	if !t.IsZero() {
		w.once.Do(func() { close(w.trigger) })
	}
	return nil
}

type deadlineBody struct {
	trigger <-chan struct{}
}

func (b *deadlineBody) Read([]byte) (int, error) {
	<-b.trigger
	return 0, fakeTimeoutError{}
}

func (b *deadlineBody) Close() error { return nil }

func TestReadBodySetsAndExpiresDeadlineOnTimeout(t *testing.T) {
	rec := newDeadlineRecorder()
	body := &deadlineBody{trigger: rec.trigger}
	req := httptest.NewRequest(http.MethodPost, "/", body)
	req.ContentLength = 10
	_, err := ReadBody(rec, req, 10, time.Second)
	if !errors.Is(err, ErrBodyTimeout) {
		t.Fatalf("ReadBody timeout err = %v, want ErrBodyTimeout", err)
	}
	if !IsTimeout(err) {
		t.Fatal("IsTimeout(ErrBodyTimeout) = false")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.calls) != 2 {
		t.Fatalf("SetReadDeadline calls = %d, want 2 (set + expire)", len(rec.calls))
	}
	if rec.calls[0].IsZero() {
		t.Fatal("initial deadline is zero")
	}
	if !rec.calls[1].Equal(expiredReadDeadline()) || rec.calls[1].IsZero() {
		t.Fatalf("deadline after timeout = %v, want expired %v", rec.calls[1], expiredReadDeadline())
	}
}

type partialErrorBody struct {
	sent bool
}

func (b *partialErrorBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, "part"), nil
	}
	return 0, errors.New("broken body")
}

func (b *partialErrorBody) Close() error { return nil }

func TestReadBodyExpiresDeadlineOnLimitAndReadError(t *testing.T) {
	t.Run("unknown-length-over-limit", func(t *testing.T) {
		rec := newDeadlineRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("a", 11)))
		req.ContentLength = -1
		if _, err := ReadBody(rec, req, 10, time.Second); !errors.Is(err, ErrBodyTooLarge) {
			t.Fatalf("ReadBody err = %v, want ErrBodyTooLarge", err)
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if len(rec.calls) != 2 || rec.calls[0].IsZero() ||
			!rec.calls[1].Equal(expiredReadDeadline()) || rec.calls[1].IsZero() {
			t.Fatalf("deadline calls = %+v, want future then expired", rec.calls)
		}
	})
	t.Run("partial-read-error", func(t *testing.T) {
		rec := newDeadlineRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", &partialErrorBody{})
		req.ContentLength = -1
		if _, err := ReadBody(rec, req, 10, time.Second); err == nil || errors.Is(err, ErrBodyTooLarge) || errors.Is(err, ErrBodyTimeout) {
			t.Fatalf("ReadBody err = %v, want generic read error", err)
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if len(rec.calls) != 2 || rec.calls[0].IsZero() ||
			!rec.calls[1].Equal(expiredReadDeadline()) || rec.calls[1].IsZero() {
			t.Fatalf("deadline calls = %+v, want future then expired", rec.calls)
		}
	})
}

func TestReadBodyClearsDeadlineOnSuccess(t *testing.T) {
	rec := newDeadlineRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("ok"))
	req.ContentLength = 2
	got, err := ReadBody(rec, req, 10, time.Second)
	if err != nil || string(got) != "ok" {
		t.Fatalf("ReadBody = %q, %v", got, err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.calls) != 2 || rec.calls[0].IsZero() || !rec.calls[1].IsZero() {
		t.Fatalf("deadline calls = %+v, want set then clear", rec.calls)
	}
}

// TestReadBodyChunkedOverLimitStalledClientTerminates902 回归 #902 评审阻塞项：
// chunked/未知长度请求体超过 maxBytes 后客户端在 chunk 中途停滞时，ReadBody 必须
// 让 net/http 跳过/立即终止未读 body drain 并关闭连接，而不是清空 deadline 后在
// post-handler drain 中无限阻塞连接 goroutine。
func TestReadBodyChunkedOverLimitStalledClientTerminates902(t *testing.T) {
	leaktest.Check(t)
	const (
		maxBody     = 1024
		readTimeout = 150 * time.Millisecond
	)
	handlerDone := make(chan struct{})
	var gotErr atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		_, err := ReadBody(w, r, maxBody, readTimeout)
		gotErr.Store(err)
		if errors.Is(err, ErrBodyTooLarge) {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "unexpected", http.StatusInternalServerError)
	})
	srv, err := NewServer(mux, Timeouts{
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       readTimeout,
		IdleTimeout:       time.Second,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
		<-serveDone
	})

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	// 声明一个 0x800（2048 字节）chunk，只发送 maxBody+1（1025）字节后停滞在
	// chunk 中途；LimitReader/MaxBytesReader 读取到上限后必须终止连接，而不是在
	// net/http post-handler drain 中等客户端补齐 2048 字节。
	request := "POST /upload HTTP/1.1\r\nHost: " + ln.Addr().String() +
		"\r\nTransfer-Encoding: chunked\r\n\r\n800\r\n" + strings.Repeat("a", maxBody+1)
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("write stalled chunked request: %v", err)
	}

	readDone := make(chan error, 1)
	var response bytes.Buffer
	go func() {
		_, readErr := io.Copy(&response, conn)
		readDone <- readErr
	}()
	select {
	case <-readDone:
	case <-time.After(3 * time.Second):
		t.Fatal("chunked over-limit stalled request did not terminate within guard (connection/handler blocked in drain)")
	}
	if !strings.Contains(response.String(), "413") {
		t.Fatalf("response = %q, want 413 body too large", response.String())
	}
	select {
	case <-handlerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not return for over-limit chunked body")
	}
	if errAny := gotErr.Load(); errAny == nil || !errors.Is(errAny.(error), ErrBodyTooLarge) {
		t.Fatalf("ReadBody error = %v, want ErrBodyTooLarge", errAny)
	}
}
