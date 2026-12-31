package onebot

// #902 安全回归：反向 WS Origin 默认拒绝跨源浏览器握手、白名单/同源/无
// Origin token 客户端放行；入站 HTTP 超时/body 上限/签名前置拒绝。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/inboundhttp"
)

func newOneBotSecurityAdapter(t *testing.T, cfg Config) *Adapter {
	t.Helper()
	cfg.Account = identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"}
	if cfg.Mode == "" {
		cfg.Mode = "reverse"
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:0"
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := a.Connect(t.Context()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = a.Close(closeCtx)
	})
	return a
}

func dialOneBotWS(t *testing.T, addr, origin, token string, queryToken bool) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	url := "ws://" + addr + "/"
	if token != "" {
		if queryToken {
			url += "?access_token=" + token
		} else {
			header.Set("Authorization", "Bearer "+token)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, resp, err := (&websocket.Dialer{HandshakeTimeout: 2 * time.Second}).DialContext(ctx, url, header)
	if conn != nil {
		t.Cleanup(func() { _ = conn.Close() })
	}
	if resp != nil && resp.Body != nil {
		t.Cleanup(func() { _ = resp.Body.Close() })
	}
	return conn, resp, err
}

func TestOneBotOriginPolicyHostEdges902(t *testing.T) {
	policy, err := newOriginPolicy([]string{"https://ops.example.com"})
	if err != nil {
		t.Fatalf("newOriginPolicy: %v", err)
	}
	cases := []struct {
		name   string
		host   string
		origin string
		want   bool
	}{
		{"same-http-host", "127.0.0.1:8080", "http://127.0.0.1:8080", true},
		{"same-http-default-port-implicit-host", "example.com", "http://example.com", true},
		{"same-https-implicit-host-proxy", "example.com", "https://example.com", true},
		{"same-https-explicit-default-port", "example.com:443", "https://example.com", true},
		{"same-host-case", "Example.COM:8080", "http://example.com:8080", true},
		{"same-ipv6-loopback", "[::1]:8080", "http://[::1]:8080", true},
		{"same-ipv6-default-port", "[::1]:80", "http://[::1]", true},
		{"cross-origin-host", "example.com", "http://evil.example", false},
		{"cross-origin-port", "example.com:8080", "http://example.com:9090", false},
		{"cross-origin-ipv6", "[::1]:8080", "http://[::1]:9090", false},
		{"allowlisted", "127.0.0.1:8080", "https://ops.example.com", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/", nil)
			req.Host = tc.host
			req.Header.Set("Origin", tc.origin)
			if got := policy.allow(req); got != tc.want {
				t.Fatalf("allow(host=%q origin=%q) = %v, want %v", tc.host, tc.origin, got, tc.want)
			}
		})
	}
}

func TestOneBotReverseWSOriginPolicy902(t *testing.T) {
	const token = "onebot-token-902"
	addr := func(a *Adapter) string { return a.Addr() }

	t.Run("foreign-origin-rejected-by-default", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{AccessToken: token})
		conn, resp, err := dialOneBotWS(t, addr(a), "http://evil.example", token, false)
		if err == nil || conn != nil {
			t.Fatal("foreign Origin WS handshake succeeded, want rejected by default")
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			code := 0
			if resp != nil {
				code = resp.StatusCode
			}
			t.Fatalf("foreign Origin status = %d, want 403 (err=%v)", code, err)
		}
	})

	t.Run("foreign-origin-does-not-bypass-with-query-token", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{AccessToken: token})
		conn, resp, err := dialOneBotWS(t, addr(a), "https://evil.example", token, true)
		if err == nil || conn != nil {
			t.Fatal("foreign Origin with query token succeeded, want rejected")
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			code := 0
			if resp != nil {
				code = resp.StatusCode
			}
			t.Fatalf("foreign Origin query-token status = %d, want 403 (err=%v)", code, err)
		}
	})

	t.Run("invalid-origin-header-rejected", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{})
		for _, origin := range []string{"null", "not-an-origin", "ftp://host.example"} {
			conn, _, err := dialOneBotWS(t, addr(a), origin, "", false)
			if err == nil || conn != nil {
				t.Fatalf("origin %q handshake succeeded, want rejected", origin)
			}
		}
	})

	t.Run("no-origin-token-client-allowed", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{AccessToken: token})
		conn, _, err := dialOneBotWS(t, addr(a), "", token, false)
		if err != nil || conn == nil {
			t.Fatalf("non-browser token client failed: %v", err)
		}
	})

	t.Run("no-origin-query-token-client-allowed", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{AccessToken: token})
		conn, _, err := dialOneBotWS(t, addr(a), "", token, true)
		if err != nil || conn == nil {
			t.Fatalf("non-browser query-token client failed: %v", err)
		}
	})

	t.Run("missing-token-rejected-before-upgrade", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{AccessToken: token})
		conn, resp, err := dialOneBotWS(t, addr(a), "", "", false)
		if err == nil || conn != nil {
			t.Fatal("missing token handshake succeeded")
		}
		if resp == nil || resp.StatusCode != http.StatusUnauthorized {
			code := 0
			if resp != nil {
				code = resp.StatusCode
			}
			t.Fatalf("missing token status = %d, want 401", code)
		}
	})

	t.Run("same-origin-allowed", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{})
		origin := "http://" + addr(a)
		conn, _, err := dialOneBotWS(t, addr(a), origin, "", false)
		if err != nil || conn == nil {
			t.Fatalf("same-origin handshake failed: origin=%q err=%v", origin, err)
		}
	})

	t.Run("allowlisted-origin-allowed", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{
			AllowedOrigins: []string{"https://allowed.example", "http://localhost:3000"},
		})
		for _, origin := range []string{"https://allowed.example", "http://localhost:3000"} {
			conn, _, err := dialOneBotWS(t, addr(a), origin, "", false)
			if err != nil || conn == nil {
				t.Fatalf("allowlisted origin %q failed: %v", origin, err)
			}
		}
	})

	t.Run("allowlisted-other-foreign-origin-rejected", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{AllowedOrigins: []string{"https://allowed.example"}})
		conn, _, err := dialOneBotWS(t, addr(a), "https://evil.example", "", false)
		if err == nil || conn != nil {
			t.Fatal("non-allowlisted origin succeeded")
		}
	})

	t.Run("invalid-allowed-origin-config-rejected", func(t *testing.T) {
		for _, entry := range []string{"", "ftp://allowed.example", "https://allowed.example/path", "https://user:pass@allowed.example"} {
			cfg := Config{
				Account:        identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "10001"},
				AllowedOrigins: []string{entry},
			}
			if _, err := New(cfg); err == nil {
				t.Fatalf("AllowedOrigins entry %q accepted, want error", entry)
			}
		}
	})
}

type onebotTrapBody struct {
	read atomic.Bool
}

func (b *onebotTrapBody) Read([]byte) (int, error) {
	b.read.Store(true)
	return 0, errors.New("body must not be read")
}

func (b *onebotTrapBody) Close() error { return nil }

func TestOneBotHTTPServerHardening902(t *testing.T) {
	t.Run("reverse-server-timeouts-configured", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{
			ReadHeaderTimeout: 75 * time.Millisecond,
			ReadTimeout:       85 * time.Millisecond,
			IdleTimeout:       95 * time.Millisecond,
		})
		a.mu.Lock()
		srv := a.server
		a.mu.Unlock()
		if srv == nil {
			t.Fatal("reverse server not recorded")
		}
		if srv.ReadHeaderTimeout != 75*time.Millisecond || srv.ReadTimeout != 85*time.Millisecond ||
			srv.IdleTimeout != 95*time.Millisecond || srv.MaxHeaderBytes != inboundhttp.DefaultMaxHeaderBytes {
			t.Fatalf("server timeouts = header=%v read=%v idle=%v maxHeader=%d", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout, srv.MaxHeaderBytes)
		}
	})

	t.Run("http-post-defaults-and-custom-timeouts", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{
			Mode:       "http_post",
			APIURL:     "http://127.0.0.1:1",
			ListenAddr: "127.0.0.1:0",
		})
		if a.cfg.ReadHeaderTimeout != inboundhttp.DefaultReadHeaderTimeout ||
			a.cfg.ReadTimeout != inboundhttp.DefaultReadTimeout ||
			a.cfg.IdleTimeout != inboundhttp.DefaultIdleTimeout {
			t.Fatalf("default timeouts = header=%v read=%v idle=%v", a.cfg.ReadHeaderTimeout, a.cfg.ReadTimeout, a.cfg.IdleTimeout)
		}
		if _, err := New(Config{
			Account:     identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "1"},
			Mode:        "http_post",
			ListenAddr:  "127.0.0.1:0",
			APIURL:      "http://127.0.0.1:1",
			ReadTimeout: -time.Second,
		}); err == nil {
			t.Fatal("negative ReadTimeout accepted")
		}
	})

	t.Run("invalid-signature-rejected-before-body-read", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{Mode: "http_post", APIURL: "http://127.0.0.1:1", Secret: "s3cret"})
		for _, header := range []string{"", "sha1=deadbeef", "sha256=" + strings.Repeat("0", 40)} {
			body := &onebotTrapBody{}
			req := httptest.NewRequest(http.MethodPost, "/", body)
			req.ContentLength = 1
			if header != "" {
				req.Header.Set("X-Signature", header)
			}
			rec := httptest.NewRecorder()
			a.handleHTTPPost(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("signature %q status = %d, want 401", header, rec.Code)
			}
			if body.read.Load() {
				t.Fatalf("signature %q request body was read before rejection", header)
			}
		}
	})

	t.Run("oversized-content-length-rejected-before-body-read", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{Mode: "http_post", APIURL: "http://127.0.0.1:1"})
		body := &onebotTrapBody{}
		req := httptest.NewRequest(http.MethodPost, "/", body)
		req.ContentLength = maxHTTPPostBody + 1
		rec := httptest.NewRecorder()
		a.handleHTTPPost(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized status = %d, want 413", rec.Code)
		}
		if body.read.Load() {
			t.Fatal("oversized request body was read despite Content-Length precheck")
		}
	})

	t.Run("oversized-chunked-body-rejected", func(t *testing.T) {
		a := newOneBotSecurityAdapter(t, Config{Mode: "http_post", APIURL: "http://127.0.0.1:1"})
		req := httptest.NewRequest(http.MethodPost, "/", io.LimitReader(zeroReader{}, maxHTTPPostBody+1))
		req.ContentLength = -1
		rec := httptest.NewRecorder()
		a.handleHTTPPost(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized chunked status = %d, want 413", rec.Code)
		}
	})
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}
