package egress

// #562：egress HTTP sink 默认重定向策略、签名头/负载保护与 3xx 失败分类回归测试。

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
	redirectSigningSecret  = "egress-signing-SECRET-562"
	redirectLocationSecret = "location-secret-562"
)

func redirectRequest562(t *testing.T, method, raw, body string) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, raw, reader)
	if err != nil {
		t.Fatalf("new request %q: %v", raw, err)
	}
	req.Header.Set(HeaderTimestamp, "1765627200")
	req.Header.Set(HeaderSignature, "sha256=signed-header-sentinel-562")
	req.Header.Set(HeaderEvent, "event.group_message")
	req.Header.Set(HeaderDelivery, "e1")
	req.Header.Set(HeaderSchema, "1")
	req.Header.Set("Content-Type", "application/json")
	return req
}

func assertNoRedirectLeak562(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		return
	}
	msg := err.Error()
	for _, secret := range append([]string{
		redirectSigningSecret,
		redirectLocationSecret,
		"signed-header-sentinel-562",
		"token=",
		"/steal",
	}, secrets...) {
		if secret != "" && strings.Contains(msg, secret) {
			t.Fatalf("redirect error leaked %q: %v", secret, err)
		}
	}
}

func TestHTTPDefaultClientRedirectPolicyMatrix562(t *testing.T) {
	client := newDefaultHTTPClient()
	if client.CheckRedirect == nil {
		t.Fatal("default egress HTTP client must enforce a redirect policy")
	}
	if client == http.DefaultClient {
		t.Fatal("default egress HTTP client must not be http.DefaultClient")
	}
	sink, err := NewHTTP(HTTPConfig{URL: "https://hook.example.com/start", Secret: redirectSigningSecret})
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close(context.Background()) })
	defaultClient, ok := sink.http.(*http.Client)
	if !ok || defaultClient == http.DefaultClient || defaultClient.CheckRedirect == nil || !sink.own {
		t.Fatalf("default sink client = %#v own=%v, want owned client with redirect policy", sink.http, sink.own)
	}

	allowed := []struct {
		name string
		from string
		to   string
	}{
		{"same-origin-https", "https://hook.example.com/start", "https://hook.example.com/next"},
		{"implicit-to-explicit-default-port", "https://hook.example.com/start", "https://hook.example.com:443/next"},
		{"explicit-to-implicit-default-port", "https://hook.example.com:443/start", "https://hook.example.com/next"},
		{"loopback-http-same-origin", "http://127.0.0.1:8080/start", "http://127.0.0.1:8080/next"},
		{"loopback-ipv6-same-origin", "http://[::1]:8080/start", "http://[::1]:8080/next"},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			via := redirectRequest562(t, http.MethodPost, tc.from, `{"signed":true}`)
			req := redirectRequest562(t, http.MethodPost, tc.to, `{"signed":true}`)
			if err := client.CheckRedirect(req, []*http.Request{via}); err != nil {
				t.Fatalf("CheckRedirect(%s -> %s) = %v, want nil", tc.from, tc.to, err)
			}
			for _, header := range []string{HeaderSignature, HeaderTimestamp, HeaderDelivery, HeaderSchema, HeaderEvent} {
				if got := req.Header.Get(header); got == "" {
					t.Fatalf("same-origin redirect dropped %s", header)
				}
			}
		})
	}

	rejected := []struct {
		name string
		from string
		to   string
	}{
		{"cross-host", "https://hook.example.com/start", "https://evil.example.com/next"},
		{"cross-subdomain", "https://hook.example.com/start", "https://sub.hook.example.com/next"},
		{"cross-port", "https://hook.example.com/start", "https://hook.example.com:8443/next"},
		{"https-downgrade", "https://hook.example.com/start", "http://hook.example.com/next"},
		{"https-downgrade-loopback", "https://127.0.0.1:8443/start", "http://127.0.0.1:8443/next"},
		{"https-to-non-loopback-http", "https://hook.example.com/start", "http://203.0.113.10/next"},
		{"http-to-https-scheme-change", "http://127.0.0.1:8080/start", "https://127.0.0.1:8080/next"},
		{"unsupported-ftp", "https://hook.example.com/start", "ftp://hook.example.com/next"},
		{"unsupported-file", "https://hook.example.com/start", "file:///etc/passwd"},
		{"url-userinfo", "https://hook.example.com/start", "https://user:pass@hook.example.com/next"},
		{"location-query-secret", "https://hook.example.com/start", "https://evil.example.com/next?token=" + redirectLocationSecret},
		{"loopback-ipv6-cross-port", "http://[::1]:8080/start", "http://[::1]:9090/next"},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			via := redirectRequest562(t, http.MethodPost, tc.from, `{"signed":true}`)
			req := redirectRequest562(t, http.MethodPost, tc.to, `{"signed":true}`)
			err := client.CheckRedirect(req, []*http.Request{via})
			if err == nil {
				t.Fatalf("CheckRedirect(%s -> %s) = nil, want rejection", tc.from, tc.to)
			}
			if !errors.Is(err, errEgressRedirect) {
				t.Fatalf("redirect error = %v, want errEgressRedirect", err)
			}
			assertNoRedirectLeak562(t, err, tc.from, tc.to)
			if len(req.Header) != 0 {
				t.Fatalf("rejected redirect retained headers: %v", req.Header)
			}
		})
	}

	t.Run("method-changing-redirect", func(t *testing.T) {
		via := redirectRequest562(t, http.MethodPost, "https://hook.example.com/start", `{"signed":true}`)
		req := redirectRequest562(t, http.MethodGet, "https://hook.example.com/next", "")
		err := client.CheckRedirect(req, []*http.Request{via})
		if err == nil || !errors.Is(err, errEgressRedirect) || !strings.Contains(err.Error(), "method-changing") {
			t.Fatalf("method-changing redirect error = %v, want method-changing rejection", err)
		}
		if len(req.Header) != 0 {
			t.Fatalf("method-changing redirect retained headers: %v", req.Header)
		}
	})
	t.Run("signed-body-dropped", func(t *testing.T) {
		via := redirectRequest562(t, http.MethodPost, "https://hook.example.com/start", `{"signed":true}`)
		req := redirectRequest562(t, http.MethodPost, "https://hook.example.com/next", "")
		err := client.CheckRedirect(req, []*http.Request{via})
		if err == nil || !errors.Is(err, errEgressRedirect) || !strings.Contains(err.Error(), "signed body") {
			t.Fatalf("body-dropping redirect error = %v, want signed body rejection", err)
		}
		if len(req.Header) != 0 {
			t.Fatalf("body-dropping redirect retained headers: %v", req.Header)
		}
	})
	t.Run("non-loopback-http-without-via", func(t *testing.T) {
		req := redirectRequest562(t, http.MethodPost, "http://203.0.113.10/hook", `{"signed":true}`)
		if err := client.CheckRedirect(req, nil); err == nil {
			t.Fatal("non-loopback plain HTTP redirect allowed")
		}
		if len(req.Header) != 0 {
			t.Fatalf("non-loopback redirect retained headers: %v", req.Header)
		}
	})
	t.Run("too-many-redirects", func(t *testing.T) {
		via := make([]*http.Request, 0, 10)
		for range 10 {
			via = append(via, redirectRequest562(t, http.MethodPost, "https://hook.example.com/step", `{"signed":true}`))
		}
		req := redirectRequest562(t, http.MethodPost, "https://hook.example.com/next", `{"signed":true}`)
		err := client.CheckRedirect(req, via)
		if err == nil || !errors.Is(err, errEgressRedirect) || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("10 prior hops error = %v, want too many redirects", err)
		}
		if len(req.Header) != 0 {
			t.Fatalf("too-many redirect retained headers: %v", req.Header)
		}
	})
	t.Run("max-hop-boundary-allowed", func(t *testing.T) {
		via := make([]*http.Request, 0, 9)
		for range 9 {
			via = append(via, redirectRequest562(t, http.MethodPost, "https://hook.example.com/step", `{"signed":true}`))
		}
		req := redirectRequest562(t, http.MethodPost, "https://hook.example.com/next", `{"signed":true}`)
		if err := client.CheckRedirect(req, via); err != nil {
			t.Fatalf("9 prior hops error = %v, want nil", err)
		}
	})
	t.Run("stale-origin-in-earlier-hop", func(t *testing.T) {
		via := []*http.Request{
			redirectRequest562(t, http.MethodPost, "https://hook.example.com/start", `{"signed":true}`),
			redirectRequest562(t, http.MethodPost, "https://evil.example.com/step", `{"signed":true}`),
		}
		req := redirectRequest562(t, http.MethodPost, "https://hook.example.com/next", `{"signed":true}`)
		if err := client.CheckRedirect(req, via); err == nil {
			t.Fatal("redirect chain that left origin earlier was allowed")
		}
		if len(req.Header) != 0 {
			t.Fatalf("stale-origin redirect retained headers: %v", req.Header)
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

func TestHTTPWebhookCrossOriginRedirectStatusesRejected562(t *testing.T) {
	statuses := []int{
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	}
	for _, status := range statuses {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var targetHits atomic.Int32
			var targetMu sync.Mutex
			var targetHeader http.Header
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetHits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				targetMu.Lock()
				targetHeader = r.Header.Clone()
				targetMu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(target.Close)

			var originHits atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				originHits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Location", target.URL+"/steal?token="+redirectLocationSecret)
				w.WriteHeader(status)
			}))
			t.Cleanup(origin.Close)

			sink, err := NewHTTP(HTTPConfig{
				URL:    origin.URL + "/hook",
				Secret: redirectSigningSecret,
				Now:    func() time.Time { return fixedEgressTestNow },
			})
			if err != nil {
				t.Fatalf("NewHTTP: %v", err)
			}
			t.Cleanup(func() { _ = sink.Close(context.Background()) })
			delivery := testDelivery(t, "e1")
			err = sink.Deliver(context.Background(), delivery)
			if err == nil {
				t.Fatalf("Deliver(%d cross-origin redirect) = nil, want failure", status)
			}
			var statusErr *StatusError
			if !errors.As(err, &statusErr) {
				t.Fatalf("Deliver error = %T %v, want *StatusError", err, err)
			}
			if statusErr.Code != status || !statusErr.Redirect {
				t.Fatalf("StatusError = %+v, want code=%d Redirect=true", statusErr, status)
			}
			if statusErr.Retryable() || IsRetryable(err) {
				t.Fatalf("rejected redirect %d must not be retryable: %v", status, err)
			}
			assertNoRedirectLeak562(t, err, target.URL, origin.URL)
			if got := originHits.Load(); got != 1 {
				t.Fatalf("origin hits = %d, want 1", got)
			}
			if got := targetHits.Load(); got != 0 {
				t.Fatalf("redirect target received %d requests, want 0", got)
			}
			targetMu.Lock()
			gotHeaders := targetHeader
			targetMu.Unlock()
			if len(gotHeaders) != 0 {
				t.Fatalf("redirect target received headers: %v", gotHeaders)
			}
		})
	}
}

func TestHTTPWebhookCrossOriginRedirectMetricsAndDLQ562(t *testing.T) {
	statuses := []int{
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	}
	for _, status := range statuses {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var targetHits atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetHits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(target.Close)

			var originHits atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				originHits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Location", target.URL+"/steal?token="+redirectLocationSecret)
				w.WriteHeader(status)
			}))
			t.Cleanup(origin.Close)

			d, dlq := newWebhookDispatcher(t, origin.URL+"/hook", redirectSigningSecret, 3)
			d.PublishEvent(context.Background(), testEvent("e1"))
			waitFor(t, "redirect failure outcome", func() bool {
				st := statsFor(d, "webhook")
				return st.Delivered+st.DLQ >= 1
			})
			st := statsFor(d, "webhook")
			if st.Delivered != 0 || st.Failed != 1 || st.DLQ != 1 || st.Dropped != 0 {
				t.Fatalf("redirect stats = %+v, want delivered=0 failed=1 dlq=1 dropped=0", st)
			}
			if got := originHits.Load(); got != 1 {
				t.Fatalf("origin hits = %d, want 1", got)
			}
			if got := targetHits.Load(); got != 0 {
				t.Fatalf("redirect target received %d requests, want 0", got)
			}
			records, err := dlq.List(context.Background(), "webhook")
			if err != nil {
				t.Fatalf("DLQ List: %v", err)
			}
			if len(records) != 1 {
				t.Fatalf("DLQ records = %+v, want 1", records)
			}
			rec := records[0]
			if rec.Status != status || rec.Attempts != 1 || rec.DeliveryID != "e1" {
				t.Fatalf("DLQ record = %+v, want status=%d attempts=1 delivery=e1", rec, status)
			}
			if !strings.Contains(rec.Reason, "redirect rejected") {
				t.Fatalf("DLQ reason = %q, want redirect rejection", rec.Reason)
			}
			for _, secret := range []string{redirectSigningSecret, redirectLocationSecret, target.URL, "token=", "/steal"} {
				if strings.Contains(rec.Reason, secret) {
					t.Fatalf("DLQ reason leaked %q: %s", secret, rec.Reason)
				}
			}
		})
	}
}

func TestHTTPWebhookSameOriginMethodChangingRedirectsRejected562(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var startHits atomic.Int32
			var finalHits atomic.Int32
			var finalMu sync.Mutex
			var finalMethod string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch r.URL.Path {
				case "/start":
					startHits.Add(1)
					w.Header().Set("Location", "/final")
					w.WriteHeader(status)
				case "/final":
					finalHits.Add(1)
					finalMu.Lock()
					finalMethod = r.Method
					finalMu.Unlock()
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)

			d, dlq := newWebhookDispatcher(t, server.URL+"/start", redirectSigningSecret, 3)
			d.PublishEvent(context.Background(), testEvent("e1"))
			waitFor(t, "method-changing redirect outcome", func() bool {
				st := statsFor(d, "webhook")
				return st.Delivered+st.DLQ >= 1
			})
			st := statsFor(d, "webhook")
			if st.Delivered != 0 || st.Failed != 1 || st.DLQ != 1 {
				t.Fatalf("method-changing redirect stats = %+v, want delivered=0 failed=1 dlq=1", st)
			}
			if got := startHits.Load(); got != 1 {
				t.Fatalf("start hits = %d, want 1", got)
			}
			if got := finalHits.Load(); got != 0 {
				t.Fatalf("bodyless GET reached /final %d times, want 0", got)
			}
			finalMu.Lock()
			method := finalMethod
			finalMu.Unlock()
			if method != "" {
				t.Fatalf("redirected /final observed method %q, want none", method)
			}
			records, err := dlq.List(context.Background(), "webhook")
			if err != nil {
				t.Fatalf("DLQ List: %v", err)
			}
			if len(records) != 1 || records[0].Status != status || records[0].Attempts != 1 {
				t.Fatalf("DLQ records = %+v, want one status=%d attempt", records, status)
			}
			if !strings.Contains(records[0].Reason, "redirect rejected") {
				t.Fatalf("DLQ reason = %q, want redirect rejection", records[0].Reason)
			}
		})
	}
}

func TestHTTPWebhookSameOrigin307And308PreserveSignedDelivery562(t *testing.T) {
	for _, tc := range []struct {
		status   int
		absolute bool
	}{
		{http.StatusTemporaryRedirect, false},
		{http.StatusPermanentRedirect, true},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			type captured struct {
				path   string
				method string
				body   []byte
				header http.Header
			}
			var mu sync.Mutex
			var requests []captured
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				requests = append(requests, captured{
					path:   r.URL.Path,
					method: r.Method,
					body:   append([]byte(nil), body...),
					header: r.Header.Clone(),
				})
				mu.Unlock()
				switch r.URL.Path {
				case "/start":
					location := "/final"
					if tc.absolute {
						location = server.URL + "/final"
					}
					w.Header().Set("Location", location)
					w.WriteHeader(tc.status)
				case "/final":
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)

			d, _ := newWebhookDispatcher(t, server.URL+"/start", redirectSigningSecret, 3)
			d.PublishEvent(context.Background(), testEvent("e1"))
			waitFor(t, "same-origin signed redirect outcome", func() bool {
				st := statsFor(d, "webhook")
				return st.Delivered+st.DLQ >= 1
			})
			st := statsFor(d, "webhook")
			if st.Delivered != 1 || st.Failed != 0 || st.DLQ != 0 {
				t.Fatalf("same-origin redirect stats = %+v, want delivered=1 failed=0 dlq=0", st)
			}
			delivery := testDelivery(t, "e1")
			mu.Lock()
			gotRequests := append([]captured(nil), requests...)
			mu.Unlock()
			if len(gotRequests) != 2 || gotRequests[0].path != "/start" || gotRequests[1].path != "/final" {
				t.Fatalf("request paths = %+v, want [/start /final]", gotRequests)
			}
			for i, req := range gotRequests {
				if req.method != http.MethodPost {
					t.Fatalf("redirect hop %d method = %q, want POST", i, req.method)
				}
				if string(req.body) != string(delivery.Body) {
					t.Fatalf("redirect hop %d body changed: got %q want %q", i, req.body, delivery.Body)
				}
				if err := VerifySignature(
					req.header.Get(HeaderSignature),
					req.header.Get(HeaderTimestamp),
					req.body,
					fixedEgressTestNow,
					time.Minute,
					redirectSigningSecret,
				); err != nil {
					t.Fatalf("redirect hop %d signature invalid: %v", i, err)
				}
				if got := req.header.Get(HeaderDelivery); got != "e1" {
					t.Fatalf("redirect hop %d delivery header = %q, want e1", i, got)
				}
				if got := req.header.Get(HeaderSchema); got != "1" {
					t.Fatalf("redirect hop %d schema header = %q, want 1", i, got)
				}
				if got := req.header.Get(HeaderEvent); got != "event.group_message" {
					t.Fatalf("redirect hop %d event header = %q", i, got)
				}
			}
			if got, want := gotRequests[0].header.Get(HeaderSignature), gotRequests[1].header.Get(HeaderSignature); got != want {
				t.Fatalf("same-origin redirect changed signature: %q -> %q", got, want)
			}
		})
	}
}

func TestHTTPWebhookDirect2xxWithDefaultRedirectPolicy562(t *testing.T) {
	var hits atomic.Int32
	var mu sync.Mutex
	var header http.Header
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		hits.Add(1)
		mu.Lock()
		header = r.Header.Clone()
		body = append([]byte(nil), raw...)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	d, _ := newWebhookDispatcher(t, server.URL+"/hook", redirectSigningSecret, 3)
	d.PublishEvent(context.Background(), testEvent("e1"))
	waitFor(t, "direct 2xx outcome", func() bool {
		st := statsFor(d, "webhook")
		return st.Delivered+st.DLQ >= 1
	})
	st := statsFor(d, "webhook")
	if st.Delivered != 1 || st.Failed != 0 || st.DLQ != 0 {
		t.Fatalf("direct 2xx stats = %+v, want delivered=1 failed=0 dlq=0", st)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("direct 2xx hits = %d, want 1", got)
	}
	mu.Lock()
	gotHeader := header
	gotBody := append([]byte(nil), body...)
	mu.Unlock()
	if err := VerifySignature(
		gotHeader.Get(HeaderSignature),
		gotHeader.Get(HeaderTimestamp),
		gotBody,
		fixedEgressTestNow,
		time.Minute,
		redirectSigningSecret,
	); err != nil {
		t.Fatalf("direct 2xx signature invalid: %v", err)
	}
}

func TestHTTPWebhookRedirectWithoutLocationIsFailure562(t *testing.T) {
	for _, status := range []int{
		http.StatusMultipleChoices,
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusNotModified,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(status)
			}))
			t.Cleanup(server.Close)

			d, dlq := newWebhookDispatcher(t, server.URL+"/hook", redirectSigningSecret, 2)
			d.PublishEvent(context.Background(), testEvent("e1"))
			waitFor(t, "no-Location redirect outcome", func() bool {
				st := statsFor(d, "webhook")
				return st.Delivered+st.DLQ >= 1
			})
			st := statsFor(d, "webhook")
			if st.Delivered != 0 || st.Failed != 1 || st.DLQ != 1 {
				t.Fatalf("no-Location stats = %+v, want delivered=0 failed=1 dlq=1", st)
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("no-Location hits = %d, want 1", got)
			}
			records, err := dlq.List(context.Background(), "webhook")
			if err != nil {
				t.Fatalf("DLQ List: %v", err)
			}
			if len(records) != 1 || records[0].Status != status || records[0].Attempts != 1 {
				t.Fatalf("DLQ records = %+v, want one status=%d attempt", records, status)
			}
			if !strings.Contains(records[0].Reason, "redirect rejected") {
				t.Fatalf("DLQ reason = %q, want redirect rejection", records[0].Reason)
			}
			assertNoRedirectLeak562(t, errors.New(records[0].Reason), server.URL)
		})
	}
}

func TestHTTPWebhookRedirectLoopRejectedBounded562(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Location", "/loop")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)

	d, dlq := newWebhookDispatcher(t, server.URL+"/loop", redirectSigningSecret, 3)
	d.PublishEvent(context.Background(), testEvent("e1"))
	waitFor(t, "redirect loop outcome", func() bool {
		st := statsFor(d, "webhook")
		return st.Delivered+st.DLQ >= 1
	})
	st := statsFor(d, "webhook")
	if st.Delivered != 0 || st.Failed != 1 || st.DLQ != 1 {
		t.Fatalf("redirect loop stats = %+v, want delivered=0 failed=1 dlq=1", st)
	}
	if got := hits.Load(); got != 10 {
		t.Fatalf("redirect loop requests = %d, want bounded at 10", got)
	}
	records, err := dlq.List(context.Background(), "webhook")
	if err != nil {
		t.Fatalf("DLQ List: %v", err)
	}
	if len(records) != 1 || records[0].Status != http.StatusTemporaryRedirect || records[0].Attempts != 1 {
		t.Fatalf("DLQ records = %+v, want one 307 attempt", records)
	}
	if !strings.Contains(records[0].Reason, "too many redirects") {
		t.Fatalf("DLQ reason = %q, want too many redirects", records[0].Reason)
	}
	assertNoRedirectLeak562(t, errors.New(records[0].Reason), server.URL)
}

func TestHTTPWebhookMalformedLocationRedactedAndRejected562(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Location", "://bad?token="+redirectLocationSecret)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(server.Close)

	d, dlq := newWebhookDispatcher(t, server.URL+"/hook", redirectSigningSecret, 3)
	d.PublishEvent(context.Background(), testEvent("e1"))
	waitFor(t, "malformed Location outcome", func() bool {
		st := statsFor(d, "webhook")
		return st.Delivered+st.DLQ >= 1
	})
	st := statsFor(d, "webhook")
	if st.Delivered != 0 || st.Failed != 1 || st.DLQ != 1 {
		t.Fatalf("malformed Location stats = %+v, want delivered=0 failed=1 dlq=1", st)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("malformed Location hits = %d, want 1", got)
	}
	records, err := dlq.List(context.Background(), "webhook")
	if err != nil {
		t.Fatalf("DLQ List: %v", err)
	}
	if len(records) != 1 || records[0].Attempts != 1 {
		t.Fatalf("DLQ records = %+v, want one permanent malformed Location record", records)
	}
	if !strings.Contains(records[0].Reason, "redirect rejected") || !strings.Contains(records[0].Reason, "malformed Location") {
		t.Fatalf("DLQ reason = %q, want malformed Location rejection", records[0].Reason)
	}
	assertNoRedirectLeak562(t, errors.New(records[0].Reason), server.URL)
}

func TestHTTPWebhookHTTPSDowngradeRedirectRejected562(t *testing.T) {
	var targetHits atomic.Int32
	var targetMu sync.Mutex
	var targetHeader http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		targetMu.Lock()
		targetHeader = r.Header.Clone()
		targetMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)

	var originHits atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Location", target.URL+"/steal?token="+redirectLocationSecret)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)

	client := origin.Client()
	client.CheckRedirect = checkEgressRedirect
	sink, err := NewHTTP(HTTPConfig{
		URL:    origin.URL + "/start",
		Secret: redirectSigningSecret,
		Client: client,
		Now:    func() time.Time { return fixedEgressTestNow },
	})
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close(context.Background()) })
	err = sink.Deliver(context.Background(), testDelivery(t, "e1"))
	if err == nil {
		t.Fatal("HTTPS downgrade redirect succeeded")
	}
	var statusErr *StatusError
	if !errors.As(err, &statusErr) || statusErr.Code != http.StatusTemporaryRedirect || !statusErr.Redirect {
		t.Fatalf("Deliver error = %T %v, want 307 StatusError redirect", err, err)
	}
	if !strings.Contains(err.Error(), "https downgrade") {
		t.Fatalf("Deliver error = %v, want https downgrade detail", err)
	}
	assertNoRedirectLeak562(t, err, origin.URL, target.URL)
	if got := originHits.Load(); got != 1 {
		t.Fatalf("origin hits = %d, want 1", got)
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("plaintext target received %d requests, want 0", got)
	}
	targetMu.Lock()
	gotHeader := targetHeader
	targetMu.Unlock()
	if len(gotHeader) != 0 {
		t.Fatalf("plaintext target received headers: %v", gotHeader)
	}
}

func TestHTTPInjectedClientRetainsCallerRedirectPolicy562(t *testing.T) {
	var targetHits atomic.Int32
	var targetMu sync.Mutex
	var targetMethod string
	var targetHeader http.Header
	var targetBody []byte
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		targetHits.Add(1)
		targetMu.Lock()
		targetMethod = r.Method
		targetHeader = r.Header.Clone()
		targetBody = append([]byte(nil), raw...)
		targetMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)

	var originHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Location", target.URL+"/redirected")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)

	var calls atomic.Int32
	custom := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		calls.Add(1)
		return nil
	}}
	sink, err := NewHTTP(HTTPConfig{
		URL:    origin.URL + "/start",
		Secret: redirectSigningSecret,
		Client: custom,
		Now:    func() time.Time { return fixedEgressTestNow },
	})
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	if sink.own || sink.http != HTTPDoer(custom) {
		t.Fatalf("injected client replaced or marked owned: own=%v http=%p", sink.own, sink.http)
	}
	delivery := testDelivery(t, "e1")
	if err := sink.Deliver(context.Background(), delivery); err != nil {
		t.Fatalf("Deliver with caller redirect policy: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("caller CheckRedirect calls = %d, want 1", got)
	}
	if got := originHits.Load(); got != 1 {
		t.Fatalf("origin hits = %d, want 1", got)
	}
	if got := targetHits.Load(); got != 1 {
		t.Fatalf("caller-approved target hits = %d, want 1", got)
	}
	targetMu.Lock()
	method, header, body := targetMethod, targetHeader, append([]byte(nil), targetBody...)
	targetMu.Unlock()
	if method != http.MethodPost {
		t.Fatalf("caller-approved redirect method = %q, want POST", method)
	}
	if string(body) != string(delivery.Body) {
		t.Fatalf("caller-approved redirect body changed")
	}
	if err := VerifySignature(
		header.Get(HeaderSignature),
		header.Get(HeaderTimestamp),
		body,
		fixedEgressTestNow,
		time.Minute,
		redirectSigningSecret,
	); err != nil {
		t.Fatalf("caller-approved redirect signature invalid: %v", err)
	}
}

func TestHTTPWebhookRedirectCancellationAndTimeout562(t *testing.T) {
	entered := make(chan struct{})
	var enteredOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Location", "/hang")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/hang":
			_, _ = io.Copy(io.Discard, r.Body)
			enteredOnce.Do(func() { close(entered) })
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	sink, err := NewHTTP(HTTPConfig{
		URL:    server.URL + "/start",
		Secret: redirectSigningSecret,
		Now:    func() time.Time { return fixedEgressTestNow },
	})
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close(context.Background()) })

	t.Run("cancel-during-redirect", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			result <- sink.Deliver(ctx, testDelivery(t, "cancel-1"))
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("redirect target was not reached")
		}
		cancel()
		select {
		case err := <-result:
			if err == nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled redirect Deliver = %v, want context.Canceled", err)
			}
			assertNoRedirectLeak562(t, err, server.URL)
		case <-time.After(2 * time.Second):
			t.Fatal("Deliver did not return promptly after cancellation")
		}
	})

	t.Run("timeout-during-redirect", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err := sink.Deliver(ctx, testDelivery(t, "timeout-1"))
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timed-out redirect Deliver = %v, want context.DeadlineExceeded", err)
		}
		assertNoRedirectLeak562(t, err, server.URL)
	})
}

func TestHTTPWebhookRedirectFailureDLQRequeueRecovery562(t *testing.T) {
	var redirecting atomic.Bool
	redirecting.Store(true)
	var directHits atomic.Int32
	var finalHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if redirecting.Load() {
			w.Header().Set("Location", "/final")
			w.WriteHeader(http.StatusFound)
			return
		}
		directHits.Add(1)
		if r.URL.Path == "/final" {
			finalHits.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	sub := testSubscription("webhook")
	sub.URL = server.URL + "/hook"
	sub.Secret = redirectSigningSecret
	sub.Timeout = 2 * time.Second
	sub.Retry = RetryPolicy{Max: 2, Backoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}
	cfg := Config{
		Enabled:       true,
		QueueSize:     8,
		Workers:       1,
		DropPolicy:    DropOldest,
		DLQDir:        dir,
		Subscriptions: []Subscription{sub},
	}
	openDispatcher := func() *Dispatcher {
		d, err := New(cfg, WithSinkFactory(func(sub Subscription) (Sink, error) {
			return NewHTTP(HTTPConfig{
				URL:    sub.URL,
				Secret: sub.Secret,
				Now:    func() time.Time { return fixedEgressTestNow },
			})
		}))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return d
	}
	first := openDispatcher()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = first.Close(ctx)
	})
	first.PublishEvent(context.Background(), testEvent("e1"))
	waitFor(t, "redirect failure dead letter", func() bool {
		st := statsFor(first, "webhook")
		return st.Delivered+st.DLQ >= 1
	})
	if st := statsFor(first, "webhook"); st.Delivered != 0 || st.Failed != 1 || st.DLQ != 1 {
		t.Fatalf("first dispatcher stats = %+v, want delivered=0 failed=1 dlq=1", st)
	}
	records, err := first.DLQ().List(context.Background(), "webhook")
	if err != nil {
		t.Fatalf("DLQ List: %v", err)
	}
	if len(records) != 1 || records[0].Status != http.StatusFound || records[0].Attempts != 1 {
		t.Fatalf("DLQ records = %+v, want one 302 attempt", records)
	}
	closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
	if err := first.Close(closeCtx); err != nil {
		cancelClose()
		t.Fatalf("Close first dispatcher: %v", err)
	}
	cancelClose()

	store, err := OpenDLQ(dir)
	if err != nil {
		t.Fatalf("OpenDLQ: %v", err)
	}
	if _, err := store.Requeue(context.Background(), "webhook", "e1"); err != nil {
		_ = store.Close()
		t.Fatalf("Requeue: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close DLQ: %v", err)
	}

	redirecting.Store(false)
	second := openDispatcher()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = second.Close(ctx)
	})
	waitFor(t, "requeued delivery after redirect fixed", func() bool {
		st := statsFor(second, "webhook")
		return st.Delivered+st.DLQ >= 1
	})
	if st := statsFor(second, "webhook"); st.Delivered != 1 || st.DLQ != 0 {
		t.Fatalf("recovery stats = %+v, want delivered=1 dlq=0", st)
	}
	if got := directHits.Load(); got != 1 {
		t.Fatalf("fixed endpoint direct hits = %d, want 1", got)
	}
	if got := finalHits.Load(); got != 0 {
		t.Fatalf("redirect target /final hits = %d, want 0", got)
	}
}
