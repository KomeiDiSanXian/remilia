package httpguard

// #529：共享出站 HTTP 重定向策略纯函数测试。

import (
	"net/http"
	"net/url"
	"testing"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestSameOriginDefaultPortsHostCaseIPv6AndDowngrade(t *testing.T) {
	allowed := []struct {
		name string
		a, b string
	}{
		{"same", "https://example.com/a", "https://example.com/b"},
		{"default-port-explicit", "https://example.com/a", "https://example.com:443/b"},
		{"explicit-default-port", "https://example.com:443/a", "https://example.com/b"},
		{"http-default-port", "http://example.com/a", "http://example.com:80/b"},
		{"host-case", "https://Example.COM/a", "https://example.com/b"},
		{"loopback-ipv6", "http://[::1]:8080/a", "http://[::1]:8080/b"},
	}
	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			if !SameOrigin(mustURL(t, tc.a), mustURL(t, tc.b)) {
				t.Fatalf("SameOrigin(%q, %q) = false, want true", tc.a, tc.b)
			}
		})
	}
	rejected := []struct {
		name string
		a, b string
	}{
		{"scheme", "https://example.com/a", "http://example.com/a"},
		{"host", "https://example.com/a", "https://evil.example.com/a"},
		{"port", "https://example.com/a", "https://example.com:8443/a"},
		{"ipv6-port", "http://[::1]:8080/a", "http://[::1]:9090/a"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if SameOrigin(mustURL(t, tc.a), mustURL(t, tc.b)) {
				t.Fatalf("SameOrigin(%q, %q) = true, want false", tc.a, tc.b)
			}
		})
	}
	if SameOrigin(nil, mustURL(t, "https://example.com")) || SameOrigin(mustURL(t, "https://example.com"), nil) {
		t.Fatal("SameOrigin(nil) = true")
	}
	if !IsHTTPSDowngrade(mustURL(t, "https://example.com"), mustURL(t, "http://example.com")) {
		t.Fatal("https->http not detected as downgrade")
	}
	if IsHTTPSDowngrade(mustURL(t, "https://example.com"), mustURL(t, "https://example.com")) {
		t.Fatal("same-scheme detected as downgrade")
	}
}

func TestLoopbackHostAndClearHeaders(t *testing.T) {
	for _, host := range []string{"localhost", "LOCALHOST", "127.0.0.1", "127.0.0.2", "::1"} {
		if !IsLoopbackHost(host) {
			t.Fatalf("IsLoopbackHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"", "example.com", "localhost.example.com", "10.0.0.1", "192.0.2.1"} {
		if IsLoopbackHost(host) {
			t.Fatalf("IsLoopbackHost(%q) = true, want false", host)
		}
	}
	req := &http.Request{Header: http.Header{
		"Authorization": {"Bearer secret"},
		"X-Api-Key":     {"secret-key"},
		"Accept":        {"application/json"},
	}}
	ClearRequestHeaders(req)
	if len(req.Header) != 0 {
		t.Fatalf("headers after ClearRequestHeaders = %v, want empty", req.Header)
	}
	ClearRequestHeaders(nil)
	ClearRequestHeaders(&http.Request{})
}
