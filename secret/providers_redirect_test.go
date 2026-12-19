package secret

// #529：Vault provider 默认客户端的重定向/秘密头策略回归测试。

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
)

const (
	vaultRedirectToken   = "vault-token-SECRET-123-529"
	vaultLocationSecret  = "location-secret-529"
	vaultSameOriginValue = "same-origin-vault-value-529"
)

func vaultVia(t *testing.T, raw string) []*http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatalf("new via request %q: %v", raw, err)
	}
	return []*http.Request{req}
}

func vaultRedirectReq(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatalf("new redirect request %q: %v", raw, err)
	}
	req.Header.Set("X-Vault-Token", vaultRedirectToken)
	req.Header.Set("Authorization", "Bearer "+vaultRedirectToken)
	req.Header.Set("Cookie", "session=vault-cookie-529")
	req.Header.Set("Accept", "application/json")
	return req
}

func TestVaultRedirectPolicyMatrix(t *testing.T) {
	allowed := []struct {
		name string
		from string
		to   string
	}{
		{"same-origin-https", "https://vault.example.com/v1/start", "https://vault.example.com/v1/next"},
		{"implicit-to-explicit-default-port", "https://vault.example.com/v1/start", "https://vault.example.com:443/v1/next"},
		{"explicit-to-implicit-default-port", "https://vault.example.com:443/v1/start", "https://vault.example.com/v1/next"},
		{"loopback-http-same-origin", "http://127.0.0.1:8200/v1/start", "http://127.0.0.1:8200/v1/next"},
		{"loopback-ipv6-same-origin", "http://[::1]:8200/v1/start", "http://[::1]:8200/v1/next"},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			req := vaultRedirectReq(t, tc.to)
			if err := checkVaultRedirect(req, vaultVia(t, tc.from)); err != nil {
				t.Fatalf("checkVaultRedirect(%s -> %s) = %v, want nil", tc.from, tc.to, err)
			}
			if got := req.Header.Get("X-Vault-Token"); got != vaultRedirectToken {
				t.Fatalf("same-origin redirect token = %q, want preserved", got)
			}
			if got := req.Header.Get("Accept"); got != "application/json" {
				t.Fatalf("same-origin redirect Accept = %q", got)
			}
		})
	}
	rejected := []struct {
		name string
		from string
		to   string
	}{
		{"cross-host", "https://vault.example.com/v1/start", "https://evil.example.com/v1/next"},
		{"cross-port", "https://vault.example.com/v1/start", "https://vault.example.com:8443/v1/next"},
		{"https-downgrade-loopback", "https://127.0.0.1:8200/v1/start", "http://127.0.0.1:8200/v1/next"},
		{"http-non-loopback", "https://vault.example.com/v1/start", "http://example.com/v1/next"},
		{"unsupported-scheme", "https://vault.example.com/v1/start", "ftp://vault.example.com/v1/next"},
		{"url-userinfo", "https://vault.example.com/v1/start", "https://user:pass@vault.example.com/v1/next"},
		{"location-query-secret", "https://vault.example.com/v1/start", "https://evil.example.com/v1/next?token=" + vaultLocationSecret},
		{"loopback-ipv6-cross-port", "http://[::1]:8200/v1/start", "http://[::1]:9200/v1/next"},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			req := vaultRedirectReq(t, tc.to)
			err := checkVaultRedirect(req, vaultVia(t, tc.from))
			if err == nil {
				t.Fatalf("checkVaultRedirect(%s -> %s) = nil, want rejection", tc.from, tc.to)
			}
			if !errors.Is(err, errVaultRedirect) {
				t.Fatalf("redirect error = %v, want errVaultRedirect", err)
			}
			if strings.Contains(err.Error(), vaultRedirectToken) || strings.Contains(err.Error(), vaultLocationSecret) {
				t.Fatalf("redirect error leaked secret: %v", err)
			}
			if len(req.Header) != 0 {
				t.Fatalf("rejected redirect retained headers: %v", req.Header)
			}
		})
	}
	t.Run("too-many-redirects", func(t *testing.T) {
		via := make([]*http.Request, 0, 10)
		for range 10 {
			via = append(via, vaultRedirectReq(t, "https://vault.example.com/v1/step"))
		}
		req := vaultRedirectReq(t, "https://vault.example.com/v1/next")
		err := checkVaultRedirect(req, via)
		if err == nil || !errors.Is(err, errVaultRedirect) || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("10 prior hops error = %v, want too many redirects", err)
		}
		if len(req.Header) != 0 {
			t.Fatalf("too-many redirect retained headers: %v", req.Header)
		}
	})
	t.Run("max-hop-boundary-allowed", func(t *testing.T) {
		via := make([]*http.Request, 0, 9)
		for range 9 {
			via = append(via, vaultRedirectReq(t, "https://vault.example.com/v1/step"))
		}
		req := vaultRedirectReq(t, "https://vault.example.com/v1/next")
		if err := checkVaultRedirect(req, via); err != nil {
			t.Fatalf("9 prior hops error = %v, want nil", err)
		}
	})
	t.Run("malformed-request", func(t *testing.T) {
		if err := checkVaultRedirect(nil, nil); err == nil {
			t.Fatal("nil request accepted")
		}
		if err := checkVaultRedirect(&http.Request{}, nil); err == nil {
			t.Fatal("request without URL accepted")
		}
	})
}

func TestVaultProviderRejectsUnsafeRedirectsByDefault(t *testing.T) {
	var targetHits atomic.Int32
	var targetMu sync.Mutex
	var targetHeader http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		targetMu.Lock()
		targetHeader = r.Header.Clone()
		targetMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"redirected-secret-value-529"}`)
	}))
	t.Cleanup(target.Close)

	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/secret?token="+vaultLocationSecret, http.StatusFound)
	}))
	t.Cleanup(attacker.Close)

	provider, err := NewVaultProvider(VaultConfig{
		URL:   attacker.URL,
		Token: vaultRedirectToken,
	}, nil)
	if err != nil {
		t.Fatalf("NewVaultProvider: %v", err)
	}
	if provider.client == nil || provider.client.CheckRedirect == nil {
		t.Fatal("default Vault client must enforce a redirect policy")
	}
	if provider.client == http.DefaultClient {
		t.Fatal("default Vault client must not be http.DefaultClient")
	}
	_, err = provider.Resolve(context.Background(), Request{Name: "secret"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Resolve redirect error = %v, want ErrUnavailable", err)
	}
	if !strings.Contains(err.Error(), "redirect rejected") {
		t.Fatalf("Resolve redirect error = %v, want actionable redirect detail", err)
	}
	for _, secret := range []string{vaultRedirectToken, vaultLocationSecret} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("Resolve error leaked %q: %v", secret, err)
		}
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("redirect target received %d requests, want 0", got)
	}
	targetMu.Lock()
	gotHeaders := targetHeader
	targetMu.Unlock()
	if gotHeaders.Get("X-Vault-Token") != "" {
		t.Fatalf("redirect target received X-Vault-Token: %q", gotHeaders.Get("X-Vault-Token"))
	}

	if err := provider.Check(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Check redirect error = %v, want ErrUnavailable", err)
	} else if strings.Contains(err.Error(), vaultRedirectToken) || !strings.Contains(err.Error(), "redirect rejected") {
		t.Fatalf("Check redirect error = %v", err)
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("Check followed unsafe redirect: target hits = %d", got)
	}
}

func TestVaultProviderAllowsSameOriginLoopbackRedirectWithToken(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var tokenSeen = map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		tokenSeen[r.URL.Path] = r.Header.Get("X-Vault-Token")
		mu.Unlock()
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"`+vaultSameOriginValue+`"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	provider, err := NewVaultProvider(VaultConfig{URL: server.URL, Token: vaultRedirectToken}, nil)
	if err != nil {
		t.Fatalf("NewVaultProvider: %v", err)
	}
	got, err := provider.Resolve(context.Background(), Request{Name: "start"})
	if err != nil {
		t.Fatalf("Resolve same-origin redirect: %v", err)
	}
	if got.Value != vaultSameOriginValue {
		t.Fatalf("Resolve value = %q, want %q", got.Value, vaultSameOriginValue)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 2 || paths[0] != "/start" || paths[1] != "/final" {
		t.Fatalf("request paths = %v, want [/start /final]", paths)
	}
	if tokenSeen["/start"] != vaultRedirectToken || tokenSeen["/final"] != vaultRedirectToken {
		t.Fatalf("same-origin token headers = %v", tokenSeen)
	}
}

func TestVaultProviderRedirectCancellationAndTimeout(t *testing.T) {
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

	provider, err := NewVaultProvider(VaultConfig{URL: server.URL, Token: vaultRedirectToken}, nil)
	if err != nil {
		t.Fatalf("NewVaultProvider: %v", err)
	}
	t.Run("cancel-during-redirect-chain", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := provider.Resolve(ctx, Request{Name: "start"})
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
				t.Fatalf("canceled redirect resolve = %v, want context.Canceled", err)
			}
			if strings.Contains(err.Error(), vaultRedirectToken) {
				t.Fatalf("canceled redirect error leaked token: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Resolve did not return promptly after cancellation")
		}
	})
	t.Run("timeout-during-redirect-chain", func(t *testing.T) {
		providerTimeout, err := NewVaultProvider(VaultConfig{URL: server.URL, Token: vaultRedirectToken}, nil)
		if err != nil {
			t.Fatalf("NewVaultProvider: %v", err)
		}
		r, err := NewResolver(Config{Timeout: "40ms"}, ResolverOptions{Providers: []Provider{providerTimeout}})
		if err != nil {
			t.Fatalf("NewResolver: %v", err)
		}
		result := make(chan error, 1)
		go func() {
			_, err := r.Resolve(context.Background(), "secret:vault/start")
			result <- err
		}()
		select {
		case err := <-result:
			if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("timeout redirect resolve = %v, want ErrTimeout + DeadlineExceeded", err)
			}
			if strings.Contains(err.Error(), vaultRedirectToken) {
				t.Fatalf("timeout redirect error leaked token: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Resolve did not return promptly after timeout")
		}
	})
}

func TestVaultProviderInjectedClientKeepsCallerRedirectPolicy(t *testing.T) {
	var calls atomic.Int32
	custom := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		calls.Add(1)
		return errors.New("caller-policy-rejected")
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final", http.StatusFound)
	}))
	t.Cleanup(server.Close)
	provider, err := NewVaultProvider(VaultConfig{URL: server.URL, Token: vaultRedirectToken}, custom)
	if err != nil {
		t.Fatalf("NewVaultProvider: %v", err)
	}
	if provider.client != custom {
		t.Fatal("injected Vault HTTP client was replaced")
	}
	_, err = provider.Resolve(context.Background(), Request{Name: "start"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Resolve with caller policy = %v, want ErrUnavailable", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("caller CheckRedirect calls = %d, want 1", calls.Load())
	}
	if strings.Contains(err.Error(), vaultRedirectToken) {
		t.Fatalf("caller policy error leaked token: %v", err)
	}
}
