package pkgmgr

// #561：注册表 bearer token 只能发送到配置源的同源 HTTPS 地址，跨源引用、
// 跨源/降级重定向必须在请求前拒绝并脱敏。

import (
	"context"
	"encoding/pem"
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

const (
	registryTokenSentinel    = "REGISTRY_TOKEN_SENTINEL_561"
	registryLocationSecret   = "REGISTRY_LOCATION_SECRET_561"
	registryRefQuerySecret   = "REGISTRY_REF_SECRET_561"
	registrySameOriginMarker = "same-origin-registry-ok-561"
)

func writeCombinedServerCAs(t *testing.T, srvs ...*httptest.Server) string {
	t.Helper()
	var data []byte
	for _, srv := range srvs {
		data = append(data, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})...)
	}
	path := filepath.Join(t.TempDir(), "combined-ca.pem")
	writeTestFile(t, path, data)
	return path
}

func registryRedirectReq(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatalf("new redirect request %q: %v", raw, err)
	}
	req.Header.Set("Authorization", "Bearer "+registryTokenSentinel)
	req.Header.Set("User-Agent", userAgentString)
	req.Header.Set("X-Registry-Test", registrySameOriginMarker)
	return req
}

func registryViaReq(t *testing.T, raw string) []*http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatalf("new via request %q: %v", raw, err)
	}
	return []*http.Request{req}
}

func TestRegistryRefOriginPolicyMatrix(t *testing.T) {
	source := SourceConfig{Name: "registry", Type: "https", URL: "https://registry.example.com/registry/index.json"}
	tr := &transport{}
	allowed := []struct {
		name string
		ref  string
		want string
	}{
		{"relative", "packages/weather/1.0.0/manifest.json", "https://registry.example.com/registry/packages/weather/1.0.0/manifest.json"},
		{"absolute-same-origin", "https://registry.example.com/artifacts/weather.wasm", "https://registry.example.com/artifacts/weather.wasm"},
		{"absolute-default-port", "https://registry.example.com:443/artifacts/weather.wasm", "https://registry.example.com:443/artifacts/weather.wasm"},
		{"absolute-host-case", "https://REGISTRY.EXAMPLE.COM/artifacts/weather.wasm", "https://REGISTRY.EXAMPLE.COM/artifacts/weather.wasm"},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			resolved, kind, err := tr.resolveRef(source, source.URL, tc.ref)
			if err != nil || kind != "https" {
				t.Fatalf("resolveRef(%q) = %q, %q, %v", tc.ref, resolved, kind, err)
			}
			if resolved != tc.want {
				t.Fatalf("resolveRef(%q) = %q, want %q", tc.ref, resolved, tc.want)
			}
		})
	}

	rejected := []struct {
		name string
		ref  string
		want string
	}{
		{"cross-host", "https://cdn.evil.example/weather/manifest.json", "cross-origin"},
		{"cross-subdomain", "https://sub.registry.example.com/weather/manifest.json", "cross-origin"},
		{"cross-port", "https://registry.example.com:8443/weather/manifest.json", "cross-origin"},
		{"http-scheme", "http://registry.example.com/weather/manifest.json", "unsupported URL scheme"},
		{"protocol-relative", "//evil.example/weather/manifest.json", "must be relative"},
		{"userinfo", "https://user:pass@registry.example.com/weather/manifest.json", "credentials"},
		{"query-secret", "https://registry.example.com/weather/manifest.json?token=" + registryRefQuerySecret, "must not contain query or fragment"},
		{"fragment", "https://registry.example.com/weather/manifest.json#frag", "must not contain query or fragment"},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			resolved, _, err := tr.resolveRef(source, source.URL, tc.ref)
			if err == nil {
				t.Fatalf("resolveRef(%q) = %q, want rejection", tc.ref, resolved)
			}
			if !errors.Is(err, ErrInvalidIndex) {
				t.Fatalf("resolveRef(%q) error = %v, want ErrInvalidIndex", tc.ref, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("resolveRef(%q) error = %v, want contains %q", tc.ref, err, tc.want)
			}
			for _, secret := range []string{registryRefQuerySecret, "user:pass", "password"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("resolveRef error leaked %q: %v", secret, err)
				}
			}
		})
	}

	t.Run("reject/cross-origin-base", func(t *testing.T) {
		_, _, err := tr.resolveRef(source, "https://cdn.evil.example/index.json", "packages/weather/manifest.json")
		if !errors.Is(err, ErrInvalidIndex) || !strings.Contains(err.Error(), "origin") {
			t.Fatalf("resolveRef cross-origin base error = %v, want ErrInvalidIndex origin rejection", err)
		}
	})
}

func TestRegistryRedirectPolicyMatrix(t *testing.T) {
	allowed := []struct {
		name string
		from string
		to   string
	}{
		{"same-origin-https", "https://registry.example.com/registry/start", "https://registry.example.com/registry/next"},
		{"implicit-to-explicit-default-port", "https://registry.example.com/registry/start", "https://registry.example.com:443/registry/next"},
		{"explicit-to-implicit-default-port", "https://registry.example.com:443/registry/start", "https://registry.example.com/registry/next"},
		{"host-case", "https://Registry.Example.COM/registry/start", "https://registry.example.com/registry/next"},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			req := registryRedirectReq(t, tc.to)
			if err := httpsOnlyRedirect(req, registryViaReq(t, tc.from)); err != nil {
				t.Fatalf("httpsOnlyRedirect(%s -> %s) = %v, want nil", tc.from, tc.to, err)
			}
			if got := req.Header.Get("Authorization"); got != "Bearer "+registryTokenSentinel {
				t.Fatalf("same-origin redirect Authorization = %q, want preserved", got)
			}
			if got := req.Header.Get("X-Registry-Test"); got != registrySameOriginMarker {
				t.Fatalf("same-origin redirect custom header = %q, want preserved", got)
			}
		})
	}

	rejected := []struct {
		name string
		from string
		to   string
	}{
		{"cross-host", "https://registry.example.com/registry/start", "https://evil.example.com/registry/next?token=" + registryLocationSecret},
		{"cross-subdomain", "https://registry.example.com/registry/start", "https://cdn.registry.example.com/registry/next"},
		{"cross-port", "https://registry.example.com/registry/start", "https://registry.example.com:8443/registry/next"},
		{"https-downgrade", "https://registry.example.com/registry/start", "http://registry.example.com/registry/next"},
		{"unsupported-ftp", "https://registry.example.com/registry/start", "ftp://registry.example.com/registry/next"},
		{"unsupported-file", "https://registry.example.com/registry/start", "file:///etc/passwd"},
		{"url-userinfo", "https://registry.example.com/registry/start", "https://user:pass@registry.example.com/registry/next"},
		{"location-query-secret", "https://registry.example.com/registry/start", "https://evil.example.com/registry/next?token=" + registryLocationSecret},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			req := registryRedirectReq(t, tc.to)
			err := httpsOnlyRedirect(req, registryViaReq(t, tc.from))
			if err == nil {
				t.Fatalf("httpsOnlyRedirect(%s -> %s) = nil, want rejection", tc.from, tc.to)
			}
			if !errors.Is(err, errUnsafeRegistryRedirect) {
				t.Fatalf("redirect error = %v, want errUnsafeRegistryRedirect", err)
			}
			for _, secret := range []string{registryTokenSentinel, registryLocationSecret, "user:pass"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("redirect error leaked %q: %v", secret, err)
				}
			}
			if len(req.Header) != 0 {
				t.Fatalf("rejected redirect retained headers: %v", req.Header)
			}
		})
	}

	t.Run("too-many-redirects", func(t *testing.T) {
		via := make([]*http.Request, 0, maxRedirects)
		for range maxRedirects {
			via = append(via, registryRedirectReq(t, "https://registry.example.com/registry/step"))
		}
		req := registryRedirectReq(t, "https://registry.example.com/registry/next")
		err := httpsOnlyRedirect(req, via)
		if err == nil || !errors.Is(err, errUnsafeRegistryRedirect) || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("max redirects error = %v, want too many redirects", err)
		}
		if len(req.Header) != 0 {
			t.Fatalf("too-many redirect retained headers: %v", req.Header)
		}
	})
	t.Run("max-hop-boundary-allowed", func(t *testing.T) {
		via := make([]*http.Request, 0, maxRedirects-1)
		for range maxRedirects - 1 {
			via = append(via, registryRedirectReq(t, "https://registry.example.com/registry/step"))
		}
		req := registryRedirectReq(t, "https://registry.example.com/registry/next")
		if err := httpsOnlyRedirect(req, via); err != nil {
			t.Fatalf("%d prior hops error = %v, want nil", maxRedirects-1, err)
		}
	})
	t.Run("stale-origin-in-earlier-hop", func(t *testing.T) {
		via := []*http.Request{
			registryRedirectReq(t, "https://registry.example.com/registry/start"),
			registryRedirectReq(t, "https://evil.example.com/registry/step"),
		}
		req := registryRedirectReq(t, "https://evil.example.com/registry/next")
		if err := httpsOnlyRedirect(req, via); err == nil {
			t.Fatal("redirect chain that left origin earlier was allowed")
		}
		if len(req.Header) != 0 {
			t.Fatalf("stale-origin redirect retained headers: %v", req.Header)
		}
	})
	t.Run("malformed-request", func(t *testing.T) {
		if err := httpsOnlyRedirect(nil, nil); err == nil {
			t.Fatal("nil redirect request allowed")
		}
		if err := httpsOnlyRedirect(&http.Request{}, nil); err == nil {
			t.Fatal("redirect request without URL allowed")
		}
	})
}

func TestRegistrySameOriginHTTPSRedirectPreservesTokenAndRetries(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "secure", "1.0.0", "", "", minimalWasm("same-origin-redirect"))
	const token = registryTokenSentinel
	t.Setenv("PKG_TEST_TOKEN", token)
	indexBytes := readTestFile(t, filepath.Join(reg.dir, "index.json"))
	var indexAttempts atomic.Int32
	var indexHits atomic.Int32
	var mu sync.Mutex
	seenAuth := make(map[string][]string)
	srv, ca := serveRegistryFiles(t, reg.dir, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			mu.Lock()
			seenAuth[r.URL.Path] = append(seenAuth[r.URL.Path], r.Header.Get("Authorization"))
			mu.Unlock()
			switch r.URL.Path {
			case "/registry/index.json":
				indexHits.Add(1)
				http.Redirect(w, r, "/registry/redirected-index.json", http.StatusFound)
			case "/registry/redirected-index.json":
				if indexAttempts.Add(1) <= 2 {
					w.Header().Set("Retry-After", "1")
					http.Error(w, "temporary", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(indexBytes)
			default:
				next.ServeHTTP(w, r)
			}
		})
	})
	env.cfg.Sources = []SourceConfig{{Name: "https-registry", Type: "https", URL: srv.URL + "/registry/index.json", TokenEnv: "PKG_TEST_TOKEN", CAFile: ca}}
	env.cfg.Retries = 2
	env.rewriteConfig()
	var sleeps []time.Duration
	opts := env.options()
	opts.Sleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		sleeps = append(sleeps, d)
		return nil
	}
	mgr, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(mgr.Close)
	result, err := mgr.Install(context.Background(), InstallRequest{Name: "secure"})
	if err != nil {
		t.Fatalf("Install with same-origin redirects: %v", err)
	}
	if result.Status != "installed" || result.Registry != "https-registry" {
		t.Fatalf("result = %+v", result)
	}
	if got := indexAttempts.Load(); got != 3 {
		t.Fatalf("redirected index attempts = %d, want 3 (2 retries)", got)
	}
	if got := indexHits.Load(); got != 3 {
		t.Fatalf("initial index redirect hits = %d, want 3", got)
	}
	if len(sleeps) != 2 || sleeps[0] != time.Second || sleeps[1] != time.Second {
		t.Fatalf("retry sleeps = %v, want [1s 1s]", sleeps)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{
		"/registry/index.json",
		"/registry/redirected-index.json",
		"/registry/" + manifestRef("secure", "1.0.0"),
		"/registry/" + artifactRef("secure", "1.0.0", "plugin.wasm"),
	} {
		auths := seenAuth[path]
		if len(auths) == 0 {
			t.Fatalf("path %s did not receive token-authenticated request; seen=%v", path, seenAuth)
		}
		for _, auth := range auths {
			if auth != "Bearer "+token {
				t.Fatalf("path %s Authorization = %q, want sentinel token", path, auth)
			}
		}
	}
}

func TestRegistrySameOriginAbsoluteRefsWithTokenWork(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "secure", "1.0.0", "", "", minimalWasm("same-origin-absolute"))
	const token = registryTokenSentinel
	t.Setenv("PKG_TEST_TOKEN", token)
	var mu sync.Mutex
	seenAuth := make(map[string]string)
	srv, ca := serveRegistryFiles(t, reg.dir, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			mu.Lock()
			seenAuth[r.URL.Path] = r.Header.Get("Authorization")
			mu.Unlock()
			next.ServeHTTP(w, r)
		})
	})
	reg.replaceVersion("secure", "1.0.0", func(v *Version) {
		v.Manifest = srv.URL + "/registry/" + manifestRef("secure", "1.0.0")
		v.Artifact = srv.URL + "/registry/" + artifactRef("secure", "1.0.0", "plugin.wasm")
	})
	env.cfg.Sources = []SourceConfig{{Name: "https-registry", Type: "https", URL: srv.URL + "/registry/index.json", TokenEnv: "PKG_TEST_TOKEN", CAFile: ca}}
	env.rewriteConfig()
	mgr, err := New(env.options())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(mgr.Close)
	result, err := mgr.Install(context.Background(), InstallRequest{Name: "secure"})
	if err != nil {
		t.Fatalf("Install same-origin absolute refs: %v", err)
	}
	if result.Status != "installed" {
		t.Fatalf("result = %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{
		"/registry/index.json",
		"/registry/" + manifestRef("secure", "1.0.0"),
		"/registry/" + artifactRef("secure", "1.0.0", "plugin.wasm"),
	} {
		if got := seenAuth[path]; got != "Bearer "+token {
			t.Fatalf("path %s Authorization = %q, want sentinel token", path, got)
		}
	}
}

func TestRegistryCrossOriginIndexRefsRejectedBeforeRequestAndRedacted(t *testing.T) {
	for _, field := range []string{"manifest", "artifact"} {
		t.Run(field, func(t *testing.T) {
			env := newTestEnv(t)
			reg := env.newRegistry()
			reg.addWasm(env.key, "secure", "1.0.0", "", "", minimalWasm("cross-origin-ref-"+field))
			const token = registryTokenSentinel
			t.Setenv("PKG_TEST_TOKEN", token)
			var targetHits atomic.Int32
			var targetMu sync.Mutex
			var targetHeaders http.Header
			target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetHits.Add(1)
				targetMu.Lock()
				targetHeaders = r.Header.Clone()
				targetMu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, registrySameOriginMarker)
			}))
			t.Cleanup(target.Close)
			badRef := target.URL + "/steal/" + registryLocationSecret + "/manifest.json"
			if field == "artifact" {
				badRef = target.URL + "/steal/" + registryLocationSecret + "/plugin.wasm"
			}
			reg.replaceVersion("secure", "1.0.0", func(v *Version) {
				if field == "manifest" {
					v.Manifest = badRef
				} else {
					v.Artifact = badRef
				}
			})
			var sourceHits atomic.Int32
			var sourceAuth atomic.Bool
			srv, _ := serveRegistryFiles(t, reg.dir, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					sourceHits.Add(1)
					if r.Header.Get("Authorization") != "Bearer "+token {
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
					sourceAuth.Store(true)
					next.ServeHTTP(w, r)
				})
			})
			ca := writeCombinedServerCAs(t, srv, target)
			env.cfg.Sources = []SourceConfig{{Name: "private", Type: "https", URL: srv.URL + "/registry/index.json", TokenEnv: "PKG_TEST_TOKEN", CAFile: ca}}
			env.cfg.Retries = 2
			env.rewriteConfig()
			var sleeps []time.Duration
			opts := env.options()
			opts.Sleep = func(ctx context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			}
			mgr, err := New(opts)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(mgr.Close)
			_, err = mgr.Install(context.Background(), InstallRequest{Name: "secure"})
			if err == nil {
				t.Fatal("Install with cross-origin index ref unexpectedly succeeded")
			}
			if !errors.Is(err, ErrInvalidIndex) {
				t.Fatalf("Install error = %v, want ErrInvalidIndex", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "cross-origin") {
				t.Fatalf("Install error = %v, want cross-origin detail", err)
			}
			for _, secret := range []string{token, registryLocationSecret} {
				if strings.Contains(msg, secret) {
					t.Fatalf("Install error leaked %q: %v", secret, err)
				}
			}
			if targetHits.Load() != 0 {
				t.Fatalf("cross-origin target received %d requests, want 0", targetHits.Load())
			}
			targetMu.Lock()
			headers := targetHeaders
			targetMu.Unlock()
			if headers.Get("Authorization") != "" {
				t.Fatalf("cross-origin target received Authorization: %q", headers.Get("Authorization"))
			}
			if sourceHits.Load() != 1 || !sourceAuth.Load() {
				t.Fatalf("source hits = %d auth=%v, want 1 authenticated index fetch", sourceHits.Load(), sourceAuth.Load())
			}
			if len(sleeps) != 0 {
				t.Fatalf("cross-origin ref retried: sleeps=%v", sleeps)
			}
			for name, text := range map[string]string{
				"audit":  string(readTestFile(t, auditPath(env.stateDir))),
				"config": string(readTestFile(t, env.configPath)),
			} {
				if strings.Contains(text, token) || strings.Contains(text, registryLocationSecret) {
					t.Fatalf("%s leaked registry secret: %s", name, text)
				}
			}
			if _, statErr := os.Stat(ManagedArtifactPath(env.installDir, "secure")); !os.IsNotExist(statErr) {
				t.Fatalf("failed install left managed artifact: %v", statErr)
			}
			if _, statErr := os.Stat(env.lockPath); !os.IsNotExist(statErr) {
				t.Fatalf("failed install created lockfile: %v", statErr)
			}
		})
	}
}

func TestTransportTokenScopedToSourceOriginAndRedacted(t *testing.T) {
	source := SourceConfig{Name: "private", Type: "https", URL: "https://registry.example.com/registry/index.json", TokenEnv: "PKG_TEST_TOKEN"}
	var mu sync.Mutex
	var requests []string
	var auths []string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		requests = append(requests, req.URL.String())
		auths = append(auths, req.Header.Get("Authorization"))
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(registrySameOriginMarker)),
			Request:    req,
		}, nil
	})}
	env := func(string) (string, bool) { return registryTokenSentinel, true }
	tr, err := newTransport(Config{Sources: []SourceConfig{source}}, transportOptions{Client: client, Env: env})
	if err != nil {
		t.Fatalf("newTransport: %v", err)
	}
	t.Cleanup(tr.CloseIdleConnections)

	data, err := tr.readRef(context.Background(), source, source.URL, "packages/weather/manifest.json", 1024)
	if err != nil || string(data) != registrySameOriginMarker {
		t.Fatalf("same-origin readRef = %q, %v", data, err)
	}
	mu.Lock()
	if len(requests) != 1 || requests[0] != "https://registry.example.com/registry/packages/weather/manifest.json" {
		mu.Unlock()
		t.Fatalf("same-origin requests = %v", requests)
	}
	if auths[0] != "Bearer "+registryTokenSentinel {
		mu.Unlock()
		t.Fatalf("same-origin Authorization = %q", auths[0])
	}
	mu.Unlock()

	t.Run("readRef-cross-origin-no-request", func(t *testing.T) {
		_, err := tr.readRef(context.Background(), source, source.URL, "https://cdn.evil.example/manifest.json", 1024)
		if !errors.Is(err, ErrInvalidIndex) || !strings.Contains(err.Error(), "cross-origin") {
			t.Fatalf("cross-origin readRef error = %v, want ErrInvalidIndex cross-origin", err)
		}
		if strings.Contains(err.Error(), registryTokenSentinel) {
			t.Fatalf("cross-origin readRef leaked token: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requests) != 1 {
			t.Fatalf("cross-origin readRef sent request: %v", requests)
		}
	})

	t.Run("doWithRetry-cross-origin-no-request-no-token", func(t *testing.T) {
		err := tr.doWithRetry(context.Background(), source, "https://cdn.evil.example/plugin.wasm", func(*http.Response) error { return nil })
		if !errors.Is(err, ErrInvalidIndex) || !strings.Contains(err.Error(), "cross-origin") {
			t.Fatalf("cross-origin doWithRetry error = %v, want ErrInvalidIndex cross-origin", err)
		}
		if strings.Contains(err.Error(), registryTokenSentinel) {
			t.Fatalf("cross-origin doWithRetry leaked token: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requests) != 1 {
			t.Fatalf("cross-origin doWithRetry sent request: %v", requests)
		}
	})

	t.Run("doWithRetry-cross-origin-without-token-no-request", func(t *testing.T) {
		noToken := source
		noToken.TokenEnv = ""
		err := tr.doWithRetry(context.Background(), noToken, "https://cdn.evil.example/plugin.wasm", func(*http.Response) error { return nil })
		if !errors.Is(err, ErrInvalidIndex) || !strings.Contains(err.Error(), "cross-origin") {
			t.Fatalf("cross-origin unauthenticated doWithRetry error = %v, want ErrInvalidIndex cross-origin", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requests) != 1 {
			t.Fatalf("cross-origin unauthenticated doWithRetry sent request: %v", requests)
		}
	})

	t.Run("explicit-default-port-same-origin", func(t *testing.T) {
		err := tr.doWithRetry(context.Background(), source, "https://registry.example.com:443/registry/packages/plugin.wasm", func(*http.Response) error { return nil })
		if err != nil {
			t.Fatalf("explicit default port same-origin doWithRetry error = %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requests) != 2 || auths[1] != "Bearer "+registryTokenSentinel {
			t.Fatalf("explicit default port requests=%v auths=%v", requests, auths)
		}
	})
}

func TestRegistryUnsafeRedirectsRejectedWithoutRetryAndRedacted(t *testing.T) {
	t.Run("cross-origin", func(t *testing.T) {
		const token = registryTokenSentinel
		t.Setenv("PKG_TEST_TOKEN", token)
		var targetHits atomic.Int32
		var targetMu sync.Mutex
		var targetHeaders http.Header
		target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			targetMu.Lock()
			targetHeaders = r.Header.Clone()
			targetMu.Unlock()
			_, _ = io.WriteString(w, registrySameOriginMarker)
		}))
		t.Cleanup(target.Close)
		var sourceHits atomic.Int32
		var sourceAuth atomic.Bool
		attacker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sourceHits.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			sourceAuth.Store(true)
			http.Redirect(w, r, target.URL+"/steal?token="+registryLocationSecret, http.StatusFound)
		}))
		t.Cleanup(attacker.Close)
		ca := writeCombinedServerCAs(t, attacker, target)
		env := newTestEnv(t)
		env.cfg.Sources = []SourceConfig{{Name: "private", Type: "https", URL: attacker.URL + "/registry/index.json", TokenEnv: "PKG_TEST_TOKEN", CAFile: ca}}
		env.cfg.Retries = 2
		env.rewriteConfig()
		var sleeps []time.Duration
		opts := env.options()
		opts.Sleep = func(ctx context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}
		mgr, err := New(opts)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(mgr.Close)
		_, err = mgr.Install(context.Background(), InstallRequest{Name: "secure"})
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target received %d requests, want 0", targetHits.Load())
		}
		targetMu.Lock()
		headers := targetHeaders
		targetMu.Unlock()
		if headers.Get("Authorization") != "" {
			t.Fatalf("redirect target received Authorization: %q", headers.Get("Authorization"))
		}
		if sourceHits.Load() != 1 || !sourceAuth.Load() {
			t.Fatalf("source hits = %d auth=%v, want single authenticated request", sourceHits.Load(), sourceAuth.Load())
		}
		if len(sleeps) != 0 {
			t.Fatalf("rejected redirect retried: sleeps=%v", sleeps)
		}
		if err == nil {
			t.Fatal("Install with cross-origin redirect unexpectedly succeeded")
		}
		if !errors.Is(err, errUnsafeRegistryRedirect) || !strings.Contains(err.Error(), "redirect") {
			t.Fatalf("Install redirect error = %v, want registry redirect rejection", err)
		}
		for _, secret := range []string{token, registryLocationSecret} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("redirect error leaked %q: %v", secret, err)
			}
		}
		audit := string(readTestFile(t, auditPath(env.stateDir)))
		if strings.Contains(audit, token) || strings.Contains(audit, registryLocationSecret) {
			t.Fatalf("audit leaked redirect secret: %s", audit)
		}
		if _, statErr := os.Stat(env.lockPath); !os.IsNotExist(statErr) {
			t.Fatalf("failed install created lockfile: %v", statErr)
		}
	})

	t.Run("https-downgrade", func(t *testing.T) {
		const token = registryTokenSentinel
		t.Setenv("PKG_TEST_TOKEN", token)
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			_, _ = io.WriteString(w, registrySameOriginMarker)
		}))
		t.Cleanup(target.Close)
		var sourceHits atomic.Int32
		attacker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sourceHits.Add(1)
			http.Redirect(w, r, target.URL+"/steal?token="+registryLocationSecret, http.StatusFound)
		}))
		t.Cleanup(attacker.Close)
		ca := writeServerCert(t, attacker)
		env := newTestEnv(t)
		env.cfg.Sources = []SourceConfig{{Name: "private", Type: "https", URL: attacker.URL + "/registry/index.json", TokenEnv: "PKG_TEST_TOKEN", CAFile: ca}}
		env.cfg.Retries = 1
		env.rewriteConfig()
		var sleeps []time.Duration
		opts := env.options()
		opts.Sleep = func(ctx context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}
		mgr, err := New(opts)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(mgr.Close)
		_, err = mgr.Install(context.Background(), InstallRequest{Name: "secure"})
		if err == nil {
			t.Fatal("Install with HTTPS downgrade redirect unexpectedly succeeded")
		}
		if !errors.Is(err, errUnsafeRegistryRedirect) {
			t.Fatalf("Install downgrade error = %v, want redirect rejection", err)
		}
		for _, secret := range []string{token, registryLocationSecret} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("downgrade error leaked %q: %v", secret, err)
			}
		}
		if targetHits.Load() != 0 {
			t.Fatalf("downgrade target received %d requests, want 0", targetHits.Load())
		}
		if sourceHits.Load() != 1 {
			t.Fatalf("downgrade source hits = %d, want 1", sourceHits.Load())
		}
		if len(sleeps) != 0 {
			t.Fatalf("downgrade redirect retried: sleeps=%v", sleeps)
		}
	})

	t.Run("redirect-loop-bounded-no-retry", func(t *testing.T) {
		const token = registryTokenSentinel
		t.Setenv("PKG_TEST_TOKEN", token)
		var hits atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Redirect(w, r, "/registry/index.json", http.StatusFound)
		}))
		t.Cleanup(server.Close)
		ca := writeServerCert(t, server)
		env := newTestEnv(t)
		env.cfg.Sources = []SourceConfig{{Name: "private", Type: "https", URL: server.URL + "/registry/index.json", TokenEnv: "PKG_TEST_TOKEN", CAFile: ca}}
		env.cfg.Retries = 2
		env.rewriteConfig()
		var sleeps []time.Duration
		opts := env.options()
		opts.Sleep = func(ctx context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}
		mgr, err := New(opts)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(mgr.Close)
		_, err = mgr.Install(context.Background(), InstallRequest{Name: "secure"})
		if err == nil {
			t.Fatal("Install with redirect loop unexpectedly succeeded")
		}
		if !errors.Is(err, errUnsafeRegistryRedirect) || !strings.Contains(err.Error(), "redirect") {
			t.Fatalf("loop error = %v, want redirect rejection", err)
		}
		if strings.Contains(err.Error(), token) {
			t.Fatalf("loop error leaked token: %v", err)
		}
		if got := hits.Load(); got < 2 || got > maxRedirects {
			t.Fatalf("redirect loop hits = %d, want bounded [2,%d]", got, maxRedirects)
		}
		if len(sleeps) != 0 {
			t.Fatalf("redirect loop retried: sleeps=%v", sleeps)
		}
	})
}

func TestRegistryRedirectCancellationReturnsContextCanceled(t *testing.T) {
	const token = registryTokenSentinel
	t.Setenv("PKG_TEST_TOKEN", token)
	entered := make(chan struct{})
	var once sync.Once
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry/index.json":
			http.Redirect(w, r, "/registry/hang", http.StatusFound)
		case "/registry/hang":
			once.Do(func() { close(entered) })
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	ca := writeServerCert(t, server)
	env := newTestEnv(t)
	env.cfg.Sources = []SourceConfig{{Name: "private", Type: "https", URL: server.URL + "/registry/index.json", TokenEnv: "PKG_TEST_TOKEN", CAFile: ca}}
	env.cfg.Retries = 2
	env.rewriteConfig()
	var slept atomic.Int32
	opts := env.options()
	opts.Sleep = func(ctx context.Context, d time.Duration) error {
		slept.Add(1)
		return nil
	}
	mgr, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(mgr.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, installErr := mgr.Install(ctx, InstallRequest{Name: "secure"})
		result <- installErr
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("redirect target was not reached")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled install error = %v, want context.Canceled", err)
		}
		if strings.Contains(err.Error(), token) {
			t.Fatalf("canceled install error leaked token: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled install did not return")
	}
	if slept.Load() != 0 {
		t.Fatalf("canceled redirect slept %d times, want 0", slept.Load())
	}
}

func TestRegistryClientsEnforceBoundedTimeoutAndRedirectGuard(t *testing.T) {
	source := SourceConfig{Name: "registry", Type: "https", URL: "https://registry.example.com/index.json"}
	cfg := Config{Sources: []SourceConfig{source}, Timeout: "1500ms"}
	tr, err := newTransport(cfg, transportOptions{})
	if err != nil {
		t.Fatalf("newTransport: %v", err)
	}
	t.Cleanup(tr.CloseIdleConnections)
	client := tr.clientFor(source)
	if client.Timeout != 1500*time.Millisecond {
		t.Fatalf("default client timeout = %v, want 1500ms", client.Timeout)
	}
	if client.CheckRedirect == nil {
		t.Fatal("default client missing redirect guard")
	}
	rejectedReq := registryRedirectReq(t, "https://evil.example.com/index.json")
	if err := client.CheckRedirect(rejectedReq, registryViaReq(t, source.URL)); !errors.Is(err, errUnsafeRegistryRedirect) {
		t.Fatalf("default client CheckRedirect cross-origin = %v, want rejection", err)
	}
	if len(rejectedReq.Header) != 0 {
		t.Fatalf("default client rejected redirect retained headers: %v", rejectedReq.Header)
	}

	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, registrySameOriginMarker)
	}))
	t.Cleanup(tlsServer.Close)
	ca := writeServerCert(t, tlsServer)
	caSource := SourceConfig{Name: "private", Type: "https", URL: tlsServer.URL + "/index.json", CAFile: ca}
	cfg.Sources = []SourceConfig{caSource}
	caTr, err := newTransport(cfg, transportOptions{})
	if err != nil {
		t.Fatalf("newTransport with CA: %v", err)
	}
	t.Cleanup(caTr.CloseIdleConnections)
	caClient := caTr.clientFor(caSource)
	if caClient.Timeout != 1500*time.Millisecond || caClient.CheckRedirect == nil {
		t.Fatalf("CA client timeout=%v redirect=%v, want bounded timeout and guard", caClient.Timeout, caClient.CheckRedirect != nil)
	}

	var prevCalls atomic.Int32
	custom := &http.Client{
		Timeout: 2 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			prevCalls.Add(1)
			return nil
		},
	}
	injectedTr, err := newTransport(cfg, transportOptions{Client: custom})
	if err != nil {
		t.Fatalf("newTransport injected: %v", err)
	}
	injected := injectedTr.clientFor(source)
	if injected == custom {
		t.Fatal("injected client was mutated instead of shallow copied")
	}
	if injected.Timeout != 2*time.Second || injected.CheckRedirect == nil {
		t.Fatalf("injected clone timeout=%v redirect=%v, want preserved timeout and guard", injected.Timeout, injected.CheckRedirect != nil)
	}
	badReq := registryRedirectReq(t, "https://evil.example.com/index.json")
	if err := injected.CheckRedirect(badReq, registryViaReq(t, source.URL)); !errors.Is(err, errUnsafeRegistryRedirect) {
		t.Fatalf("injected clone CheckRedirect cross-origin = %v, want rejection", err)
	}
	if prevCalls.Load() != 0 {
		t.Fatalf("injected caller CheckRedirect called on rejected redirect: %d", prevCalls.Load())
	}
	if len(badReq.Header) != 0 {
		t.Fatalf("injected clone rejected redirect retained headers: %v", badReq.Header)
	}
	goodReq := registryRedirectReq(t, "https://registry.example.com/next.json")
	if err := injected.CheckRedirect(goodReq, registryViaReq(t, source.URL)); err != nil {
		t.Fatalf("injected clone same-origin CheckRedirect = %v", err)
	}
	if prevCalls.Load() != 1 {
		t.Fatalf("injected caller CheckRedirect calls = %d, want 1", prevCalls.Load())
	}
	if goodReq.Header.Get("Authorization") != "Bearer "+registryTokenSentinel {
		t.Fatalf("injected clone same-origin Authorization = %q, want preserved", goodReq.Header.Get("Authorization"))
	}
}
