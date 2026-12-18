package control

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestPProfRejectsMalformedBearerHeaders 覆盖 #401：pprof 认证必须使用
// Bearer 方案，裸 token/错误 scheme/空 token 均返回 401。
func TestPProfRejectsMalformedBearerHeaders(t *testing.T) {
	_, base := startPProf(t, PProfConfig{Addr: "127.0.0.1:0", Token: "secret"})
	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"raw token without scheme", "secret", http.StatusUnauthorized},
		{"basic scheme", "Basic secret", http.StatusUnauthorized},
		{"wrong token", "Bearer nope", http.StatusUnauthorized},
		{"valid bearer", "Bearer secret", http.StatusOK},
		{"case-insensitive scheme", "bEaReR secret", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, base+"/debug/pprof/", nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.want == http.StatusOK {
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatalf("read pprof body: %v", err)
				}
				if !strings.Contains(string(body), "goroutine") {
					t.Fatalf("pprof index body missing goroutine: %q", string(body))
				}
			}
		})
	}
}

// TestPProfLoopbackValidationEdges 覆盖 #401：IPv6 回环与 localhost 允许无
// token pprof，非回环/空 host 一律拒绝；Stop 幂等。
func TestPProfLoopbackValidationEdges(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8091", "127.0.0.2:8091", "localhost:8091", "[::1]:8091"} {
		if _, err := NewPProf(PProfConfig{Addr: addr}); err != nil {
			t.Fatalf("NewPProf loopback %q failed: %v", addr, err)
		}
	}
	for _, addr := range []string{":8091", "0.0.0.0:8091", "192.0.2.10:8091", "example.com:8091"} {
		if _, err := NewPProf(PProfConfig{Addr: addr}); err == nil {
			t.Fatalf("NewPProf non-loopback %q without token succeeded", addr)
		}
		if _, err := NewPProf(PProfConfig{Addr: addr, Token: "tok"}); err != nil {
			t.Fatalf("NewPProf token-protected %q failed: %v", addr, err)
		}
	}

	s, err := NewPProf(PProfConfig{Addr: "127.0.0.1:0", Token: "tok"})
	if err != nil {
		t.Fatalf("NewPProf: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := s.Start(); err == nil {
		t.Fatal("second Start should fail while already started")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}
