package inboundhttp

// #902 入站 HTTP 共享加固原语：默认超时/校验、请求体大小上限与请求级读取
// 截止时间（确定性假 deadline，不依赖真实 sleep/计时）。

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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

func TestReadBodySetsAndClearsDeadlineAndClassifiesTimeout(t *testing.T) {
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
		t.Fatalf("SetReadDeadline calls = %d, want 2 (set + clear)", len(rec.calls))
	}
	if rec.calls[0].IsZero() {
		t.Fatal("initial deadline is zero")
	}
	if !rec.calls[1].IsZero() {
		t.Fatalf("deadline not cleared after read: %v", rec.calls[1])
	}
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
