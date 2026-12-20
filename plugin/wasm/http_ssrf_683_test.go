package wasm

// 回归 #683：对应缺陷的确定性回归测试。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func runHTTPFixture683(t *testing.T, name string, policy HTTPPolicy, extra Options, requests ...string) []hostCallOutcome {
	t.Helper()
	calls := make([]hostCallSpec, len(requests))
	for i, request := range requests {
		calls[i] = hostCallSpec{Function: HostHTTP, Request: request}
	}
	path, layouts := writeHostCallFixture(t, fixtureOptions{}, calls...)
	extra.HTTPPolicy = policy
	p, err := New(context.Background(), path, manifestWithCapabilities(name, plugin.ScopeAccount, plugin.CapabilityHTTP), extra)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if _, err := p.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	outcomes := make([]hostCallOutcome, len(layouts))
	for i, layout := range layouts {
		outcomes[i] = readHostCallOutcome(t, p, layout)
	}
	return outcomes
}

type recordingHTTPDialer683 struct {
	mu     sync.Mutex
	addrs  []string
	target string
}

func (d *recordingHTTPDialer683) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	d.addrs = append(d.addrs, address)
	d.mu.Unlock()
	if d.target == "" {
		return nil, fmt.Errorf("unexpected dial to %s", address)
	}
	return (&net.Dialer{}).DialContext(ctx, network, d.target)
}

func (d *recordingHTTPDialer683) snapshot() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.addrs...)
}

func httpStatusOKServer683(t *testing.T, body string, closeConns bool, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		if closeConns {
			w.Header().Set("Connection", "close")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	})
	if closeConns {
		server := httptest.NewUnstartedServer(handler)
		server.Config.SetKeepAlivesEnabled(false)
		server.Start()
		t.Cleanup(server.Close)
		return server
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func TestHTTPSSRF683BlocksNonPublicResolvedAddressesByDefault(t *testing.T) {
	cases := []struct {
		name string
		addr string
	}{
		{"loopback-v4", "127.0.0.1"},
		{"loopback-v6", "::1"},
		{"rfc1918-10", "10.0.0.5"},
		{"rfc1918-172", "172.16.0.1"},
		{"rfc1918-192", "192.168.1.10"},
		{"cgnat", "100.64.0.1"},
		{"link-local-v4", "169.254.1.1"},
		{"link-local-v6", "fe80::1"},
		{"ula", "fd00::1"},
		{"mapped-v4-loopback", "::ffff:127.0.0.1"},
		{"mapped-v4-private", "::ffff:10.0.0.5"},
		{"metadata-aws", "169.254.169.254"},
		{"metadata-alibaba", "100.100.100.200"},
		{"metadata-aws-v6", "fd00:ec2::254"},
		{"unspecified", "0.0.0.0"},
		{"multicast", "224.0.0.1"},
		{"reserved", "240.0.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := netip.MustParseAddr(tc.addr)
			resolverCalls := 0
			resolver := func(context.Context, string) ([]netip.Addr, error) {
				resolverCalls++
				return []netip.Addr{addr}, nil
			}
			dialer := &recordingHTTPDialer683{}
			outcomes := runHTTPFixture683(t, "ssrf-private", HTTPPolicy{
				AllowedHosts:   []string{"rebind.test"},
				AllowedSchemes: []string{"http"},
				AllowedMethods: []string{"GET"},
			}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
				`{"method":"GET","url":"http://rebind.test:8080/latest/meta-data/"}`)
			herr := requireOutcomeError(t, outcomes[0], HostStatusDenied, HostErrDenied)
			if !errors.Is(newHostErrorForTest(t, outcomes[0]), ErrHostDenied) {
				t.Fatalf("denied host error does not unwrap ErrHostDenied: %+v", outcomes[0].Error)
			}
			if resolverCalls != 1 {
				t.Fatalf("resolver calls = %d, want 1", resolverCalls)
			}
			if got := dialer.snapshot(); len(got) != 0 {
				t.Fatalf("dialer called for blocked target: %v", got)
			}
			if strings.Contains(herr.Message, tc.addr) || strings.Contains(string(outcomes[0].Raw), tc.addr) {
				t.Fatalf("blocked response leaked target address %q: %s", tc.addr, outcomes[0].Raw)
			}
		})
	}
}

func TestHTTPSSRF683ResolvedLoopbackDoesNotReachLocalServer(t *testing.T) {
	var hits atomic.Int32
	server := httpStatusOKServer683(t, "internal-secret", false, &hits)
	serverURL := server.Listener.Addr().String()
	_, port, err := net.SplitHostPort(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	resolver := func(_ context.Context, host string) ([]netip.Addr, error) {
		if host != "rebind.test" {
			t.Fatalf("resolver host = %q, want rebind.test", host)
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	outcomes := runHTTPFixture683(t, "ssrf-local-server", HTTPPolicy{
		AllowedHosts:   []string{"rebind.test"},
		AllowedSchemes: []string{"http"},
		AllowedMethods: []string{"GET"},
	}, Options{HTTPResolver: resolver},
		fmt.Sprintf(`{"method":"GET","url":"http://rebind.test:%s/secret"}`, port))
	herr := requireOutcomeError(t, outcomes[0], HostStatusDenied, HostErrDenied)
	if strings.Contains(herr.Message, "127.0.0.1") || strings.Contains(string(outcomes[0].Raw), "127.0.0.1") {
		t.Fatalf("blocked response leaked loopback address: %s", outcomes[0].Raw)
	}
	if hits.Load() != 0 {
		t.Fatalf("local internal server received %d request(s), want 0", hits.Load())
	}
}

func TestHTTPSSRF683MixedDNSRecordsAndRebinding(t *testing.T) {
	public := netip.MustParseAddr("93.184.216.34")
	private := netip.MustParseAddr("10.0.0.5")
	for _, addrs := range [][]netip.Addr{{public, private}, {private, public}} {
		t.Run("mixed-"+addrs[0].String(), func(t *testing.T) {
			resolver := func(context.Context, string) ([]netip.Addr, error) { return addrs, nil }
			dialer := &recordingHTTPDialer683{}
			outcomes := runHTTPFixture683(t, "ssrf-mixed", HTTPPolicy{
				AllowedHosts:   []string{"api.test"},
				AllowedSchemes: []string{"http"},
				AllowedMethods: []string{"GET"},
			}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
				`{"method":"GET","url":"http://api.test:8080/x"}`)
			requireOutcomeError(t, outcomes[0], HostStatusDenied, HostErrDenied)
			if got := dialer.snapshot(); len(got) != 0 {
				t.Fatalf("mixed public/private DNS records dialed: %v", got)
			}
		})
	}

	t.Run("rebinding public-then-private revalidates and never reuses internal", func(t *testing.T) {
		var hits atomic.Int32
		server := httpStatusOKServer683(t, "ok", true, &hits)
		var resolverCalls atomic.Int32
		resolver := func(context.Context, string) ([]netip.Addr, error) {
			if resolverCalls.Add(1) == 1 {
				return []netip.Addr{public}, nil
			}
			return []netip.Addr{private}, nil
		}
		dialer := &recordingHTTPDialer683{target: server.Listener.Addr().String()}
		outcomes := runHTTPFixture683(t, "ssrf-rebind", HTTPPolicy{
			AllowedHosts:   []string{"api.test"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://api.test:8080/first"}`,
			`{"method":"GET","url":"http://api.test:8080/second"}`)
		first := requireOutcomeOK(t, outcomes[0])
		if first["status"] != float64(http.StatusOK) || first["body"] != "ok" {
			t.Fatalf("first public response = %+v", first)
		}
		requireOutcomeError(t, outcomes[1], HostStatusDenied, HostErrDenied)
		if hits.Load() != 1 {
			t.Fatalf("server hits after rebinding denial = %d, want 1", hits.Load())
		}
		addrs := dialer.snapshot()
		if len(addrs) != 1 || !strings.HasPrefix(addrs[0], public.String()+":") {
			t.Fatalf("dialed addresses = %v, want pinned public IP only", addrs)
		}
		if resolverCalls.Load() < 2 {
			t.Fatalf("resolver calls = %d, want revalidation on new connection", resolverCalls.Load())
		}
	})

	t.Run("recovery private-then-public fences next request safely", func(t *testing.T) {
		var hits atomic.Int32
		server := httpStatusOKServer683(t, "ok", true, &hits)
		var resolverCalls atomic.Int32
		resolver := func(context.Context, string) ([]netip.Addr, error) {
			if resolverCalls.Add(1) == 1 {
				return []netip.Addr{private}, nil
			}
			return []netip.Addr{public}, nil
		}
		dialer := &recordingHTTPDialer683{target: server.Listener.Addr().String()}
		outcomes := runHTTPFixture683(t, "ssrf-recover", HTTPPolicy{
			AllowedHosts:   []string{"api.test"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://api.test:8080/blocked"}`,
			`{"method":"GET","url":"http://api.test:8080/retry"}`)
		requireOutcomeError(t, outcomes[0], HostStatusDenied, HostErrDenied)
		second := requireOutcomeOK(t, outcomes[1])
		if second["status"] != float64(http.StatusOK) || second["body"] != "ok" {
			t.Fatalf("recovered public response = %+v", second)
		}
		if hits.Load() != 1 {
			t.Fatalf("server hits = %d, want 1", hits.Load())
		}
		addrs := dialer.snapshot()
		if len(addrs) != 1 || !strings.HasPrefix(addrs[0], public.String()+":") {
			t.Fatalf("dialed addresses = %v, want pinned public IP only", addrs)
		}
	})
}

func TestHTTPSSRF683LiteralIPHostsAndOptInPolicy(t *testing.T) {
	t.Run("literal loopback denied before client and resolver", func(t *testing.T) {
		resolverCalls := 0
		resolver := func(context.Context, string) ([]netip.Addr, error) {
			resolverCalls++
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		dialer := &recordingHTTPDialer683{}
		outcomes := runHTTPFixture683(t, "literal-loopback", HTTPPolicy{
			AllowedHosts:   []string{"127.0.0.1"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://127.0.0.1:8080/admin"}`)
		herr := requireOutcomeError(t, outcomes[0], HostStatusDenied, HostErrDenied)
		if dialed := dialer.snapshot(); len(dialed) != 0 {
			t.Fatalf("literal loopback dialed: %v", dialed)
		}
		if resolverCalls != 0 {
			t.Fatalf("literal loopback resolution calls = %d, want 0", resolverCalls)
		}
		if strings.Contains(herr.Message, "127.0.0.1") || strings.Contains(string(outcomes[0].Raw), "127.0.0.1") {
			t.Fatalf("literal loopback denial leaked address: %s", outcomes[0].Raw)
		}
	})

	t.Run("literal metadata and IPv6/mapped targets denied", func(t *testing.T) {
		cases := []struct {
			name        string
			allowHost   string
			url         string
			allowPrefix bool
		}{
			{"metadata-even-when-opted-in", "169.254.169.254", "http://169.254.169.254/latest/meta-data/", true},
			{"ipv6-ula", "[fd00::1]:8080", "http://[fd00::1]:8080/x", false},
			{"ipv6-loopback", "[::1]:8080", "http://[::1]:8080/x", false},
			{"mapped-loopback", "[::ffff:127.0.0.1]:8080", "http://[::ffff:127.0.0.1]:8080/x", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dialer := &recordingHTTPDialer683{}
				outcomes := runHTTPFixture683(t, "literal-denied", HTTPPolicy{
					AllowedHosts:         []string{tc.allowHost},
					AllowedSchemes:       []string{"http"},
					AllowedMethods:       []string{"GET"},
					AllowPrivateNetworks: tc.allowPrefix,
				}, Options{HTTPDialContext: dialer.DialContext},
					fmt.Sprintf(`{"method":"GET","url":%q}`, tc.url))
				requireOutcomeError(t, outcomes[0], HostStatusDenied, HostErrDenied)
				if got := dialer.snapshot(); len(got) != 0 {
					t.Fatalf("denied literal target dialed: %v", got)
				}
			})
		}
	})

	t.Run("literal public IP allowed and dialed as pinned IP", func(t *testing.T) {
		var hits atomic.Int32
		server := httpStatusOKServer683(t, "ok", false, &hits)
		dialer := &recordingHTTPDialer683{target: server.Listener.Addr().String()}
		outcomes := runHTTPFixture683(t, "literal-public", HTTPPolicy{
			AllowedHosts:   []string{"93.184.216.34:8080"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://93.184.216.34:8080/ok"}`)
		result := requireOutcomeOK(t, outcomes[0])
		if result["status"] != float64(http.StatusOK) || result["body"] != "ok" {
			t.Fatalf("public literal result = %+v", result)
		}
		addrs := dialer.snapshot()
		if len(addrs) != 1 || addrs[0] != "93.184.216.34:8080" {
			t.Fatalf("dialed addresses = %v, want [93.184.216.34:8080]", addrs)
		}
		if hits.Load() != 1 {
			t.Fatalf("server hits = %d, want 1", hits.Load())
		}
	})

	t.Run("hostname resolving to private allowed only with explicit opt-in", func(t *testing.T) {
		defaultDialer := &recordingHTTPDialer683{}
		resolver := func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		denied := runHTTPFixture683(t, "optin-default", HTTPPolicy{
			AllowedHosts:   []string{"private.test"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPResolver: resolver, HTTPDialContext: defaultDialer.DialContext},
			`{"method":"GET","url":"http://private.test:8080/ok"}`)
		requireOutcomeError(t, denied[0], HostStatusDenied, HostErrDenied)
		if got := defaultDialer.snapshot(); len(got) != 0 {
			t.Fatalf("default private target dialed: %v", got)
		}

		var hits atomic.Int32
		server := httpStatusOKServer683(t, "ok", false, &hits)
		dialer := &recordingHTTPDialer683{target: server.Listener.Addr().String()}
		allowed := runHTTPFixture683(t, "optin-private", HTTPPolicy{
			AllowedHosts:         []string{"private.test"},
			AllowedSchemes:       []string{"http"},
			AllowedMethods:       []string{"GET"},
			AllowPrivateNetworks: true,
		}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://private.test:8080/ok"}`)
		result := requireOutcomeOK(t, allowed[0])
		if result["status"] != float64(http.StatusOK) || result["body"] != "ok" {
			t.Fatalf("opt-in private result = %+v", result)
		}
		addrs := dialer.snapshot()
		if len(addrs) != 1 || addrs[0] != "127.0.0.1:8080" {
			t.Fatalf("opt-in private dialed addresses = %v, want [127.0.0.1:8080]", addrs)
		}
		if hits.Load() != 1 {
			t.Fatalf("server hits = %d, want 1", hits.Load())
		}
	})

	t.Run("metadata hostname still denied with private opt-in", func(t *testing.T) {
		resolver := func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		}
		dialer := &recordingHTTPDialer683{}
		outcomes := runHTTPFixture683(t, "optin-metadata", HTTPPolicy{
			AllowedHosts:         []string{"metadata.test"},
			AllowedSchemes:       []string{"http"},
			AllowedMethods:       []string{"GET"},
			AllowPrivateNetworks: true,
		}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://metadata.test/latest/meta-data/"}`)
		requireOutcomeError(t, outcomes[0], HostStatusDenied, HostErrDenied)
		if got := dialer.snapshot(); len(got) != 0 {
			t.Fatalf("metadata target dialed with opt-in: %v", got)
		}
	})
}

func TestHTTPSSRF683ResolverErrorsAndCancellation(t *testing.T) {
	t.Run("resolver error is sanitized unavailable", func(t *testing.T) {
		resolver := func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("lookup api.test on 10.0.0.53:53: server misbehaving")
		}
		dialer := &recordingHTTPDialer683{}
		outcomes := runHTTPFixture683(t, "ssrf-resolve-error", HTTPPolicy{
			AllowedHosts:   []string{"api.test"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://api.test:8080/x"}`)
		herr := requireOutcomeError(t, outcomes[0], HostStatusUnavailable, HostErrUnavailable)
		if !strings.Contains(herr.Message, "resolution failed") || strings.Contains(herr.Message, "10.0.0.53") ||
			strings.Contains(string(outcomes[0].Raw), "10.0.0.53") {
			t.Fatalf("resolver error leaked details: %+v raw=%s", herr, outcomes[0].Raw)
		}
		if got := dialer.snapshot(); len(got) != 0 {
			t.Fatalf("dialer called after resolver error: %v", got)
		}
	})

	t.Run("resolver cancellation deadline is typed timeout", func(t *testing.T) {
		resolver := func(ctx context.Context, _ string) ([]netip.Addr, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		dialer := &recordingHTTPDialer683{}
		outcomes := runHTTPFixture683(t, "ssrf-resolve-timeout", HTTPPolicy{
			AllowedHosts:   []string{"api.test"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
			Timeout:        20 * time.Millisecond,
		}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://api.test:8080/x"}`)
		requireOutcomeError(t, outcomes[0], HostStatusTimeout, HostErrTimeout)
		if got := dialer.snapshot(); len(got) != 0 {
			t.Fatalf("dialer called after resolver timeout: %v", got)
		}
	})
}

func TestHTTPSSRF683PublicPinnedDialPoolingAndConcurrency(t *testing.T) {
	public := netip.MustParseAddr("93.184.216.34")
	t.Run("sequential requests pin public IP and reuse validated connection", func(t *testing.T) {
		var hits atomic.Int32
		server := httpStatusOKServer683(t, "ok", false, &hits)
		var resolverCalls atomic.Int32
		resolver := func(context.Context, string) ([]netip.Addr, error) {
			resolverCalls.Add(1)
			return []netip.Addr{public}, nil
		}
		dialer := &recordingHTTPDialer683{target: server.Listener.Addr().String()}
		outcomes := runHTTPFixture683(t, "ssrf-pool", HTTPPolicy{
			AllowedHosts:   []string{"api.test"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://api.test:8080/one"}`,
			`{"method":"GET","url":"http://api.test:8080/two"}`)
		for i, outcome := range outcomes {
			result := requireOutcomeOK(t, outcome)
			if result["status"] != float64(http.StatusOK) || result["body"] != "ok" {
				t.Fatalf("response %d = %+v", i, result)
			}
		}
		if hits.Load() != 2 {
			t.Fatalf("server hits = %d, want 2", hits.Load())
		}
		if got := dialer.snapshot(); len(got) != 1 || got[0] != "93.184.216.34:8080" {
			t.Fatalf("dialed addresses = %v, want single pinned public IP", got)
		}
		if resolverCalls.Load() != 1 {
			t.Fatalf("resolver calls = %d, want 1 (validated connection reused)", resolverCalls.Load())
		}
	})

	t.Run("hostname case and trailing dot normalized before resolver", func(t *testing.T) {
		var hits atomic.Int32
		server := httpStatusOKServer683(t, "ok", false, &hits)
		var seenHost string
		resolver := func(_ context.Context, host string) ([]netip.Addr, error) {
			seenHost = host
			return []netip.Addr{public}, nil
		}
		dialer := &recordingHTTPDialer683{target: server.Listener.Addr().String()}
		outcomes := runHTTPFixture683(t, "ssrf-case", HTTPPolicy{
			AllowedHosts:   []string{"api.test"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPResolver: resolver, HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://API.TEST.:8080/ok"}`)
		result := requireOutcomeOK(t, outcomes[0])
		if result["status"] != float64(http.StatusOK) || result["body"] != "ok" {
			t.Fatalf("case/trailing-dot response = %+v", result)
		}
		if seenHost != "api.test" {
			t.Fatalf("resolver host = %q, want normalized api.test", seenHost)
		}
		if got := dialer.snapshot(); len(got) != 1 || got[0] != "93.184.216.34:8080" {
			t.Fatalf("dialed addresses = %v, want single pinned public IP", got)
		}
		if hits.Load() != 1 {
			t.Fatalf("server hits = %d, want 1", hits.Load())
		}
	})

	t.Run("concurrent validated requests are race free", func(t *testing.T) {
		var hits atomic.Int32
		server := httpStatusOKServer683(t, "ok", false, &hits)
		resolver := func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{public}, nil
		}
		dialer := &recordingHTTPDialer683{target: server.Listener.Addr().String()}
		client := newSafeHTTPClient(HTTPPolicy{
			AllowedHosts:   []string{"api.test"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, resolver, dialer.DialContext)
		t.Cleanup(client.CloseIdleConnections)
		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for range workers {
			wg.Go(func() {
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://api.test:8080/ok", nil)
				if err != nil {
					errs <- err
					return
				}
				resp, err := client.Do(req)
				if err != nil {
					errs <- err
					return
				}
				defer func() { _ = resp.Body.Close() }()
				_, _ = io.ReadAll(resp.Body)
				if resp.StatusCode != http.StatusOK {
					errs <- fmt.Errorf("status = %d", resp.StatusCode)
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent request: %v", err)
		}
		if hits.Load() != workers {
			t.Fatalf("server hits = %d, want %d", hits.Load(), workers)
		}
		for _, addr := range dialer.snapshot() {
			if !strings.HasPrefix(addr, public.String()+":") {
				t.Fatalf("concurrent dial used unpinned address %q", addr)
			}
		}
	})
}

func TestSafeHTTPDialerTypedTargetDenied683(t *testing.T) {
	dialCalls := 0
	d := &safeHTTPDialer{
		resolver: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("::ffff:169.254.169.254")}, nil
		},
		dial: func(context.Context, string, string) (net.Conn, error) {
			dialCalls++
			return nil, errors.New("must not dial")
		},
	}
	_, err := d.dialContext(context.Background(), "tcp", "metadata.test:80")
	if !errors.Is(err, ErrHTTPTargetDenied) || !errors.Is(err, ErrHostDenied) {
		t.Fatalf("dialContext err = %v, want ErrHTTPTargetDenied wrapping ErrHostDenied", err)
	}
	if strings.Contains(err.Error(), "169.254.169.254") {
		t.Fatalf("dialContext error leaked target address: %v", err)
	}
	if dialCalls != 0 {
		t.Fatalf("dial called %d times for denied target", dialCalls)
	}
}
