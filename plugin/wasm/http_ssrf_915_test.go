package wasm

// 回归 #915：NAT64/6to4/Teredo/映射 IPv6 SSRF 分类与 bracketed IPv6 allowlist。

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func teredoAddr915(server, client netip.Addr) netip.Addr {
	s := server.Unmap().As4()
	c := client.Unmap().As4()
	var b [16]byte
	b[0], b[1] = 0x20, 0x01
	copy(b[4:8], s[:])
	b[12], b[13], b[14], b[15] = c[0]^0xff, c[1]^0xff, c[2]^0xff, c[3]^0xff
	return netip.AddrFrom16(b)
}

func localUseNAT64Addr915(ipv4 netip.Addr) netip.Addr {
	v4 := ipv4.Unmap().As4()
	var b [16]byte
	b[0], b[1], b[2], b[3], b[4], b[5] = 0x00, 0x64, 0xff, 0x9b, 0x00, 0x01
	// RFC 6052 /48 嵌入：IPv4 前 2 字节在 bits 48..63，u octet 在 bits 64..71，
	// IPv4 后 2 字节在 bits 72..87。
	b[6], b[7] = v4[0], v4[1]
	b[8] = 0
	b[9], b[10] = v4[2], v4[3]
	return netip.AddrFrom16(b)
}

func TestHTTPSSRFEmbeddedIPv6PolicyMatrix915(t *testing.T) {
	public := netip.MustParseAddr("93.184.216.34")
	metadata := netip.MustParseAddr("169.254.169.254")
	private := netip.MustParseAddr("10.0.0.5")

	cases := []struct {
		name        string
		addr        netip.Addr
		metadata    bool
		nonPublic   bool
		denyDefault bool
		allowOptIn  bool
	}{
		{name: "nat64-metadata", addr: netip.MustParseAddr("64:ff9b::a9fe:a9fe"), metadata: true, nonPublic: true, denyDefault: true, allowOptIn: false},
		{name: "nat64-private", addr: netip.MustParseAddr("64:ff9b::a00:1"), nonPublic: true, denyDefault: true, allowOptIn: true},
		{name: "nat64-loopback", addr: netip.MustParseAddr("64:ff9b::7f00:1"), nonPublic: true, denyDefault: true, allowOptIn: true},
		{name: "nat64-public", addr: netip.MustParseAddr("64:ff9b::5db8:d822"), allowOptIn: true},
		{name: "nat64-local-metadata", addr: localUseNAT64Addr915(metadata), metadata: true, nonPublic: true, denyDefault: true, allowOptIn: false},
		{name: "nat64-local-private", addr: localUseNAT64Addr915(private), nonPublic: true, denyDefault: true, allowOptIn: true},
		{name: "nat64-local-public", addr: localUseNAT64Addr915(public), nonPublic: true, denyDefault: true, allowOptIn: true},
		{name: "six-to-four-metadata", addr: netip.MustParseAddr("2002:a9fe:a9fe::"), metadata: true, nonPublic: true, denyDefault: true, allowOptIn: false},
		{name: "six-to-four-private", addr: netip.MustParseAddr("2002:a00:1::"), nonPublic: true, denyDefault: true, allowOptIn: true},
		{name: "six-to-four-public", addr: netip.MustParseAddr("2002:5db8:d822::"), allowOptIn: true},
		{name: "teredo-metadata", addr: teredoAddr915(public, metadata), metadata: true, nonPublic: true, denyDefault: true, allowOptIn: false},
		{name: "teredo-private", addr: teredoAddr915(public, private), nonPublic: true, denyDefault: true, allowOptIn: true},
		{name: "teredo-public", addr: teredoAddr915(public, public), allowOptIn: true},
		{name: "mapped-metadata", addr: netip.MustParseAddr("::ffff:169.254.169.254"), metadata: true, nonPublic: true, denyDefault: true, allowOptIn: false},
		{name: "mapped-private", addr: netip.MustParseAddr("::ffff:10.0.0.5"), nonPublic: true, denyDefault: true, allowOptIn: true},
		{name: "mapped-loopback", addr: netip.MustParseAddr("::ffff:127.0.0.1"), nonPublic: true, denyDefault: true, allowOptIn: true},
		{name: "mapped-public", addr: netip.MustParseAddr("::ffff:93.184.216.34"), allowOptIn: true},
		{name: "compat-metadata", addr: netip.MustParseAddr("::169.254.169.254"), metadata: true, nonPublic: true, denyDefault: true, allowOptIn: false},
		{name: "translated-metadata", addr: netip.MustParseAddr("::ffff:0:a9fe:a9fe"), metadata: true, nonPublic: true, denyDefault: true, allowOptIn: false},
		{name: "zone-scoped", addr: netip.MustParseAddr("fe80::1%eth0"), nonPublic: true, denyDefault: true, allowOptIn: false},
		{name: "public-v6", addr: netip.MustParseAddr("2606:4700:4700::1111"), allowOptIn: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isMetadataHTTPAddr(tc.addr); got != tc.metadata {
				t.Fatalf("isMetadataHTTPAddr(%s) = %v, want %v", tc.addr, got, tc.metadata)
			}
			if got := isNonPublicHTTPAddr(tc.addr); got != tc.nonPublic {
				t.Fatalf("isNonPublicHTTPAddr(%s) = %v, want %v", tc.addr, got, tc.nonPublic)
			}
			errDefault := validateHTTPTargetAddr(tc.addr, false)
			if tc.denyDefault {
				if !errors.Is(errDefault, ErrHTTPTargetDenied) || !errors.Is(errDefault, ErrHostDenied) {
					t.Fatalf("validateHTTPTargetAddr(%s, false) = %v, want ErrHTTPTargetDenied", tc.addr, errDefault)
				}
			} else if errDefault != nil {
				t.Fatalf("validateHTTPTargetAddr(%s, false) = %v, want allowed", tc.addr, errDefault)
			}
			errOptIn := validateHTTPTargetAddr(tc.addr, true)
			if tc.allowOptIn {
				if errOptIn != nil {
					t.Fatalf("validateHTTPTargetAddr(%s, true) = %v, want allowed", tc.addr, errOptIn)
				}
			} else if errOptIn == nil {
				t.Fatalf("validateHTTPTargetAddr(%s, true) = nil, want denied", tc.addr)
			}
		})
	}
}

func TestHTTPAllowlistBracketedIPv6Forms915(t *testing.T) {
	cases := []struct {
		name    string
		rawURL  string
		allowed []string
		want    bool
	}{
		{name: "bracketed-no-port", rawURL: "http://[64:ff9b::5db8:d822]/", allowed: []string{"[64:ff9b::5db8:d822]"}, want: true},
		{name: "bracketed-uppercase", rawURL: "http://[64:ff9b::5db8:d822]:8080/", allowed: []string{"[64:FF9B::5DB8:D822]"}, want: true},
		{name: "bracketed-host-any-port", rawURL: "http://[64:ff9b::5db8:d822]:8080/", allowed: []string{"[64:ff9b::5db8:d822]"}, want: true},
		{name: "bracketed-port-match", rawURL: "http://[64:ff9b::5db8:d822]:8080/", allowed: []string{"[64:ff9b::5db8:d822]:8080"}, want: true},
		{name: "bracketed-port-mismatch", rawURL: "http://[64:ff9b::5db8:d822]:8080/", allowed: []string{"[64:ff9b::5db8:d822]:443"}, want: false},
		{name: "unbracketed-ipv6", rawURL: "http://[64:ff9b::5db8:d822]:8080/", allowed: []string{"64:ff9b::5db8:d822"}, want: true},
		{name: "bracketed-metadata-allowlisted", rawURL: "http://[64:ff9b::a9fe:a9fe]:8080/", allowed: []string{"[64:ff9b::a9fe:a9fe]"}, want: true},
		{name: "wrong-address", rawURL: "http://[64:ff9b::5db8:d822]/", allowed: []string{"[::1]"}, want: false},
		{name: "hostname-case-dot", rawURL: "http://API.TEST.:8080/", allowed: []string{"api.test"}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := url.Parse(tc.rawURL)
			if err != nil {
				t.Fatalf("url.Parse: %v", err)
			}
			if got := hostAllowlisted(parsed, tc.allowed); got != tc.want {
				t.Fatalf("hostAllowlisted(%s, %v) = %v, want %v", tc.rawURL, tc.allowed, got, tc.want)
			}
		})
	}
	if err := ValidateOptions(Options{HTTPPolicy: HTTPPolicy{AllowedHosts: []string{"[64:ff9b::5db8:d822]"}}}); err != nil {
		t.Fatalf("ValidateOptions rejected bracketed IPv6 allowlist: %v", err)
	}
}

func TestHTTPSSRFEmbeddedIPv6AndBracketedAllowlistEndToEnd915(t *testing.T) {
	public := netip.MustParseAddr("93.184.216.34")

	t.Run("resolver embedded IPv6 targets denied before dial", func(t *testing.T) {
		targets := map[string]netip.Addr{
			"nat64.test":     netip.MustParseAddr("64:ff9b::a9fe:a9fe"),
			"natsixt.test":   localUseNAT64Addr915(netip.MustParseAddr("169.254.169.254")),
			"sixtofour.test": netip.MustParseAddr("2002:a00:1::"),
			"teredo.test":    teredoAddr915(public, netip.MustParseAddr("10.0.0.5")),
			"mapped.test":    netip.MustParseAddr("::ffff:169.254.169.254"),
			"scoped.test":    netip.MustParseAddr("fe80::1%eth0"),
		}
		hosts := make([]string, 0, len(targets))
		calls := make([]hostCallSpec, 0, len(targets))
		for host := range targets {
			hosts = append(hosts, host)
			calls = append(calls, hostCallSpec{
				Function: HostHTTP,
				Request:  fmt.Sprintf("{\"method\":\"GET\",\"url\":\"http://%s:8080/x\"}", host),
			})
		}
		resolver := func(_ context.Context, host string) ([]netip.Addr, error) {
			addr, ok := targets[host]
			if !ok {
				return nil, errors.New("unexpected host")
			}
			return []netip.Addr{addr}, nil
		}
		dialer := &recordingHTTPDialer683{}
		path, layouts := writeHostCallFixture(t, fixtureOptions{}, calls...)
		p, err := New(context.Background(), path,
			manifestWithCapabilities("embedded-ipv6-915", plugin.ScopeAccount, plugin.CapabilityHTTP),
			Options{
				HTTPPolicy: HTTPPolicy{
					AllowedHosts:   hosts,
					AllowedSchemes: []string{"http"},
					AllowedMethods: []string{"GET"},
				},
				HTTPResolver:    resolver,
				HTTPDialContext: dialer.DialContext,
			})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = p.Close() })
		if _, err := p.Handle(context.Background(), testEvent()); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		for i, layout := range layouts {
			out := readHostCallOutcome(t, p, layout)
			requireOutcomeError(t, out, HostStatusDenied, HostErrDenied)
			if strings.Contains(string(out.Raw), "10.0.0.5") || strings.Contains(string(out.Raw), "169.254.169.254") {
				t.Fatalf("denial %d leaked target address: %s", i, out.Raw)
			}
		}
		if got := dialer.snapshot(); len(got) != 0 {
			t.Fatalf("embedded IPv6 targets dialed: %v", got)
		}
	})

	t.Run("bracketed metadata allowlist matches then policy denies", func(t *testing.T) {
		dialer := &recordingHTTPDialer683{}
		outcomes := runHTTPFixture683(t, "bracketed-metadata-915", HTTPPolicy{
			AllowedHosts:   []string{"[64:ff9b::a9fe:a9fe]"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://[64:ff9b::a9fe:a9fe]:8080/latest/meta-data/"}`)
		herr := requireOutcomeError(t, outcomes[0], HostStatusDenied, HostErrDenied)
		if strings.Contains(herr.Message, "host is not allowlisted") {
			t.Fatalf("bracketed allowlist entry failed to match: %q", herr.Message)
		}
		if !strings.Contains(herr.Message, "target address") {
			t.Fatalf("denial message = %q, want network target policy denial", herr.Message)
		}
		if strings.Contains(string(outcomes[0].Raw), "64:ff9b::a9fe:a9fe") || strings.Contains(string(outcomes[0].Raw), "169.254.169.254") {
			t.Fatalf("denial leaked target: %s", outcomes[0].Raw)
		}
		if got := dialer.snapshot(); len(got) != 0 {
			t.Fatalf("metadata target dialed: %v", got)
		}
	})

	t.Run("public NAT64 literal with bracketed allowlist succeeds and pins target", func(t *testing.T) {
		server := httpStatusOKServer683(t, "ok", false, nil)
		dialer := &recordingHTTPDialer683{target: server.Listener.Addr().String()}
		outcomes := runHTTPFixture683(t, "bracketed-public-915", HTTPPolicy{
			AllowedHosts:   []string{"[64:ff9b::5db8:d822]"},
			AllowedSchemes: []string{"http"},
			AllowedMethods: []string{"GET"},
		}, Options{HTTPDialContext: dialer.DialContext},
			`{"method":"GET","url":"http://[64:ff9b::5db8:d822]:8080/ok"}`)
		result := requireOutcomeOK(t, outcomes[0])
		if result["status"] != float64(200) || result["body"] != "ok" {
			t.Fatalf("public NAT64 result = %+v", result)
		}
		addrs := dialer.snapshot()
		if len(addrs) != 1 || !strings.HasPrefix(addrs[0], "[64:ff9b::5db8:d822]:") {
			t.Fatalf("dialed addresses = %v, want pinned IPv6 NAT64 literal", addrs)
		}
	})
}
