package poll

// #529：poll 连接器默认客户端的重定向/秘密头策略回归测试。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	pollRedirectSecret = "poll-secret-SENTINEL-529"
	pollRedirectAPIKey = "poll-api-key-SENTINEL-529"
	pollLocationSecret = "poll-location-secret-529"
)

func pollVia(t *testing.T, raw string) []*http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatalf("new via request %q: %v", raw, err)
	}
	return []*http.Request{req}
}

func pollRedirectReq(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatalf("new redirect request %q: %v", raw, err)
	}
	req.Header.Set("Authorization", "Bearer "+pollRedirectSecret)
	req.Header.Set("X-Api-Key", pollRedirectAPIKey)
	req.Header.Set("Accept", "application/rss+xml")
	return req
}

func TestPollDefaultRedirectPolicyMatrix(t *testing.T) {
	client := newDefaultClient()
	if client.CheckRedirect == nil {
		t.Fatal("default poll client must enforce a redirect policy")
	}
	if client.Timeout != 0 {
		// 请求超时由 Config.Timeout 的 context 控制；这里只确认不是 http.DefaultClient。
		t.Logf("unexpected default client timeout: %s", client.Timeout)
	}
	allowed := []struct {
		name string
		from string
		to   string
	}{
		{"same-origin-https", "https://example.com/feed", "https://example.com/next"},
		{"implicit-to-explicit-default-port", "https://example.com/feed", "https://example.com:443/next"},
		{"explicit-to-implicit-default-port", "https://example.com:443/feed", "https://example.com/next"},
		{"loopback-http-same-origin", "http://127.0.0.1:8080/feed", "http://127.0.0.1:8080/next"},
		{"loopback-ipv6-same-origin", "http://[::1]:8080/feed", "http://[::1]:8080/next"},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			req := pollRedirectReq(t, tc.to)
			if err := client.CheckRedirect(req, pollVia(t, tc.from)); err != nil {
				t.Fatalf("CheckRedirect(%s -> %s) = %v, want nil", tc.from, tc.to, err)
			}
			if got := req.Header.Get("Authorization"); got != "Bearer "+pollRedirectSecret {
				t.Fatalf("same-origin Authorization = %q, want preserved", got)
			}
			if got := req.Header.Get("X-Api-Key"); got != pollRedirectAPIKey {
				t.Fatalf("same-origin X-Api-Key = %q, want preserved", got)
			}
		})
	}
	rejected := []struct {
		name string
		from string
		to   string
	}{
		{"https-to-http-downgrade", "https://example.com/feed", "http://example.com/feed"},
		{"https-to-http-downgrade-same-port", "https://example.com:8080/feed", "http://example.com:8080/feed"},
		{"cross-host", "https://example.com/feed", "https://evil.example.com/feed"},
		{"cross-subdomain", "https://example.com/feed", "https://sub.example.com/feed"},
		{"cross-port", "https://example.com/feed", "https://example.com:8443/feed"},
		{"loopback-ipv6-cross-port", "http://[::1]:8080/feed", "http://[::1]:9090/feed"},
		{"unsupported-ftp", "https://example.com/feed", "ftp://example.com/feed"},
		{"unsupported-file", "https://example.com/feed", "file:///etc/passwd"},
		{"url-userinfo", "https://example.com/feed", "https://user:pass@example.com/feed"},
		{"non-loopback-http", "http://127.0.0.1:8080/feed", "http://example.com/feed"},
		{"location-query-secret", "https://example.com/feed", "https://evil.example.com/feed?token=" + pollLocationSecret},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			req := pollRedirectReq(t, tc.to)
			err := client.CheckRedirect(req, pollVia(t, tc.from))
			if err == nil {
				t.Fatalf("CheckRedirect(%s -> %s) = nil, want rejection", tc.from, tc.to)
			}
			for _, secret := range []string{pollRedirectSecret, pollRedirectAPIKey, pollLocationSecret} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("redirect error leaked %q: %v", secret, err)
				}
			}
			if len(req.Header) != 0 {
				t.Fatalf("rejected redirect retained headers: %v", req.Header)
			}
		})
	}
	t.Run("non-loopback-http-without-via", func(t *testing.T) {
		req := pollRedirectReq(t, "http://example.com/feed")
		if err := client.CheckRedirect(req, nil); err == nil {
			t.Fatal("non-loopback plain HTTP redirect allowed")
		}
		if len(req.Header) != 0 {
			t.Fatalf("rejected redirect retained headers: %v", req.Header)
		}
	})
	t.Run("too-many-redirects", func(t *testing.T) {
		via := make([]*http.Request, 0, 10)
		for range 10 {
			via = append(via, pollRedirectReq(t, "https://example.com/step"))
		}
		req := pollRedirectReq(t, "https://example.com/next")
		err := client.CheckRedirect(req, via)
		if err == nil || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("10 prior hops error = %v, want too many redirects", err)
		}
		if len(req.Header) != 0 {
			t.Fatalf("too-many redirect retained headers: %v", req.Header)
		}
	})
	t.Run("max-hop-boundary-allowed", func(t *testing.T) {
		via := make([]*http.Request, 0, 9)
		for range 9 {
			via = append(via, pollRedirectReq(t, "https://example.com/step"))
		}
		req := pollRedirectReq(t, "https://example.com/next")
		if err := client.CheckRedirect(req, via); err != nil {
			t.Fatalf("9 prior hops error = %v, want nil", err)
		}
	})
	t.Run("stale-origin-in-earlier-hop", func(t *testing.T) {
		via := []*http.Request{
			pollRedirectReq(t, "https://example.com/feed"),
			pollRedirectReq(t, "https://evil.example.com/step"),
		}
		req := pollRedirectReq(t, "https://evil.example.com/next")
		if err := client.CheckRedirect(req, via); err == nil {
			t.Fatal("redirect chain that left origin earlier was allowed")
		}
	})
	t.Run("malformed-request", func(t *testing.T) {
		if err := client.CheckRedirect(nil, nil); err == nil {
			t.Fatal("nil redirect request allowed")
		}
		if err := client.CheckRedirect(&http.Request{}, nil); err == nil {
			t.Fatal("redirect request without URL allowed")
		}
	})
}

func TestPollDefaultClientRejectsUnsafeRedirectAndRedacts(t *testing.T) {
	var targetHits atomic.Int32
	var targetMu sync.Mutex
	var targetHeaders http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		targetMu.Lock()
		targetHeaders = r.Header.Clone()
		targetMu.Unlock()
		_, _ = io.WriteString(w, rssFeed(rssItemXML("redirected", "Redirected", "s", "a", "Sat, 19 Dec 2026 10:00:00 GMT")))
	}))
	t.Cleanup(target.Close)
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/feed?token="+pollLocationSecret, http.StatusFound)
	}))
	t.Cleanup(attacker.Close)

	cfg := basePollConfig(t, attacker.URL, state.NewMemory())
	cfg.Secret = pollRedirectSecret
	cfg.Headers = map[string]string{
		"X-Api-Key": pollRedirectAPIKey,
		"Accept":    "application/rss+xml",
	}
	src := newPollSource(t, cfg)
	if src.ownHTTP != true || src.client == http.DefaultClient || src.client.CheckRedirect == nil {
		t.Fatalf("poll default client not configured: ownHTTP=%v client=%p", src.ownHTTP, src.client)
	}
	_, err := src.PollOnce(context.Background())
	if !errors.Is(err, connector.ErrUpstream) {
		t.Fatalf("PollOnce redirect error = %v, want ErrUpstream", err)
	}
	if !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("PollOnce redirect error = %v, want redirect detail", err)
	}
	for _, secret := range []string{pollRedirectSecret, pollRedirectAPIKey, pollLocationSecret} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("PollOnce error leaked %q: %v", secret, err)
		}
		if last := src.LastError(); last != nil && strings.Contains(last.Error(), secret) {
			t.Fatalf("LastError leaked %q: %v", secret, last)
		}
		raw := string(mustJSON(t, src.Status()))
		if strings.Contains(raw, secret) {
			t.Fatalf("Status leaked %q: %s", secret, raw)
		}
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("redirect target received %d requests, want 0", got)
	}
	targetMu.Lock()
	gotHeaders := targetHeaders
	targetMu.Unlock()
	if gotHeaders.Get("Authorization") != "" || gotHeaders.Get("X-Api-Key") != "" {
		t.Fatalf("redirect target received secret headers: %v", gotHeaders)
	}
}

func TestPollDefaultClientAllowsSameOriginRedirectWithSecretHeader(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	auth := make(map[string]string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path)
		auth[r.URL.Path] = r.Header.Get("Authorization") + "|" + r.Header.Get("X-Custom")
		mu.Unlock()
		switch r.URL.Path {
		case "/feed":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			_, _ = io.WriteString(w, rssFeed(rssItemXML("same-1", "Same", "s", "a", "Sat, 19 Dec 2026 10:00:00 GMT")))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	cfg := basePollConfig(t, server.URL+"/feed", state.NewMemory())
	cfg.Secret = pollRedirectSecret
	cfg.Headers = map[string]string{"X-Custom": pollRedirectAPIKey}
	src := newPollSource(t, cfg)
	deliveries, err := src.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce same-origin redirect: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(deliveries))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "/feed" || seen[1] != "/final" {
		t.Fatalf("request paths = %v, want [/feed /final]", seen)
	}
	want := "Bearer " + pollRedirectSecret + "|" + pollRedirectAPIKey
	if auth["/feed"] != want || auth["/final"] != want {
		t.Fatalf("header values = %v, want %q on both hops", auth, want)
	}
}

func TestPollDefaultClientRejectsRedirectLoopAndMalformedLocation(t *testing.T) {
	t.Run("redirect-loop", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		t.Cleanup(server.Close)
		cfg := basePollConfig(t, server.URL+"/loop", state.NewMemory())
		cfg.Secret = pollRedirectSecret
		src := newPollSource(t, cfg)
		_, err := src.PollOnce(context.Background())
		if !errors.Is(err, connector.ErrUpstream) || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("loop error = %v, want ErrUpstream too many redirects", err)
		}
		if strings.Contains(err.Error(), pollRedirectSecret) {
			t.Fatalf("loop error leaked secret: %v", err)
		}
		if got := hits.Load(); got < 2 || got > 11 {
			t.Fatalf("redirect loop requests = %d, want bounded [2,11]", got)
		}
	})
	t.Run("malformed-location", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Location", "://bad")
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(server.Close)
		cfg := basePollConfig(t, server.URL+"/feed", state.NewMemory())
		cfg.Secret = pollRedirectSecret
		src := newPollSource(t, cfg)
		_, err := src.PollOnce(context.Background())
		if !errors.Is(err, connector.ErrUpstream) {
			t.Fatalf("malformed Location error = %v, want ErrUpstream", err)
		}
		if strings.Contains(err.Error(), pollRedirectSecret) {
			t.Fatalf("malformed Location error leaked secret: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("malformed Location hits = %d, want 1", hits.Load())
		}
	})
}

func TestPollDefaultClientRedirectCancellationAndTimeout(t *testing.T) {
	entered := make(chan struct{})
	var enterOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/hang", http.StatusFound)
		case "/hang":
			enterOnce.Do(func() { close(entered) })
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	t.Run("cancel-during-redirect", func(t *testing.T) {
		cfg := basePollConfig(t, server.URL+"/start", state.NewMemory())
		cfg.Secret = pollRedirectSecret
		src := newPollSource(t, cfg)
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := src.PollOnce(ctx)
			result <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("redirect target was not reached")
		}
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled PollOnce = %v, want context.Canceled", err)
			}
			if strings.Contains(err.Error(), pollRedirectSecret) {
				t.Fatalf("canceled PollOnce leaked secret: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("PollOnce did not return promptly after cancellation")
		}
	})
	t.Run("timeout-during-redirect", func(t *testing.T) {
		cfg := basePollConfig(t, server.URL+"/start", state.NewMemory())
		cfg.Secret = pollRedirectSecret
		cfg.Timeout = 40 * time.Millisecond
		src := newPollSource(t, cfg)
		result := make(chan error, 1)
		go func() {
			_, err := src.PollOnce(context.Background())
			result <- err
		}()
		select {
		case err := <-result:
			if !errors.Is(err, connector.ErrUpstream) || !strings.Contains(err.Error(), "timed out") {
				t.Fatalf("timed-out PollOnce = %v, want ErrUpstream timed out", err)
			}
			if strings.Contains(err.Error(), pollRedirectSecret) {
				t.Fatalf("timed-out PollOnce leaked secret: %v", err)
			}
			if last := src.LastError(); last == nil || strings.Contains(last.Error(), pollRedirectSecret) {
				t.Fatalf("timeout LastError = %v", last)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("PollOnce did not return promptly after timeout")
		}
	})
}

func TestPollInjectedClientKeepsCallerRedirectPolicy(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, rssFeed(rssItemXML("injected", "Injected", "s", "a", "Sat, 19 Dec 2026 10:00:00 GMT")))
	}))
	t.Cleanup(target.Close)
	sourceServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/feed", http.StatusFound)
	}))
	t.Cleanup(sourceServer.Close)

	var calls atomic.Int32
	custom := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		calls.Add(1)
		return nil
	}}
	cfg := basePollConfig(t, sourceServer.URL, state.NewMemory())
	cfg.HTTPClient = custom
	src := newPollSource(t, cfg)
	if src.client != custom || src.ownHTTP {
		t.Fatalf("injected client not kept: client=%p ownHTTP=%v", src.client, src.ownHTTP)
	}
	deliveries, err := src.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce with caller policy: %v", err)
	}
	if len(deliveries) != 1 || targetHits.Load() != 1 || calls.Load() != 1 {
		t.Fatalf("caller policy not honored: deliveries=%d targetHits=%d calls=%d", len(deliveries), targetHits.Load(), calls.Load())
	}
}
