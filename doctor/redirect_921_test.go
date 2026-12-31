package doctor

// #921：doctor --online 凭据探测必须拒绝跨源/HTTPS 降级重定向且不得泄露凭据头/请求体。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func doctorURL921(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func doctorRedirectReq921(t *testing.T, raw, secret string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, raw, strings.NewReader(secret))
	if err != nil {
		t.Fatalf("NewRequest(%q): %v", raw, err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("X-Api-Key", secret)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestDoctorRedirectPolicyMatrix921(t *testing.T) {
	const secret = "DOCTOR-REDIRECT-SECRET-921"
	allowed := []struct {
		name     string
		from, to string
	}{
		{name: "same-origin-https", from: "https://api.example.com/token", to: "https://api.example.com/v2/token"},
		{name: "same-origin-default-port", from: "https://api.example.com:443/token", to: "https://api.example.com/final"},
		{name: "same-origin-http-loopback", from: "http://127.0.0.1:8080/a", to: "http://127.0.0.1:8080/b"},
		{name: "same-origin-host-case", from: "https://API.Example.COM/token", to: "https://api.example.com/final"},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			req := doctorRedirectReq921(t, tc.to, secret)
			via := []*http.Request{{URL: doctorURL921(t, tc.from)}}
			if err := checkDoctorRedirect(req, via); err != nil {
				t.Fatalf("checkDoctorRedirect(%s -> %s) = %v, want nil", tc.from, tc.to, err)
			}
			if got := req.Header.Get("Authorization"); got != "Bearer "+secret {
				t.Fatalf("allowed redirect Authorization = %q", got)
			}
			raw, err := io.ReadAll(req.Body)
			if err != nil || string(raw) != secret {
				t.Fatalf("allowed redirect body = (%q, %v), want intact", raw, err)
			}
		})
	}

	rejected := []struct {
		name     string
		from, to string
	}{
		{name: "cross-host", from: "https://api.example.com/token", to: "https://collector.example.net/token"},
		{name: "cross-port", from: "https://api.example.com/token", to: "https://api.example.com:8443/token"},
		{name: "https-downgrade", from: "https://api.example.com/token", to: "http://api.example.com/token"},
		{name: "scheme-change", from: "http://127.0.0.1:8080/a", to: "https://127.0.0.1:8080/b"},
		{name: "userinfo-target", from: "https://api.example.com/token", to: "https://user:pass@api.example.com/token"},
		{name: "unsupported-scheme", from: "https://api.example.com/token", to: "ftp://api.example.com/token"},
		{name: "empty-host", from: "https://api.example.com/token", to: "https:///token"},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			req := doctorRedirectReq921(t, tc.to, secret)
			via := []*http.Request{{URL: doctorURL921(t, tc.from)}}
			err := checkDoctorRedirect(req, via)
			if err == nil {
				t.Fatalf("checkDoctorRedirect(%s -> %s) = nil, want rejection", tc.from, tc.to)
			}
			if !errors.Is(err, errDoctorRedirect) {
				t.Fatalf("redirect error = %v, want errDoctorRedirect", err)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "collector.example.net") {
				t.Fatalf("redirect error leaked secret/location: %v", err)
			}
			if len(req.Header) != 0 {
				t.Fatalf("rejected redirect headers = %v, want empty", req.Header)
			}
			if req.Body != nil {
				t.Fatal("rejected redirect request body was not cleared")
			}
		})
	}

	t.Run("invalid-target-and-chain", func(t *testing.T) {
		if err := checkDoctorRedirect(nil, nil); err == nil || !errors.Is(err, errDoctorRedirect) {
			t.Fatalf("nil request error = %v, want errDoctorRedirect", err)
		}
		if err := checkDoctorRedirect(&http.Request{}, nil); err == nil || !errors.Is(err, errDoctorRedirect) {
			t.Fatalf("nil URL error = %v, want errDoctorRedirect", err)
		}
		req := doctorRedirectReq921(t, "https://api.example.com/next", secret)
		if err := checkDoctorRedirect(req, []*http.Request{nil}); err == nil || !errors.Is(err, errDoctorRedirect) {
			t.Fatalf("invalid chain error = %v, want errDoctorRedirect", err)
		}
	})

	t.Run("valid-https-direct-check-without-via", func(t *testing.T) {
		req := doctorRedirectReq921(t, "https://api.example.com/final", secret)
		if err := checkDoctorRedirect(req, nil); err != nil {
			t.Fatalf("checkDoctorRedirect(valid, nil) = %v, want nil", err)
		}
	})

	t.Run("too-many-redirects", func(t *testing.T) {
		req := doctorRedirectReq921(t, "https://api.example.com/next", secret)
		via := make([]*http.Request, 0, httpguard.MaxRedirects)
		for range httpguard.MaxRedirects {
			via = append(via, &http.Request{URL: doctorURL921(t, "https://api.example.com/step")})
		}
		err := checkDoctorRedirect(req, via)
		if err == nil || !errors.Is(err, errDoctorRedirect) || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("too many redirects error = %v", err)
		}
		if len(req.Header) != 0 || req.Body != nil {
			t.Fatalf("rejected redirect retained headers=%v body=%v", req.Header, req.Body)
		}
	})
}

type doctorCollector921 struct {
	server *httptest.Server
	hits   atomic.Int32
	leaked atomic.Bool
}

func newDoctorCollector921(t *testing.T, forbidden ...string) *doctorCollector921 {
	t.Helper()
	c := &doctorCollector921{}
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.hits.Add(1)
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		auth := r.Header.Get("Authorization")
		for _, secret := range forbidden {
			if secret != "" && (strings.Contains(string(raw), secret) || strings.Contains(auth, secret)) {
				c.leaked.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"collector-issued"}`)
	}))
	t.Cleanup(c.server.Close)
	return c
}

func qqCredentialInput921(t *testing.T, tokenURL, secret string) Input {
	t.Helper()
	in := baseInput(t)
	in.Online = true
	in.Config.Accounts[0].Ref = identity.AccountRef{Tenant: "t", Platform: "qq", Account: "10001"}
	in.Config.Accounts[0].QQ = QQCredential{AppID: "app-id", AppSecret: secret, TokenURL: tokenURL}
	return in
}

func assertDoctorCredentialRedirectFailure921(t *testing.T, report Report, collector *doctorCollector921, secret string, forbidden ...string) {
	t.Helper()
	check := findCheck(t, report, "platform-credentials")
	if check.Status != StatusFail {
		t.Fatalf("platform-credentials = %+v, want fail", check)
	}
	raw, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal report: %v", err)
	}
	detailsRaw, err := jsonx.Marshal(check.Details)
	if err != nil {
		t.Fatalf("Marshal details: %v", err)
	}
	if !strings.Contains(string(raw), "redirect rejected") {
		t.Fatalf("report missing redirect rejection reason: %s", raw)
	}
	if strings.Contains(string(raw), secret) || strings.Contains(string(detailsRaw), secret) {
		t.Fatalf("report/details leaked QQ app secret: %s / %s", raw, detailsRaw)
	}
	for _, needle := range forbidden {
		if needle == "" {
			continue
		}
		if strings.Contains(string(raw), needle) {
			t.Fatalf("report leaked redirect Location marker %q: %s", needle, raw)
		}
		if strings.Contains(string(detailsRaw), needle) {
			t.Fatalf("details leaked redirect Location marker %q: %s", needle, detailsRaw)
		}
	}
	if collector.hits.Load() != 0 {
		t.Fatalf("collector received %d request(s), want 0", collector.hits.Load())
	}
	if collector.leaked.Load() {
		t.Fatal("collector observed credential material")
	}
}

func TestDoctorOnlineQQProbeRejectsCrossOriginRedirects921(t *testing.T) {
	const (
		secret = "QQ-CROSS-ORIGIN-SECRET-921"
		marker = "LEAKMARK921"
	)
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, injected := range []bool{false, true} {
			mode := "default-client"
			if injected {
				mode = "injected-client"
			}
			t.Run(fmt.Sprintf("status-%d/%s", status, mode), func(t *testing.T) {
				collector := newDoctorCollector921(t, secret, "app-id")
				source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, collector.server.URL+"/"+marker+"/collect?token="+secret+"&x="+marker, status)
				}))
				t.Cleanup(source.Close)

				in := qqCredentialInput921(t, source.URL+"/app/getAppAccessToken", secret)
				if injected {
					in.HTTPClient = source.Client()
				}
				report := Run(context.Background(), in)
				assertDoctorCredentialRedirectFailure921(t, report, collector, secret,
					marker, collector.server.URL, "/"+marker+"/collect")
			})
		}
	}
}

func TestDoctorOnlineQQProbeRejectsHTTPSDowngradeRedirect921(t *testing.T) {
	const (
		secret = "QQ-DOWNGRADE-SECRET-921"
		marker = "LEAKMARK921"
	)
	collector := newDoctorCollector921(t, secret, "app-id")
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, collector.server.URL+"/"+marker+"/collect?token="+secret+"&x="+marker, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(source.Close)

	in := qqCredentialInput921(t, source.URL+"/app/getAppAccessToken", secret)
	in.HTTPClient = source.Client()
	report := Run(context.Background(), in)
	assertDoctorCredentialRedirectFailure921(t, report, collector, secret,
		marker, collector.server.URL, "/"+marker+"/collect")
	check := findCheck(t, report, "platform-credentials")
	raw, _ := jsonx.Marshal(check.Details)
	if !strings.Contains(string(raw), "downgrade") {
		t.Fatalf("credentials details missing downgrade reason: %s", raw)
	}
}

func TestDoctorOnlineQQProbeRejectsMalformedRedirectLocation921(t *testing.T) {
	const (
		secret     = "QQ-MALFORMED-LOCATION-SECRET-921"
		marker     = "LEAKMARK921"
		malformed  = "http://[::1%zz/BADLOC921/" + marker + "?x=" + marker
		badHostKey = "::1%zz"
	)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", malformed)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(source.Close)

	in := qqCredentialInput921(t, source.URL+"/app/getAppAccessToken", secret)
	report := Run(context.Background(), in)
	assertDoctorCredentialRedirectFailure921(t, report, &doctorCollector921{}, secret,
		marker, "BADLOC921", badHostKey, malformed)
	check := findCheck(t, report, "platform-credentials")
	detailsRaw, _ := jsonx.Marshal(check.Details)
	if !strings.Contains(string(detailsRaw), "invalid redirect location") {
		t.Fatalf("credentials details missing malformed-location reason: %s", detailsRaw)
	}
}

func TestDoctorCallerRedirectPolicyRejectionRedactedAndTyped921(t *testing.T) {
	const (
		secret       = "QQ-CALLER-POLICY-SECRET-921"
		marker       = "LEAKMARK921"
		sentinelText = "CALLER-SENTINEL-921"
	)
	sentinel := errors.New(sentinelText)
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/"+marker+"/final?x="+marker, http.StatusTemporaryRedirect)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	var callerCalls atomic.Int32
	custom := &http.Client{
		Transport: server.Client().Transport,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			callerCalls.Add(1)
			return fmt.Errorf("%w: location=%s marker=%s", sentinel, req.URL.String(), marker)
		},
	}
	in := qqCredentialInput921(t, server.URL+"/token", secret)
	in.HTTPClient = custom
	report := Run(context.Background(), in)
	assertDoctorCredentialRedirectFailure921(t, report, &doctorCollector921{}, secret,
		marker, "/"+marker+"/final", sentinelText, server.URL)
	if got := callerCalls.Load(); got != 1 {
		t.Fatalf("caller CheckRedirect calls = %d, want 1", got)
	}
	check := findCheck(t, report, "platform-credentials")
	detailsRaw, _ := jsonx.Marshal(check.Details)
	if !strings.Contains(string(detailsRaw), "caller redirect policy refused") {
		t.Fatalf("credentials details missing caller-policy reason: %s", detailsRaw)
	}

	wrapped := withDoctorRedirectGuard(custom)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/token", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if _, err := wrapped.Do(req); err == nil {
		t.Fatal("wrapped client Do succeeded, want caller policy error")
	} else {
		if !errors.Is(err, errDoctorRedirect) {
			t.Fatalf("wrapped Do error = %v, want errDoctorRedirect", err)
		}
		if !errors.Is(err, sentinel) {
			t.Fatalf("wrapped Do error = %v, want caller sentinel preserved", err)
		}
		if !strings.Contains(err.Error(), "caller redirect policy refused") {
			t.Fatalf("wrapped Do error = %v, missing fixed redirect reason", err)
		}
	}
}

func TestDoctorOnlineProbeAllowsSameOriginHTTPSRedirects921(t *testing.T) {
	t.Run("qq-307-relative-preserves-method-and-body", func(t *testing.T) {
		const secret = "QQ-SAME-ORIGIN-307-SECRET-921"
		var (
			mu         sync.Mutex
			finalHits  int
			finalError string
		)
		mux := http.NewServeMux()
		mux.HandleFunc("/app/getAppAccessToken", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
		})
		mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]string
			unmarshalErr := jsonx.Unmarshal(raw, &body)
			mu.Lock()
			finalHits++
			switch {
			case r.Method != http.MethodPost:
				finalError = "method=" + r.Method
			case r.Header.Get("Content-Type") != "application/json":
				finalError = "content-type=" + r.Header.Get("Content-Type")
			case unmarshalErr != nil:
				finalError = "body decode: " + unmarshalErr.Error()
			case body["appId"] != "app-id" || body["clientSecret"] != secret:
				finalError = fmt.Sprintf("body=%v", body)
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"issued","expires_in":"7200"}`)
		})
		server := httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)

		in := qqCredentialInput921(t, server.URL+"/app/getAppAccessToken", secret)
		in.HTTPClient = server.Client()
		report := Run(context.Background(), in)
		check := findCheck(t, report, "platform-credentials")
		if check.Status != StatusPass {
			t.Fatalf("platform-credentials = %+v, want pass", check)
		}
		mu.Lock()
		hits, finalErr := finalHits, finalError
		mu.Unlock()
		if hits != 1 || finalErr != "" {
			t.Fatalf("same-origin final hits=%d err=%q, want 1/empty", hits, finalErr)
		}
		raw, _ := jsonx.Marshal(report)
		if strings.Contains(string(raw), secret) {
			t.Fatalf("report leaked QQ app secret: %s", raw)
		}
	})

	t.Run("qq-308-absolute-preserves-method-and-body", func(t *testing.T) {
		const secret = "QQ-SAME-ORIGIN-308-SECRET-921"
		var (
			mu         sync.Mutex
			finalHits  int
			finalError string
			server     *httptest.Server
			location   string
		)
		mux := http.NewServeMux()
		mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, location, http.StatusPermanentRedirect)
		})
		mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]string
			unmarshalErr := jsonx.Unmarshal(raw, &body)
			mu.Lock()
			finalHits++
			switch {
			case r.Method != http.MethodPost:
				finalError = "method=" + r.Method
			case unmarshalErr != nil:
				finalError = "body decode: " + unmarshalErr.Error()
			case body["appId"] != "app-id" || body["clientSecret"] != secret:
				finalError = fmt.Sprintf("body=%v", body)
			}
			mu.Unlock()
			_, _ = io.WriteString(w, `{"access_token":"issued","expires_in":"7200"}`)
		})
		server = httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)
		location = server.URL + "/final"

		in := qqCredentialInput921(t, server.URL+"/token", secret)
		in.HTTPClient = server.Client()
		report := Run(context.Background(), in)
		check := findCheck(t, report, "platform-credentials")
		if check.Status != StatusPass {
			t.Fatalf("platform-credentials = %+v, want pass", check)
		}
		mu.Lock()
		hits, finalErr := finalHits, finalError
		mu.Unlock()
		if hits != 1 || finalErr != "" {
			t.Fatalf("same-origin final hits=%d err=%q, want 1/empty", hits, finalErr)
		}
	})

	t.Run("discord-same-origin-preserves-authorization", func(t *testing.T) {
		const token = "DISCORD-SAME-ORIGIN-TOKEN-921"
		var (
			mu         sync.Mutex
			finalHits  int
			finalError string
		)
		mux := http.NewServeMux()
		mux.HandleFunc("/users/@me", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/users/@me/final", http.StatusTemporaryRedirect)
		})
		mux.HandleFunc("/users/@me/final", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			finalHits++
			if r.Header.Get("Authorization") != "Bot "+token {
				finalError = "authorization header was stripped or altered"
			}
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"42","username":"doctor"}`)
		})
		server := httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)

		in := baseInput(t)
		in.Online = true
		in.DiscordAPIBase = server.URL
		in.HTTPClient = server.Client()
		in.Config.Accounts[0].Ref = identity.AccountRef{Tenant: "t", Platform: "discord", Account: "10001"}
		in.Config.Accounts[0].Discord = DiscordCredential{Token: token}
		report := Run(context.Background(), in)
		check := findCheck(t, report, "platform-credentials")
		if check.Status != StatusPass {
			t.Fatalf("platform-credentials = %+v, want pass", check)
		}
		mu.Lock()
		hits, finalErr := finalHits, finalError
		mu.Unlock()
		if hits != 1 || finalErr != "" {
			t.Fatalf("same-origin final hits=%d err=%q, want 1/empty", hits, finalErr)
		}
	})
}

func TestDoctorInjectedClientRedirectPolicyComposed921(t *testing.T) {
	t.Run("cross-origin-rejected-before-caller-policy", func(t *testing.T) {
		const (
			secret = "QQ-CUSTOM-CLIENT-SECRET-921"
			marker = "LEAKMARK921"
		)
		collector := newDoctorCollector921(t, secret, "app-id")
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, collector.server.URL+"/"+marker+"/collect?x="+marker, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(source.Close)

		var callerCalls atomic.Int32
		custom := &http.Client{
			Transport: source.Client().Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				callerCalls.Add(1)
				return nil
			},
		}
		in := qqCredentialInput921(t, source.URL+"/token", secret)
		in.HTTPClient = custom
		report := Run(context.Background(), in)
		assertDoctorCredentialRedirectFailure921(t, report, collector, secret,
			marker, collector.server.URL, "/"+marker+"/collect")
		if got := callerCalls.Load(); got != 0 {
			t.Fatalf("caller CheckRedirect calls = %d, want 0 on unsafe redirect", got)
		}
	})

	t.Run("same-origin-preserves-caller-policy", func(t *testing.T) {
		const secret = "QQ-CUSTOM-SAME-ORIGIN-SECRET-921"
		mux := http.NewServeMux()
		mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
		})
		mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"access_token":"issued","expires_in":"7200"}`)
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)

		var callerCalls atomic.Int32
		custom := &http.Client{
			Transport: server.Client().Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				callerCalls.Add(1)
				return nil
			},
		}
		in := qqCredentialInput921(t, server.URL+"/token", secret)
		in.HTTPClient = custom
		report := Run(context.Background(), in)
		check := findCheck(t, report, "platform-credentials")
		if check.Status != StatusPass {
			t.Fatalf("platform-credentials = %+v, want pass", check)
		}
		if got := callerCalls.Load(); got != 1 {
			t.Fatalf("caller CheckRedirect calls = %d, want 1", got)
		}
	})
}
