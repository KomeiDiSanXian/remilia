package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestS3Backend(t *testing.T, f *fakeS3, tweak func(*ObjectStoreConfig)) *S3Backend {
	t.Helper()
	cfg := f.objectConfig("tenant-a")
	if tweak != nil {
		tweak(cfg)
	}
	backend, err := NewS3Backend(*cfg)
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	return backend
}

func assertNoSecretLeak(t *testing.T, err error, values ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
	text := err.Error()
	for _, value := range values {
		if value != "" && strings.Contains(text, value) {
			t.Fatalf("error leaked %q: %s", value, text)
		}
	}
}

// TestObjectStoreConfigValidationAndHTTPSPolicy 覆盖 #432 的必填字段、TLS 守卫、
// 凭据/env 形式与默认值，且错误文本不回显 endpoint/凭据。
func TestObjectStoreConfigValidationAndHTTPSPolicy(t *testing.T) {
	valid := func() ObjectStoreConfig {
		return ObjectStoreConfig{
			Endpoint:  "https://s3.example.com",
			Bucket:    "media-bucket",
			AccessKey: "ACCESS_KEY_VALUE",
			SecretKey: "SECRET_KEY_VALUE",
		}
	}
	cfg := valid()
	if _, _, err := normalizeObjectStoreConfig(&cfg); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if cfg.Region != "us-east-1" || cfg.Prefix != "" || cfg.Timeout != 30*time.Second ||
		cfg.MaxBytes != 256<<20 || cfg.RetryBackoff != 200*time.Millisecond || cfg.MaxBackoff != 5*time.Second {
		t.Fatalf("defaults = %+v", cfg)
	}
	cfg = valid()
	cfg.Prefix = "/media"
	if err := ValidateObjectStoreConfig(&cfg); err != nil || cfg.Prefix != "media/" {
		t.Fatalf("prefix normalization = %q, %v", cfg.Prefix, err)
	}

	cases := []struct {
		name   string
		mutate func(*ObjectStoreConfig)
		want   string
	}{
		{"missing endpoint", func(c *ObjectStoreConfig) { c.Endpoint = "" }, "endpoint is required"},
		{"invalid endpoint", func(c *ObjectStoreConfig) { c.Endpoint = "://bad" }, "not a valid URL"},
		{"unsupported scheme", func(c *ObjectStoreConfig) { c.Endpoint = "ftp://s3.example.com" }, "must use https"},
		{"http non-loopback rejected", func(c *ObjectStoreConfig) { c.Endpoint = "http://s3.example.com" }, "requires https"},
		{"endpoint credentials rejected", func(c *ObjectStoreConfig) { c.Endpoint = "https://user:pass@s3.example.com" }, "must not embed credentials"},
		{"endpoint query rejected", func(c *ObjectStoreConfig) { c.Endpoint = "https://s3.example.com?token=secret" }, "must not contain query"},
		{"missing bucket", func(c *ObjectStoreConfig) { c.Bucket = "" }, "bucket is required"},
		{"invalid bucket", func(c *ObjectStoreConfig) { c.Bucket = "bad/bucket" }, "bucket is invalid"},
		{"missing access", func(c *ObjectStoreConfig) { c.AccessKey = "" }, "access_key is required"},
		{"missing secret", func(c *ObjectStoreConfig) { c.SecretKey = "" }, "secret_key is required"},
		{"negative timeout", func(c *ObjectStoreConfig) { c.Timeout = -time.Second }, "timeout must be >= 0"},
		{"negative retries", func(c *ObjectStoreConfig) { c.MaxRetries = -1 }, "max_retries"},
		{"too many retries", func(c *ObjectStoreConfig) { c.MaxRetries = 11 }, "max_retries"},
		{"negative backoff", func(c *ObjectStoreConfig) { c.RetryBackoff = -time.Second }, "retry_backoff"},
		{"negative max backoff", func(c *ObjectStoreConfig) { c.MaxBackoff = -time.Second }, "max_backoff"},
		{"negative max bytes", func(c *ObjectStoreConfig) { c.MaxBytes = -1 }, "max_bytes"},
		{"prefix traversal", func(c *ObjectStoreConfig) { c.Prefix = "../escape" }, "must not contain '..'"},
		{"invalid region", func(c *ObjectStoreConfig) { c.Region = "us/east" }, "region is invalid"},
		{"virtual host ip", func(c *ObjectStoreConfig) {
			c.Endpoint = "https://127.0.0.1:9000"
			c.VirtualHost = true
		}, "virtual_host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := valid()
			tc.mutate(&c)
			err := ValidateObjectStoreConfig(&c)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v, want %q", err, tc.want)
			}
			assertNoSecretLeak(t, err, c.Endpoint, c.AccessKey, c.SecretKey)
		})
	}

	// HTTP 只允许回环（或显式 allow_insecure_http）。
	for _, endpoint := range []string{
		"http://127.0.0.1:9000",
		"http://localhost:9000",
		"http://[::1]:9000",
	} {
		c := valid()
		c.Endpoint = endpoint
		if err := ValidateObjectStoreConfig(&c); err != nil {
			t.Fatalf("loopback http %s rejected: %v", endpoint, err)
		}
	}
	c := valid()
	c.Endpoint = "http://s3.internal:9000"
	c.AllowInsecure = true
	if err := ValidateObjectStoreConfig(&c); err != nil {
		t.Fatalf("explicit allow_insecure_http rejected: %v", err)
	}
}

// TestS3BackendContractPutGetStatListDeleteHealth 覆盖 S3 后端 put/get/stat/list/
// delete/health、去重、零字节/上限/缺失/损坏 typed error 与 Close 幂等。
func TestS3BackendContractPutGetStatListDeleteHealth(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	b := newTestS3Backend(t, f, func(c *ObjectStoreConfig) { c.MaxBytes = 1 << 20 })

	data := []byte("content-addressed media bytes")
	hash := HashBytes(data)
	ref := Ref{Hash: "sha256:" + strings.ToUpper(hash), Size: int64(len(data)), MIME: "image/png"}
	if err := b.Put(ctx, ref, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// 相同内容重复 Put 幂等，只保留一个对象。
	if err := b.Put(ctx, Ref{Hash: hash}, data); err != nil {
		t.Fatalf("Put duplicate: %v", err)
	}
	got, err := b.Get(ctx, Ref{Hash: hash})
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get = %q, %v", got, err)
	}
	info, err := b.Stat(ctx, Ref{Hash: hash})
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Ref.Hash != hash || info.Size != int64(len(data)) || info.Key != hash || info.ETag == "" || info.LastModified.IsZero() {
		t.Fatalf("Stat info = %+v", info)
	}
	list, err := b.List(ctx, "")
	if err != nil || len(list) != 1 || list[0].Ref.Hash != hash {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if filtered, err := b.List(ctx, hash[:4]); err != nil || len(filtered) != 1 {
		t.Fatalf("List prefix = %+v, %v", filtered, err)
	}
	if other, err := b.List(ctx, "ffff"); err != nil || len(other) != 0 {
		t.Fatalf("List nonmatching = %+v, %v", other, err)
	}

	// 零字节对象边界。
	emptyHash := HashBytes(nil)
	if err := b.Put(ctx, Ref{Hash: emptyHash}, nil); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	empty, err := b.Get(ctx, Ref{Hash: emptyHash})
	if err != nil || len(empty) != 0 {
		t.Fatalf("Get empty = %q, %v", empty, err)
	}

	// 校验/大小限制 typed error。
	if err := b.Put(ctx, Ref{Hash: HashBytes([]byte("other"))}, data); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("Put mismatch = %v, want ErrHashMismatch", err)
	}
	oversize := bytes.Repeat([]byte("x"), 1<<20+1)
	if err := b.Put(ctx, Ref{Hash: HashBytes(oversize)}, oversize); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Put oversize = %v, want ErrTooLarge", err)
	}
	if _, err := b.Get(ctx, Ref{Hash: "not-a-hash"}); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("Get invalid hash = %v", err)
	}

	// 缺失对象与损坏对象。
	missing := HashBytes([]byte("missing"))
	if _, err := b.Get(ctx, Ref{Hash: missing}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing = %v, want ErrNotFound", err)
	}
	if _, err := b.Stat(ctx, Ref{Hash: missing}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing = %v, want ErrNotFound", err)
	}
	if err := b.Delete(ctx, Ref{Hash: missing}); err != nil {
		t.Fatalf("Delete missing = %v, want nil (idempotent)", err)
	}
	corruptKey := "tenant-a/objects/" + hash[:2] + "/" + hash[2:4] + "/" + hash
	f.setCorrupt(corruptKey, []byte("tampered"))
	if _, err := b.Get(ctx, Ref{Hash: hash}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Get corrupt = %v, want ErrCorrupt", err)
	}
	f.clearCorrupt(corruptKey)

	if err := b.Delete(ctx, Ref{Hash: hash}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := b.Get(ctx, Ref{Hash: hash}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after delete = %v", err)
	}

	if err := b.Health(ctx); err != nil {
		t.Fatalf("Health: %v", err)
	}
	if stats := b.BackendStats(); stats.Requests == 0 || stats.Errors == 0 || !stats.Healthy {
		t.Fatalf("backend stats = %+v", stats)
	}
	// 错误计数包含前序失败，但成功请求后 Health 为 true。
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := b.Health(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("Health after close = %v", err)
	}
	if _, err := b.Get(ctx, Ref{Hash: emptyHash}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Get after close = %v", err)
	}
}

type sleepRecorder struct {
	durations []time.Duration
}

func (s *sleepRecorder) sleep(ctx context.Context, d time.Duration) error {
	s.durations = append(s.durations, d)
	return ctx.Err()
}

// TestS3BackendRetriesBackoffAndErrorClassification 验证 5xx 重试/指数退避、
// 4xx/认证/412 不重试与 typed error，不依赖真实 sleep。
func TestS3BackendRetriesBackoffAndErrorClassification(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	var puts atomic.Int32
	f.intercept = func(method, key string, r *http.Request) (int, bool) {
		if method == http.MethodPut {
			if puts.Add(1) <= 2 {
				return http.StatusInternalServerError, true
			}
		}
		return 0, false
	}
	rec := &sleepRecorder{}
	b := newTestS3Backend(t, f, func(c *ObjectStoreConfig) {
		c.MaxRetries = 2
		c.RetryBackoff = 10 * time.Millisecond
		c.MaxBackoff = 100 * time.Millisecond
		c.Sleep = rec.sleep
	})
	data := []byte("retry me")
	hash := HashBytes(data)
	if err := b.Put(ctx, Ref{Hash: hash}, data); err != nil {
		t.Fatalf("Put with transient 500s: %v", err)
	}
	if puts.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", puts.Load())
	}
	if len(rec.durations) != 2 || rec.durations[0] != 10*time.Millisecond || rec.durations[1] != 20*time.Millisecond {
		t.Fatalf("backoff durations = %v", rec.durations)
	}
	stats := b.BackendStats()
	if stats.Retries != 2 {
		t.Fatalf("retries = %d, want 2", stats.Retries)
	}
	if _, ok := f.rawObject("tenant-a/objects/" + hash[:2] + "/" + hash[2:4] + "/" + hash); !ok {
		t.Fatal("object not stored after retry success")
	}

	t.Run("retry exhausted", func(t *testing.T) {
		f2 := newFakeS3(t, "media-bucket")
		var calls atomic.Int32
		f2.intercept = func(method, key string, r *http.Request) (int, bool) {
			calls.Add(1)
			return http.StatusServiceUnavailable, true
		}
		rec2 := &sleepRecorder{}
		b2 := newTestS3Backend(t, f2, func(c *ObjectStoreConfig) {
			c.MaxRetries = 1
			c.RetryBackoff = 5 * time.Millisecond
			c.MaxBackoff = 5 * time.Millisecond
			c.Sleep = rec2.sleep
		})
		err := b2.Put(ctx, Ref{Hash: HashBytes([]byte("x"))}, []byte("x"))
		if !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("exhausted error = %v, want ErrBackendUnavailable", err)
		}
		if calls.Load() != 2 || len(rec2.durations) != 1 {
			t.Fatalf("calls=%d sleeps=%d", calls.Load(), len(rec2.durations))
		}
		assertNoSecretLeak(t, err, f2.server.URL, "media-bucket", "test-access-key", "test-secret-key")
	})

	t.Run("auth and client errors do not retry", func(t *testing.T) {
		for _, tc := range []struct {
			status int
			want   error
		}{
			{http.StatusUnauthorized, ErrBackendAuth},
			{http.StatusForbidden, ErrBackendAuth},
			{http.StatusBadRequest, ErrBackendProtocol},
			{http.StatusPreconditionFailed, ErrPreconditionFailed},
		} {
			f3 := newFakeS3(t, "media-bucket")
			var calls atomic.Int32
			f3.intercept = func(method, key string, r *http.Request) (int, bool) {
				calls.Add(1)
				return tc.status, true
			}
			b3 := newTestS3Backend(t, f3, func(c *ObjectStoreConfig) { c.MaxRetries = 3 })
			err := b3.Health(ctx)
			if !errors.Is(err, tc.want) {
				t.Fatalf("status %d error = %v, want %v", tc.status, err, tc.want)
			}
			if calls.Load() != 1 {
				t.Fatalf("status %d retried: calls=%d", tc.status, calls.Load())
			}
			assertNoSecretLeak(t, err, f3.server.URL, "media-bucket", "test-access-key", "test-secret-key")
		}
	})

	t.Run("health failures classified", func(t *testing.T) {
		f4 := newFakeS3(t, "media-bucket")
		b4 := newTestS3Backend(t, f4, func(c *ObjectStoreConfig) {
			c.Bucket = "missing-bucket"
			c.MaxRetries = 0
		})
		err := b4.Health(ctx)
		if !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("missing bucket health = %v, want ErrBackendUnavailable", err)
		}
		assertNoSecretLeak(t, err, f4.server.URL, "missing-bucket")
		if b4.BackendStats().Healthy {
			t.Fatal("missing bucket marked healthy")
		}
		f4.intercept = func(method, key string, r *http.Request) (int, bool) {
			return http.StatusForbidden, true
		}
		b5 := newTestS3Backend(t, f4, func(c *ObjectStoreConfig) { c.MaxRetries = 2 })
		if err := b5.Health(ctx); !errors.Is(err, ErrBackendAuth) {
			t.Fatalf("auth health = %v", err)
		}
		f4.intercept = nil
		if err := b5.Health(ctx); err != nil {
			t.Fatalf("recovered healthy = %v", err)
		}
		if !b5.BackendStats().Healthy {
			t.Fatal("recovered backend not healthy")
		}
	})
}

// TestS3BackendSigV4HeadersAndNoRedirect 验证 SigV4 头、内容 hash 头、会话 token
// 签名与拒绝重定向（避免凭据转发/HTTPS 降级）。
func TestS3BackendSigV4HeadersAndNoRedirect(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "media-bucket")
	b := newTestS3Backend(t, f, func(c *ObjectStoreConfig) {
		c.SessionToken = "session-token-value"
		c.Now = func() time.Time { return time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC) }
	})
	data := []byte("signed bytes")
	if err := b.Put(ctx, Ref{Hash: HashBytes(data)}, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	reqs := f.requestSnapshot()
	var putReq *fakeS3Request
	for i := range reqs {
		if reqs[i].Method == http.MethodPut {
			putReq = &reqs[i]
			break
		}
	}
	if putReq == nil {
		t.Fatal("no PUT request recorded")
	}
	auth := putReq.Headers.Get("Authorization")
	for _, want := range []string{
		"AWS4-HMAC-SHA256 Credential=test-access-key/20261219/us-east-1/s3/aws4_request",
		"SignedHeaders=",
		"x-amz-date",
		"Signature=",
	} {
		if !strings.Contains(auth, want) {
			t.Fatalf("Authorization missing %q: %s", want, auth)
		}
	}
	if signed := signedHeadersFromAuth(auth); !strings.Contains(signed, "x-amz-security-token") || !strings.Contains(signed, "x-amz-content-sha256") {
		t.Fatalf("signed headers = %s", signed)
	}
	if putReq.Headers.Get("X-Amz-Date") != "20261219T010203Z" {
		t.Fatalf("x-amz-date = %q", putReq.Headers.Get("X-Amz-Date"))
	}
	if putReq.Headers.Get("X-Amz-Content-Sha256") != sha256Hex(data) {
		t.Fatalf("x-amz-content-sha256 = %q", putReq.Headers.Get("X-Amz-Content-Sha256"))
	}
	if putReq.Headers.Get("X-Amz-Security-Token") != "session-token-value" {
		t.Fatalf("session token header missing")
	}
	if strings.Contains(putReq.Path, "test-access-key") || strings.Contains(putReq.Path, "test-secret-key") {
		t.Fatalf("credentials leaked into URL path: %s", putReq.Path)
	}

	t.Run("redirects rejected", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()
		var sourceHits atomic.Int32
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sourceHits.Add(1)
			http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
		}))
		defer source.Close()
		cfg := f.objectConfig("")
		cfg.Endpoint = source.URL
		cfg.MaxRetries = 2
		redirectBackend, err := NewS3Backend(*cfg)
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		defer redirectBackend.Close()
		err = redirectBackend.Health(ctx)
		if !errors.Is(err, ErrBackendProtocol) {
			t.Fatalf("redirect health = %v, want ErrBackendProtocol", err)
		}
		if sourceHits.Load() != 1 || targetHits.Load() != 0 {
			t.Fatalf("redirect followed: source=%d target=%d", sourceHits.Load(), targetHits.Load())
		}
		assertNoSecretLeak(t, err, source.URL, target.URL, "test-access-key", "test-secret-key")
	})
}

func signedHeadersFromAuth(auth string) string {
	_, after, ok := strings.Cut(auth, "SignedHeaders=")
	if !ok {
		return ""
	}
	value, _, _ := strings.Cut(after, ",")
	return value
}

type objectRoundTripFunc func(*http.Request) (*http.Response, error)

func (f objectRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fakeTimeoutError struct{}

func (fakeTimeoutError) Error() string   { return "i/o timeout" }
func (fakeTimeoutError) Timeout() bool   { return true }
func (fakeTimeoutError) Temporary() bool { return true }

// TestS3BackendTimeoutAndCancellation 使用注入 transport 与阻塞服务端的显式通道
// 验证超时/网络错误/context 取消的 typed error 与脱敏。
func TestS3BackendTimeoutAndCancellation(t *testing.T) {
	ctx := context.Background()

	t.Run("transport timeout", func(t *testing.T) {
		cfg := ObjectStoreConfig{
			Endpoint:  "https://s3.example.com",
			Bucket:    "media-bucket",
			AccessKey: "ACCESS",
			SecretKey: "SECRET",
			HTTPClient: &http.Client{Transport: objectRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, fakeTimeoutError{}
			})},
		}
		b, err := NewS3Backend(cfg)
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })
		err = b.Health(ctx)
		if !errors.Is(err, ErrBackendTimeout) {
			t.Fatalf("timeout health = %v, want ErrBackendTimeout", err)
		}
		assertNoSecretLeak(t, err, "s3.example.com", "ACCESS", "SECRET")
	})

	t.Run("transport network error redacted", func(t *testing.T) {
		cfg := ObjectStoreConfig{
			Endpoint:  "https://s3.example.com",
			Bucket:    "media-bucket",
			AccessKey: "ACCESS",
			SecretKey: "SECRET",
			HTTPClient: &http.Client{Transport: objectRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New(`dial tcp s3.example.com:443: connection refused authorization=SECRET`)
			})},
		}
		b, err := NewS3Backend(cfg)
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })
		err = b.Health(ctx)
		if !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("network health = %v, want ErrBackendUnavailable", err)
		}
		assertNoSecretLeak(t, err, "s3.example.com", "ACCESS", "SECRET", "authorization")
	})

	t.Run("context cancel during request", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		started := make(chan struct{})
		release := make(chan struct{})
		stored := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseNow()
		f.beforeStorePut = func(string) int {
			close(started)
			<-release
			return 0
		}
		f.afterStorePut = func(string) { close(stored) }
		// 即使配置了重试，取消后的请求也不得再次发起；已到达服务端的 PUT 可能完成，
		// 但返回给调用方必须是 context.Canceled，且完成对象内容保持完整。
		b := newTestS3Backend(t, f, func(c *ObjectStoreConfig) { c.MaxRetries = 2 })
		payload := []byte("cancel me")
		ref := Ref{Hash: HashBytes(payload)}
		reqCtx, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() {
			result <- b.Put(reqCtx, ref, payload)
		}()
		<-started
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled Put = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Put did not stop promptly after context cancel")
		}
		if got := f.requestCount(); got != 1 {
			t.Fatalf("cancelled Put issued %d requests, want 1 (no retry)", got)
		}
		releaseNow()
		select {
		case <-stored:
		case <-time.After(5 * time.Second):
			t.Fatal("fake S3 did not finish accepted upload")
		}
		hash := ref.Hash
		obj, ok := f.rawObject("tenant-a/objects/" + hash[:2] + "/" + hash[2:4] + "/" + hash)
		if !ok || !bytes.Equal(obj.data, payload) {
			t.Fatalf("completed upload = %v data=%q, want intact payload", ok, obj.data)
		}
	})
	t.Run("already cancelled context", func(t *testing.T) {
		f := newFakeS3(t, "media-bucket")
		b := newTestS3Backend(t, f, nil)
		reqCtx, cancel := context.WithCancel(ctx)
		cancel()
		if err := b.Put(reqCtx, Ref{Hash: HashBytes([]byte("x"))}, []byte("x")); !errors.Is(err, context.Canceled) {
			t.Fatalf("Put cancelled = %v", err)
		}
		if _, err := b.List(reqCtx, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("List cancelled = %v", err)
		}
		if err := b.Health(reqCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Health cancelled = %v", err)
		}
		if f.requestCount() != 0 {
			t.Fatalf("cancelled requests hit server: %d", f.requestCount())
		}
	})
}

// TestS3BackendInvalidListAndErrorClassification 覆盖不可解析响应/无效列表。
func TestS3BackendInvalidListAndErrorClassification(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=test-access-key/") {
			_, _ = io.WriteString(w, "<not-list")
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer server.Close()
	b, err := NewS3Backend(ObjectStoreConfig{
		Endpoint:  server.URL,
		Bucket:    "bucket",
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}
	defer b.Close()
	if _, err := b.List(context.Background(), ""); !errors.Is(err, ErrBackendProtocol) {
		t.Fatalf("invalid list = %v, want ErrBackendProtocol", err)
	}
}

// TestS3BackendEncryptedMirrorCompatibility 验证 S3Backend 作为现有
// media.Backend 镜像时兼容 FileStore AES-GCM 密文：密文按 ref.Hash 原样存取，
// 本地文件丢失后由镜像恢复并解密；明文对象仍严格校验内容哈希。
func TestS3BackendEncryptedMirrorCompatibility(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "mirror-bucket")
	cfg := f.objectConfig("mirror")
	cfg.MaxBytes = 1 << 20
	backend, err := NewS3Backend(*cfg)
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}
	defer func() { _ = backend.Close() }()

	key := bytes.Repeat([]byte{0x42}, 32)
	dir := t.TempDir()
	store, err := Open(Config{Dir: dir, MaxBytes: 1 << 20, EncryptKey: key, ObjectStore: backend})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	data := []byte("encrypted mirror media payload")
	ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "mirror.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	objectKey := "mirror/objects/" + ref.Hash[:2] + "/" + ref.Hash[2:4] + "/" + ref.Hash
	raw, ok := f.rawObject(objectKey)
	if !ok {
		t.Fatal("encrypted mirror object missing")
	}
	if !bytes.HasPrefix(raw.data, encryptMagic) {
		t.Fatal("mirror object is not AES-GCM ciphertext")
	}
	if bytes.Contains(raw.data, data) {
		t.Fatal("plaintext leaked into encrypted mirror object")
	}
	mirrored, err := backend.Get(ctx, ref)
	if err != nil || !bytes.Equal(mirrored, raw.data) {
		t.Fatalf("mirror Get = %d bytes, %v; want ciphertext", len(mirrored), err)
	}

	localPath := filepath.Join(dir, ref.Hash[:2], ref.Hash[2:4], ref.Hash)
	if err := os.Remove(localPath); err != nil {
		t.Fatalf("remove local object: %v", err)
	}
	got, err := store.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get after local loss = %q, %v", got, err)
	}
	if restored, err := os.ReadFile(localPath); err != nil || !bytes.Equal(restored, raw.data) {
		t.Fatalf("local ciphertext not restored from mirror: %d bytes, %v", len(restored), err)
	}
}
