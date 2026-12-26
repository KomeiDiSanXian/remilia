package webhook

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/connector/conformance"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	testSecret     = "top-secret-value-42"
	testPrevSecret = "previous-secret-99"
	testBody       = `{"kind":"notice","repo":"remilia","org":"komei","sender":"alice","action":"push","summary":"fix","delivery_id":"d-1","occurred_at":"2026-12-19T11:59:00Z"}`
)

func webhookNow() time.Time {
	return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
}

func testAccount() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"}
}

func baseConfig() Config {
	return Config{
		Account:    testAccount(),
		Name:       "ci",
		ListenAddr: "127.0.0.1:0",
		Secret:     testSecret,
		Now:        webhookNow,
		Mapping: connector.Mapping{
			Kind:       "notice",
			ChatID:     `ci/{{ .repo }}`,
			ChatName:   `{{ .repo }}`,
			UserID:     `{{ .sender }}`,
			UserName:   `{{ .sender }}`,
			Text:       `{{ .action }}: {{ .summary }}`,
			NativeID:   `{{ .delivery_id }}`,
			OccurredAt: `{{ .occurred_at }}`,
		},
	}
}

func fixedConfig() Config {
	cfg := baseConfig()
	cfg.Mapping = connector.Mapping{
		Kind:     "notice",
		ChatID:   "fixed-chat",
		UserID:   "fixed-user",
		Text:     "fixed-text",
		NativeID: "fixed-id",
	}
	return cfg
}

func newTestSource(t *testing.T, cfg Config) *Source {
	t.Helper()
	src, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := src.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = src.Close(closeCtx)
	})
	return src
}

// newInMemoryTestSource 构造已就绪但不启动真实监听的 Source，供 #729 的
// ServeHTTP/recorder 内存测试在 synctest bubble 内使用：真实 net.Listen 的
// Accept goroutine 会阻塞在非 bubble 系统调用上，无法形成可持久阻塞的 bubble。
// 这里只跳过监听启动，Handler/Ack/Nack/Recv/Close 行为与断言保持不变；真实
// 监听生命周期由 conformance 测试覆盖。
func newInMemoryTestSource(t *testing.T, cfg Config) *Source {
	t.Helper()
	src, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	src.mu.Lock()
	src.connected = true
	src.mu.Unlock()
	t.Cleanup(func() {
		_ = src.Close(context.Background())
	})
	return src
}

type testWriter struct {
	mu     sync.Mutex
	header http.Header
	code   int
	body   bytes.Buffer
	wrote  chan struct{}
	once   sync.Once
}

func newTestWriter() *testWriter {
	return &testWriter{header: make(http.Header), wrote: make(chan struct{})}
}

func (w *testWriter) Header() http.Header { return w.header }
func (w *testWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.code == 0 {
		w.code = code
	}
	w.mu.Unlock()
	w.once.Do(func() { close(w.wrote) })
}
func (w *testWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.code == 0 {
		w.code = http.StatusOK
	}
	n, err := w.body.Write(p)
	return n, err
}
func (w *testWriter) Code() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.code
}
func (w *testWriter) BodyString() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}

func signedRequest(ctx context.Context, body []byte, secret string, timestamp time.Time, contentType string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)).WithContext(ctx)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	tsValue := strconv.FormatInt(timestamp.Unix(), 10)
	req.Header.Set(egress.HeaderTimestamp, tsValue)
	req.Header.Set(egress.HeaderSignature, egress.Sign(secret, tsValue, body))
	return req
}

func startHandler(t *testing.T, src *Source, req *http.Request) (*testWriter, chan struct{}) {
	t.Helper()
	w := newTestWriter()
	done := make(chan struct{})
	go func() {
		src.Handler().ServeHTTP(w, req)
		close(done)
	}()
	return w, done
}

type recvResult struct {
	deliveries []transport.Delivery
	err        error
}

// issueRequest 发出请求并从 Source 取出 delivery，验证 HTTP 响应在 Ack 前尚未写出。
func issueRequest(t *testing.T, src *Source, req *http.Request) (*testWriter, chan struct{}, transport.Delivery) {
	t.Helper()
	w, done := startHandler(t, src, req)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	recvCh := make(chan recvResult, 1)
	go func() {
		ds, err := src.Recv(ctx)
		recvCh <- recvResult{deliveries: ds, err: err}
	}()
	var res recvResult
	select {
	case res = <-recvCh:
	case <-done:
		cancel()
		t.Fatalf("handler finished before delivery was enqueued: status=%d body=%q", w.Code(), w.BodyString())
	}
	if res.err != nil {
		t.Fatalf("Recv: %v", res.err)
	}
	if len(res.deliveries) != 1 {
		t.Fatalf("Recv returned %d deliveries, want 1", len(res.deliveries))
	}
	select {
	case <-w.wrote:
		t.Fatal("HTTP response was acknowledged before durable spool append/Ack")
	default:
	}
	return w, done, res.deliveries[0]
}

func waitHandlerDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not complete (deadlock guard)")
	}
}

func rejectRequest(t *testing.T, src *Source, req *http.Request) *testWriter {
	t.Helper()
	w := newTestWriter()
	done := make(chan struct{})
	go func() {
		src.Handler().ServeHTTP(w, req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not reject request promptly (deadlock guard)")
	}
	return w
}

// TestWebhookAcceptAckAfterSpoolAppendAndMapping 验证 HTTP 响应在 durable spool
// append 与 Ack 之后才写出，并验证映射、去重与密钥不泄漏。
// #729：在 synctest bubble 中以内存储 spool、recorder 与通道同步执行。
func TestWebhookAcceptAckAfterSpoolAppendAndMapping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newInMemoryTestSource(t, baseConfig())
		recording := spool.NewMemory()
		ctx := context.Background()

		body := []byte(testBody)
		req := signedRequest(ctx, body, testSecret, webhookNow(), "application/json; charset=utf-8")
		req.Header.Set("Authorization", "Bearer "+testSecret)
		req.Header.Set("X-Remilia-Delivery", "d-1")
		w, done, d := issueRequest(t, src, req)
		if d.Receipt == "" {
			t.Fatal("empty delivery receipt")
		}
		if got := d.Raw.Headers[connector.HeaderConnector]; got != "ci" {
			t.Fatalf("connector header = %q, want ci", got)
		}
		if len(d.Raw.Headers) != 1 {
			t.Fatalf("delivery headers contain request data: %+v", d.Raw.Headers)
		}
		if bytes.Contains(d.Raw.Payload, []byte(testSecret)) {
			t.Fatal("delivery payload leaked request secret/header")
		}
		ev, err := connector.NewCodec(nil).Decode(d)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if ev.Chat.ID != "ci/remilia" || ev.Sender.ID != "alice" || ev.NativeID != "d-1" ||
			ev.Segments[0].Text != "push: fix" || !ev.OccurredAt.Equal(time.Date(2026, 12, 19, 11, 59, 0, 0, time.UTC)) {
			t.Fatalf("mapped event = %+v", ev)
		}
		wantKey := connector.MakeDedupKey(testAccount(), "ci", "ci/remilia", "d-1")
		if ev.DedupKey != wantKey || string(d.Receipt) != wantKey {
			t.Fatalf("dedup key = %q receipt = %q, want %q", ev.DedupKey, d.Receipt, wantKey)
		}
		if _, err := recording.Append(ctx, d); err != nil {
			t.Fatalf("spool.Append: %v", err)
		}
		select {
		case <-w.wrote:
			t.Fatal("HTTP response acknowledged before Ack")
		default:
		}
		if err := src.Ack(ctx, d.Receipt); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		waitHandlerDone(t, done)
		if w.Code() != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code())
		}
		if strings.Contains(w.BodyString(), testSecret) || strings.Contains(string(mustJSON(t, src.Status())), testSecret) {
			t.Fatal("secret leaked into response or status")
		}
		stats := src.Status()
		if stats.Intake != 1 || stats.Accepted != 1 || stats.Rejected != 0 || stats.Errors != 0 {
			t.Fatalf("stats after accept = %+v", stats)
		}
		if !stats.Health.LastSuccess.Equal(webhookNow()) || !stats.Health.Ready {
			t.Fatalf("health = %+v", stats.Health)
		}

		// 同一入站身份在 fresh timestamp/body 下仍产生相同 DedupKey，spool 去重。
		req2 := signedRequest(ctx, body, testSecret, webhookNow(), "application/json")
		w2, done2, d2 := issueRequest(t, src, req2)
		if d2.Receipt != d.Receipt {
			t.Fatalf("duplicate receipt = %q, want %q", d2.Receipt, d.Receipt)
		}
		if _, err := recording.Append(ctx, d2); err != nil {
			t.Fatalf("spool.Append duplicate: %v", err)
		}
		if err := src.Ack(ctx, d2.Receipt); err != nil {
			t.Fatalf("Ack duplicate: %v", err)
		}
		waitHandlerDone(t, done2)
		if w2.Code() != http.StatusOK {
			t.Fatalf("duplicate status = %d, want 200", w2.Code())
		}
		if sp := recording.Stats(); sp.Appended != 1 || sp.Deduped != 1 {
			t.Fatalf("spool stats = %+v, want appended=1 deduped=1", sp)
		}
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := jsonx.Marshal(v)
	if err != nil {
		t.Fatalf("json marshal: %v", err)
	}
	return raw
}

// TestWebhookNackReturns503BeforeDurableAppend 验证 Nack 时返回 503 且不泄漏
// 错误细节，随后重试可成功。#729：在 synctest bubble 中执行。
func TestWebhookNackReturns503BeforeDurableAppend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newInMemoryTestSource(t, baseConfig())
		ctx := context.Background()
		req := signedRequest(ctx, []byte(testBody), testSecret, webhookNow(), "application/json")
		w, done, d := issueRequest(t, src, req)
		if err := src.Nack(ctx, d.Receipt, errors.New("spool quota exceeded")); err != nil {
			t.Fatalf("Nack: %v", err)
		}
		waitHandlerDone(t, done)
		if w.Code() != http.StatusServiceUnavailable {
			t.Fatalf("status after Nack = %d, want 503", w.Code())
		}
		if strings.Contains(w.BodyString(), testSecret) || strings.Contains(w.BodyString(), "quota") {
			t.Fatalf("response leaked error detail: %q", w.BodyString())
		}
		stats := src.Status()
		if stats.Accepted != 0 || stats.Rejected != 1 || stats.Backpressure != 1 || stats.Nacks != 1 || stats.Errors != 1 {
			t.Fatalf("unexpected stats after Nack: %+v", stats)
		}

		// 重试可成功。
		req2 := signedRequest(ctx, []byte(testBody), testSecret, webhookNow(), "application/json")
		w2, done2, d2 := issueRequest(t, src, req2)
		recording := spool.NewMemory()
		if _, err := recording.Append(ctx, d2); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := src.Ack(ctx, d2.Receipt); err != nil {
			t.Fatalf("Ack retry: %v", err)
		}
		waitHandlerDone(t, done2)
		if w2.Code() != http.StatusOK {
			t.Fatalf("retry status = %d, want 200", w2.Code())
		}
	})
}

func TestWebhookSignatureTimestampReplayWindow(t *testing.T) {
	src := newTestSource(t, baseConfig())
	body := []byte(testBody)
	ctx := context.Background()
	window := src.cfg.ReplayWindow
	now := webhookNow()
	rejectCases := []struct {
		name string
		req  func() *http.Request
		want string
	}{
		{
			name: "wrong-secret",
			req: func() *http.Request {
				return signedRequest(ctx, body, "wrong-secret", now, "application/json")
			},
			want: "invalid signature",
		},
		{
			name: "missing-signature",
			req: func() *http.Request {
				req := signedRequest(ctx, body, testSecret, now, "application/json")
				req.Header.Del(egress.HeaderSignature)
				return req
			},
			want: "invalid signature",
		},
		{
			name: "missing-timestamp",
			req: func() *http.Request {
				req := signedRequest(ctx, body, testSecret, now, "application/json")
				req.Header.Del(egress.HeaderTimestamp)
				return req
			},
			want: "timestamp outside replay window",
		},
		{
			name: "malformed-timestamp",
			req: func() *http.Request {
				req := signedRequest(ctx, body, testSecret, now, "application/json")
				req.Header.Set(egress.HeaderTimestamp, "not-a-number")
				return req
			},
			want: "timestamp outside replay window",
		},
		{
			name: "expired-replay",
			req: func() *http.Request {
				return signedRequest(ctx, body, testSecret, now.Add(-window-time.Second), "application/json")
			},
			want: "timestamp outside replay window",
		},
		{
			name: "future-skew",
			req: func() *http.Request {
				return signedRequest(ctx, body, testSecret, now.Add(window+time.Second), "application/json")
			},
			want: "timestamp outside replay window",
		},
		{
			name: "tampered-body",
			req: func() *http.Request {
				req := signedRequest(ctx, body, testSecret, now, "application/json")
				req.Body = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)+" ")).Body
				return req
			},
			want: "invalid signature",
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			w := rejectRequest(t, src, tc.req())
			if w.Code() != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", w.Code())
			}
			if !strings.Contains(w.BodyString(), tc.want) {
				t.Fatalf("body = %q, want %q", w.BodyString(), tc.want)
			}
		})
	}
	stats := src.Status()
	if stats.Rejected != uint64(len(rejectCases)) || stats.Errors != uint64(len(rejectCases)) || stats.Accepted != 0 {
		t.Fatalf("stats after rejects = %+v", stats)
	}
	if !src.Ready() {
		t.Fatal("request-level errors must not make webhook not ready")
	}
	if strings.Contains(stats.Health.LastError, testSecret) || strings.Contains(string(mustJSON(t, stats)), testSecret) {
		t.Fatalf("secret leaked in status: %+v", stats)
	}

	// 边界：恰好等于 replay window 的时间戳仍被接受（前后各 window）。
	for _, ts := range []time.Time{now.Add(-window), now.Add(window)} {
		req := signedRequest(ctx, body, testSecret, ts, "application/json")
		w, done, d := issueRequest(t, src, req)
		if err := src.Ack(ctx, d.Receipt); err != nil {
			t.Fatalf("Ack boundary: %v", err)
		}
		waitHandlerDone(t, done)
		if w.Code() != http.StatusOK {
			t.Fatalf("boundary timestamp %s status = %d, want 200", ts, w.Code())
		}
	}
}

func TestWebhookSecretRotationAndFileRedaction(t *testing.T) {
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret.txt")
	const fileSecret = "file-secret-value-77"
	if err := os.WriteFile(secretPath, []byte(fileSecret+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg := baseConfig()
	cfg.Secret = ""
	cfg.SecretFile = secretPath
	cfg.SecretPrevious = testPrevSecret
	src := newTestSource(t, cfg)
	ctx := context.Background()
	for _, secret := range []string{fileSecret, testPrevSecret} {
		req := signedRequest(ctx, []byte(testBody), secret, webhookNow(), "application/json")
		w, done, d := issueRequest(t, src, req)
		if err := src.Ack(ctx, d.Receipt); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		waitHandlerDone(t, done)
		if w.Code() != http.StatusOK {
			t.Fatalf("secret accepted status = %d", w.Code())
		}
	}
	req := signedRequest(ctx, []byte(testBody), "wrong-secret-value", webhookNow(), "application/json")
	w := rejectRequest(t, src, req)
	if w.Code() != http.StatusUnauthorized {
		t.Fatalf("wrong secret status = %d, want 401", w.Code())
	}
	status := src.Status()
	raw := string(mustJSON(t, status))
	for _, secret := range []string{fileSecret, testPrevSecret, "wrong-secret-value"} {
		if strings.Contains(raw, secret) || strings.Contains(w.BodyString(), secret) {
			t.Fatalf("secret %q leaked in status/response: %s / %q", secret, raw, w.BodyString())
		}
	}
}

func TestWebhookSizeTypePayloadAndMethod(t *testing.T) {
	cfg := fixedConfig()
	cfg.MaxBodyBytes = 32
	src := newTestSource(t, cfg)
	ctx := context.Background()

	get := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	w := rejectRequest(t, src, get)
	if w.Code() != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET = %d allow=%q", w.Code(), w.Header().Get("Allow"))
	}

	for _, contentType := range []string{"text/plain", ""} {
		req := signedRequest(ctx, []byte(`{"a":1}`), testSecret, webhookNow(), contentType)
		w := rejectRequest(t, src, req)
		if w.Code() != http.StatusUnsupportedMediaType {
			t.Fatalf("content-type %q = %d, want 415", contentType, w.Code())
		}
	}

	large := []byte(`{"data":"` + strings.Repeat("x", 64) + `"}`)
	w = rejectRequest(t, src, signedRequest(ctx, large, testSecret, webhookNow(), "application/json"))
	if w.Code() != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized = %d, want 413", w.Code())
	}

	w = rejectRequest(t, src, signedRequest(ctx, []byte("{bad-json"), testSecret, webhookNow(), "application/json"))
	if w.Code() != http.StatusBadRequest || !strings.Contains(w.BodyString(), "invalid payload") {
		t.Fatalf("bad json = %d %q", w.Code(), w.BodyString())
	}

	exact := []byte(`{"a":1}`) // len 7 <= 32
	req := signedRequest(ctx, exact, testSecret, webhookNow(), "application/json")
	w, done, d := issueRequest(t, src, req)
	if err := src.Ack(ctx, d.Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	waitHandlerDone(t, done)
	if w.Code() != http.StatusOK {
		t.Fatalf("valid small body = %d, want 200 (body=%q)", w.Code(), w.BodyString())
	}

	badMapCfg := fixedConfig()
	badMapCfg.Mapping.OccurredAt = `{{ .ts }}`
	badSrc := newTestSource(t, badMapCfg)
	badReq := signedRequest(ctx, []byte(`{"ts":"not-a-time"}`), testSecret, webhookNow(), "application/json")
	w = rejectRequest(t, badSrc, badReq)
	if w.Code() != http.StatusBadRequest || !strings.Contains(w.BodyString(), "mapping failed") {
		t.Fatalf("mapping failure = %d %q", w.Code(), w.BodyString())
	}
	if strings.Contains(badSrc.Status().Health.LastError, testSecret) {
		t.Fatal("mapping error leaked secret")
	}
}

func TestWebhookNotReadyBeforeConnect(t *testing.T) {
	src, err := New(baseConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	req := signedRequest(context.Background(), []byte(testBody), testSecret, webhookNow(), "application/json")
	w := rejectRequest(t, src, req)
	if w.Code() != http.StatusServiceUnavailable {
		t.Fatalf("not ready status = %d, want 503", w.Code())
	}
	if src.Ready() {
		t.Fatal("Ready true before Connect")
	}
}

func TestWebhookConfigValidationAndSecretResolution(t *testing.T) {
	invalid := []struct {
		name   string
		mutate func(*Config)
	}{
		{"account", func(c *Config) { c.Account = identity.AccountRef{} }},
		{"name", func(c *Config) { c.Name = "bad/name" }},
		{"listen-empty", func(c *Config) { c.ListenAddr = "" }},
		{"listen-invalid", func(c *Config) { c.ListenAddr = "not-an-address" }},
		{"listen-port", func(c *Config) { c.ListenAddr = "127.0.0.1:99999" }},
		{"path", func(c *Config) { c.Path = "no-slash" }},
		{"secret-missing", func(c *Config) { c.Secret = "" }},
		{"secret-and-file", func(c *Config) { c.SecretFile = "f" }},
		{"previous-and-file", func(c *Config) { c.SecretPrevious = "a"; c.SecretPreviousFile = "b" }},
		{"replay-negative", func(c *Config) { c.ReplayWindow = -time.Second }},
		{"body-negative", func(c *Config) { c.MaxBodyBytes = -1 }},
		{"queue-negative", func(c *Config) { c.QueueSize = -1 }},
		{"read-timeout-negative", func(c *Config) { c.ReadHeaderTimeout = -time.Second }},
		{"shutdown-negative", func(c *Config) { c.ShutdownTimeout = -time.Second }},
		{"content-type", func(c *Config) { c.ContentTypes = []string{"bad;type"} }},
		{"template", func(c *Config) { c.Mapping.Text = "{{ .bad" }},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); !errors.Is(err, connector.ErrInvalidConfig) {
				t.Fatalf("Validate = %v, want ErrInvalidConfig", err)
			}
			if _, err := New(cfg); !errors.Is(err, connector.ErrInvalidConfig) {
				t.Fatalf("New = %v, want ErrInvalidConfig", err)
			}
		})
	}
	// 静态 Validate 不读取文件；New 在运行期读取并解析 secret_file。
	cfg := baseConfig()
	cfg.Secret = ""
	cfg.SecretFile = filepath.Join(t.TempDir(), "missing")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate must not read secret_file: %v", err)
	}
	if _, err := New(cfg); !errors.Is(err, connector.ErrInvalidConfig) {
		t.Fatalf("New missing secret_file = %v, want ErrInvalidConfig", err)
	}
}

// TestWebhookConcurrentDuplicatesRaceFree 验证并发重复请求只追加一次 spool，
// 所有请求得到相同 Receipt 并返回 200。#729：在 synctest bubble 中执行。
func TestWebhookConcurrentDuplicatesRaceFree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newInMemoryTestSource(t, baseConfig())
		ctx := context.Background()
		const total = 16
		recording := spool.NewMemory()
		body := []byte(testBody)
		type result struct {
			w    *testWriter
			done chan struct{}
		}
		results := make(chan result, total)
		var wg sync.WaitGroup
		for range total {
			wg.Go(func() {
				req := signedRequest(ctx, body, testSecret, webhookNow(), "application/json")
				w, done := startHandler(t, src, req)
				results <- result{w: w, done: done}
			})
		}
		var receipts []transport.Receipt
		for range total {
			dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			ds, err := src.Recv(dctx)
			cancel()
			if err != nil {
				t.Fatalf("Recv: %v", err)
			}
			for _, d := range ds {
				receipts = append(receipts, d.Receipt)
				if _, err := recording.Append(ctx, d); err != nil {
					t.Fatalf("Append: %v", err)
				}
				if err := src.Ack(ctx, d.Receipt); err != nil {
					t.Fatalf("Ack: %v", err)
				}
			}
		}
		var collect []result
		for range total {
			collect = append(collect, <-results)
		}
		wg.Wait()
		for _, item := range collect {
			waitHandlerDone(t, item.done)
			if item.w.Code() != http.StatusOK {
				t.Fatalf("concurrent status = %d, want 200", item.w.Code())
			}
		}
		for i, r := range receipts {
			if r != receipts[0] {
				t.Fatalf("receipt[%d] = %q differs from %q", i, r, receipts[0])
			}
		}
		if sp := recording.Stats(); sp.Appended != 1 || sp.Deduped != total-1 {
			t.Fatalf("spool stats = %+v, want appended=1 deduped=%d", sp, total-1)
		}
		if stats := src.Status(); stats.Accepted != total || stats.Rejected != 0 {
			t.Fatalf("stats = %+v", stats)
		}
	})
}

type conformanceDriver struct {
	src  *Source
	path string
	body []byte
}

func (d *conformanceDriver) Trigger(ctx context.Context, _ bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+d.src.Addr()+d.path, bytes.NewReader(d.body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	ts := strconv.FormatInt(d.src.now().Unix(), 10)
	req.Header.Set(egress.HeaderTimestamp, ts)
	req.Header.Set(egress.HeaderSignature, egress.Sign(testSecret, ts, d.body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("conformance webhook status " + http.StatusText(resp.StatusCode))
	}
	return nil
}

// TestWebhookConformance 对应 #439：webhook 连接器通过可复用一致性套件。
func TestWebhookConformance(t *testing.T) {
	conformance.Run(t, conformance.Subject{
		Name:    "ci",
		Account: testAccount(),
		New: func(tb testing.TB, env conformance.Env) (connector.Source, conformance.Driver, error) {
			cfg := baseConfig()
			cfg.Account = env.Account
			cfg.Name = env.Name
			cfg.ListenAddr = "127.0.0.1:0"
			cfg.Path = "/hook"
			src, err := New(cfg)
			if err != nil {
				return nil, nil, err
			}
			tb.Cleanup(func() {
				_ = src.Close(context.Background())
			})
			return src, &conformanceDriver{src: src, path: "/hook", body: []byte(testBody)}, nil
		},
	})
}
