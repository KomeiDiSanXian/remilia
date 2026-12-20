package wasm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type httpDoerFunc func(*http.Request) (*http.Response, error)

func (f httpDoerFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func TestHTTPCapabilityPolicyAllowlistLimitsAndSecretRedaction(t *testing.T) {
	const secret = "s3cr3t-value-123"
	var allowedHits atomic.Int32
	var redirectTargetHits atomic.Int32
	var seenAuth atomic.Value

	var pathHitsMu sync.Mutex
	pathHits := make(map[string]int)
	hitCount := func(path string) int {
		pathHitsMu.Lock()
		defer pathHitsMu.Unlock()
		return pathHits[path]
	}
	var redirectTarget *httptest.Server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathHitsMu.Lock()
		pathHits[r.URL.Path]++
		pathHitsMu.Unlock()
		switch r.URL.Path {
		case "/ok":
			allowedHits.Add(1)
			seenAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("X-Echo-Secret", secret)
			w.Header().Set("X-Plain", "pong")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok "+secret)
		case "/big":
			allowedHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, strings.Repeat("x", 256))
		case "/redirect":
			allowedHits.Add(1)
			http.Redirect(w, r, redirectTarget.URL+"/target", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	redirectTarget = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		_, _ = io.WriteString(w, "target")
	}))
	t.Cleanup(redirectTarget.Close)

	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	host := parsed.Host
	secretAuth := `,"auth":{"secret":"api_key"}`
	allowedReq := fmt.Sprintf(`{"method":%q,"url":%q,"headers":{"X-Test":"ok"}%s}`, "GET", server.URL+"/ok", secretAuth)
	calls := []hostCallSpec{
		{Function: HostHTTP, Request: allowedReq},
		{Function: HostHTTP, Request: `{"method":"GET","url":"http://example.invalid/x"}`},
		{Function: HostHTTP, Request: fmt.Sprintf(`{"method":"GET","url":%q}`, "https://"+host+"/ok")},
		{Function: HostHTTP, Request: fmt.Sprintf(`{"method":"POST","url":%q}`, server.URL+"/ok")},
		{Function: HostHTTP, Request: fmt.Sprintf(`{"method":"GET","url":%q,"headers":{"X-Other":"1"}}`, server.URL+"/ok")},
		{Function: HostHTTP, Request: fmt.Sprintf(`{"method":"GET","url":%q,"body":"0123456789abcdefX"}`, server.URL+"/ok")},
		{Function: HostHTTP, Request: fmt.Sprintf(`{"method":"GET","url":%q,"auth":{"secret":"missing"}}`, server.URL+"/ok")},
		{Function: HostHTTP, Request: fmt.Sprintf(`{"method":"GET","url":%q}`, server.URL+"/big")},
		{Function: HostHTTP, Request: fmt.Sprintf(`{"method":"GET","url":%q}`, server.URL+"/redirect")},
	}
	path, layouts := writeHostCallFixture(t, fixtureOptions{}, calls...)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var audits []plugin.AuditRecord
	p, err := New(context.Background(), path, manifestWithCapabilities("http-plugin", plugin.ScopeAccount, plugin.CapabilityHTTP), Options{
		Logger: logger,
		Audit:  func(rec plugin.AuditRecord) { audits = append(audits, rec) },
		HTTPPolicy: HTTPPolicy{
			AllowedHosts:         []string{host},
			AllowedSchemes:       []string{"http"},
			AllowedMethods:       []string{"GET"},
			AllowedHeaders:       []string{"X-Test"},
			MaxRequestBytes:      16,
			MaxResponseBytes:     128,
			Timeout:              200 * time.Millisecond,
			Secrets:              map[string]string{"api_key": secret},
			AllowPrivateNetworks: true,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	okOut := readHostCallOutcome(t, p, layouts[0])
	okResult := requireOutcomeOK(t, okOut)
	if okResult["status"] != float64(http.StatusOK) {
		t.Fatalf("http status = %v", okResult["status"])
	}
	if body, _ := okResult["body"].(string); body != "ok [REDACTED]" {
		t.Fatalf("http body = %q, want redacted secret", body)
	}
	headers, _ := okResult["headers"].(map[string]any)
	if headers["X-Echo-Secret"] != "[REDACTED]" || headers["X-Plain"] != "pong" {
		t.Fatalf("http response headers = %+v", headers)
	}
	if got, _ := seenAuth.Load().(string); got != "Bearer "+secret {
		t.Fatalf("server saw Authorization = %q, want injected secret", got)
	}
	if got := pathHits["/ok"]; got != 1 {
		t.Fatalf("allowed /ok server hits = %d, want 1", got)
	}
	if bytes.Contains(okOut.Raw, []byte(secret)) {
		t.Fatalf("guest host response leaked secret: %s", okOut.Raw)
	}
	if strings.Contains(logs.String(), secret) {
		t.Fatalf("logs leaked secret: %s", logs.String())
	}

	denied := []struct {
		index int
		name  string
	}{
		{1, "host"},
		{2, "scheme"},
		{3, "method"},
		{4, "header"},
		{6, "secret ref"},
	}
	for _, tc := range denied {
		out := readHostCallOutcome(t, p, layouts[tc.index])
		herr := requireOutcomeError(t, out, HostStatusDenied, HostErrDenied)
		if strings.Contains(herr.Message, secret) || strings.Contains(string(out.Raw), secret) {
			t.Fatalf("%s denial leaked secret: %s", tc.name, out.Raw)
		}
	}
	if hitCount("/ok") != 1 || hitCount("/big") != 1 || hitCount("/redirect") != 1 {
		t.Fatalf("denied policy checks reached server: pathHits=%v", pathHits)
	}
	limitOut := readHostCallOutcome(t, p, layouts[5])
	requireOutcomeError(t, limitOut, HostStatusLimit, HostErrLimitExceeded)
	if !errors.Is(newHostErrorForTest(t, limitOut), ErrLimitExceeded) {
		t.Fatalf("limit host error should unwrap to ErrLimitExceeded: %+v", limitOut.Error)
	}

	bigOut := readHostCallOutcome(t, p, layouts[7])
	requireOutcomeError(t, bigOut, HostStatusLimit, HostErrLimitExceeded)
	redirectOut := readHostCallOutcome(t, p, layouts[8])
	redirectResult := requireOutcomeOK(t, redirectOut)
	if redirectResult["status"] != float64(http.StatusFound) {
		t.Fatalf("redirect status = %v, want 302", redirectResult["status"])
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("redirect target was followed: hits=%d", redirectTargetHits.Load())
	}
	stats := p.Stats()
	if stats.HTTPRequests != 3 {
		t.Fatalf("http request metric = %d, want 3 (ok, big, redirect)", stats.HTTPRequests)
	}
	if stats.HTTPDenied < 5 || stats.LimitBreaches == 0 {
		t.Fatalf("http stats = %+v", stats)
	}
	deniedAudits := 0
	for _, rec := range audits {
		if rec.Action == "wasm.host.denied" {
			deniedAudits++
		}
		if strings.Contains(rec.Content, secret) {
			t.Fatalf("audit leaked secret: %+v", rec)
		}
	}
	if deniedAudits < 5 {
		t.Fatalf("denied audit records = %d, want >= 5", deniedAudits)
	}
	if strings.Contains(logs.String(), secret) {
		t.Fatalf("logs leaked secret: %s", logs.String())
	}
}

func newHostErrorForTest(t *testing.T, out hostCallOutcome) error {
	t.Helper()
	if out.Error == nil {
		t.Fatal("missing host error")
	}
	return out.Error
}

func TestHTTPCapabilityTimeoutIsTyped(t *testing.T) {
	var deadlineSeen atomic.Bool
	client := httpDoerFunc(func(req *http.Request) (*http.Response, error) {
		if _, ok := req.Context().Deadline(); ok {
			deadlineSeen.Store(true)
		}
		return nil, context.DeadlineExceeded
	})
	path, layouts := writeHostCallFixture(t, fixtureOptions{}, hostCallSpec{
		Function: HostHTTP,
		Request:  `{"method":"GET","url":"https://example.com/ok","timeout_ms":50}`,
	})
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p, err := New(context.Background(), path, manifestWithCapabilities("http-timeout", plugin.ScopeAccount, plugin.CapabilityHTTP), Options{
		Logger:     logger,
		HTTPClient: client,
		HTTPPolicy: HTTPPolicy{
			AllowedHosts:   []string{"example.com"},
			AllowedSchemes: []string{"https"},
			AllowedMethods: []string{"GET"},
			Timeout:        5 * time.Second,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	requireOutcomeError(t, readHostCallOutcome(t, p, layouts[0]), HostStatusTimeout, HostErrTimeout)
	if !deadlineSeen.Load() {
		t.Fatal("http request context had no deadline")
	}
	if p.Stats().Timeouts == 0 || !strings.Contains(logs.String(), "timed out") {
		t.Fatalf("timeout metric/log missing: stats=%+v logs=%s", p.Stats(), logs.String())
	}
}
