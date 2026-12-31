package webhook

// #902 安全回归：webhook 在读取请求体之前拒绝缺失/畸形/过期签名与超限
// Content-Length；请求体读取受 ReadTimeout/body deadline 与 MaxBodyBytes
// 约束；HTTP 服务器设置 ReadHeaderTimeout/ReadTimeout/IdleTimeout。

import (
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

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
)

type webhookTrapBody struct {
	read atomic.Bool
}

func (b *webhookTrapBody) Read([]byte) (int, error) {
	b.read.Store(true)
	return 0, fmt.Errorf("body must not be read")
}

func (b *webhookTrapBody) Close() error { return nil }

func TestWebhookRejectsInvalidSignatureBeforeBodyRead902(t *testing.T) {
	src := newInMemoryTestSource(t, baseConfig())
	now := webhookNow()
	ts := strconv.FormatInt(now.Unix(), 10)
	validSig := "sha256=" + strings.Repeat("0", 64)

	cases := []struct {
		name      string
		timestamp string
		signature string
		want      string
	}{
		{"missing-signature", ts, "", "invalid signature"},
		{"malformed-signature", ts, "sha256=deadbeef", "invalid signature"},
		{"wrong-prefix-signature", ts, "md5=" + strings.Repeat("0", 64), "invalid signature"},
		{"missing-timestamp", "", validSig, "timestamp outside replay window"},
		{"malformed-timestamp", "not-a-number", validSig, "timestamp outside replay window"},
		{"stale-timestamp", strconv.FormatInt(now.Add(-src.cfg.ReplayWindow-time.Second).Unix(), 10), validSig, "timestamp outside replay window"},
		{"future-timestamp", strconv.FormatInt(now.Add(src.cfg.ReplayWindow+time.Second).Unix(), 10), validSig, "timestamp outside replay window"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := &webhookTrapBody{}
			req := httptest.NewRequest(http.MethodPost, "/", body)
			req.ContentLength = 32
			req.Header.Set("Content-Type", "application/json")
			if tc.timestamp != "" {
				req.Header.Set(egress.HeaderTimestamp, tc.timestamp)
			}
			if tc.signature != "" {
				req.Header.Set(egress.HeaderSignature, tc.signature)
			}
			rec := httptest.NewRecorder()
			src.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d body=%q, want 401", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("body = %q, want %q", rec.Body.String(), tc.want)
			}
			if body.read.Load() {
				t.Fatal("request body was read despite pre-body signature/timestamp rejection")
			}
		})
	}
	stats := src.Status()
	if stats.Accepted != 0 || int(stats.Rejected) != len(cases) {
		t.Fatalf("stats after pre-body rejects = %+v", stats)
	}
}

func TestWebhookOversizedContentLengthRejectedBeforeBodyRead902(t *testing.T) {
	src := newInMemoryTestSource(t, baseConfig())
	body := &webhookTrapBody{}
	req := httptest.NewRequest(http.MethodPost, "/", body)
	req.ContentLength = src.cfg.MaxBodyBytes + 1
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(egress.HeaderTimestamp, strconv.FormatInt(webhookNow().Unix(), 10))
	req.Header.Set(egress.HeaderSignature, "sha256="+strings.Repeat("0", 64))
	rec := httptest.NewRecorder()
	src.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d body=%q, want 413", rec.Code, rec.Body.String())
	}
	if body.read.Load() {
		t.Fatal("oversized request body was read despite Content-Length precheck")
	}
}

func TestWebhookServerTimeoutConfig902(t *testing.T) {
	cfg := baseConfig()
	cfg.ReadTimeout = 85 * time.Millisecond
	cfg.IdleTimeout = 95 * time.Millisecond
	src := newTestSource(t, cfg)
	src.mu.Lock()
	srv := src.server
	src.mu.Unlock()
	if srv == nil {
		t.Fatal("webhook server not recorded")
	}
	if srv.ReadHeaderTimeout != DefaultReadHeaderTimeout ||
		srv.ReadTimeout != 85*time.Millisecond ||
		srv.IdleTimeout != 95*time.Millisecond ||
		srv.MaxHeaderBytes != inboundhttp.DefaultMaxHeaderBytes {
		t.Fatalf("server timeouts = header=%v read=%v idle=%v maxHeader=%d",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout, srv.MaxHeaderBytes)
	}

	defaults := baseConfig()
	defaults.ReadTimeout = 0
	defaults.IdleTimeout = 0
	normalized := defaults.normalize()
	if normalized.ReadTimeout != DefaultReadTimeout || normalized.IdleTimeout != DefaultIdleTimeout {
		t.Fatalf("normalized timeouts = read=%v idle=%v, want defaults", normalized.ReadTimeout, normalized.IdleTimeout)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
	}{
		{"read-timeout-negative", func(c *Config) { c.ReadTimeout = -time.Second }},
		{"idle-timeout-negative", func(c *Config) { c.IdleTimeout = -time.Second }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); !errorsIsInvalidConfig(err) {
				t.Fatalf("Validate = %v, want ErrInvalidConfig", err)
			}
			if _, err := New(cfg); !errorsIsInvalidConfig(err) {
				t.Fatalf("New = %v, want ErrInvalidConfig", err)
			}
		})
	}
}

func errorsIsInvalidConfig(err error) bool {
	return errors.Is(err, connector.ErrInvalidConfig)
}

func TestWebhookSlowBodyBoundedByReadTimeout902(t *testing.T) {
	cfg := baseConfig()
	cfg.ReadTimeout = 80 * time.Millisecond
	cfg.IdleTimeout = 200 * time.Millisecond
	src := newTestSource(t, cfg)
	addr := src.Addr()
	path := src.cfg.Path
	if path == "" {
		path = "/"
	}

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial webhook server: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ts := strconv.FormatInt(webhookNow().Unix(), 10)
	// 使用合法格式的签名与新鲜时间戳通过前置检查，请求体仅发送一个字节后停滞，
	// 必须由 ReadTimeout/请求体 deadline 终止（无 time.Sleep 或无界等待）。
	request := fmt.Sprintf(
		"POST %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nContent-Type: application/json\r\n%s: %s\r\n%s: %s\r\nContent-Length: 128\r\n\r\n{",
		path, addr, egress.HeaderTimestamp, ts, egress.HeaderSignature, "sha256="+strings.Repeat("0", 64),
	)
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("write partial slow request: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, readErr := io.ReadAll(conn)
		done <- readErr
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("slow-body webhook request was not bounded by ReadTimeout/body deadline")
	}
}
