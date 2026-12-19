package workflow

// #529：workflow HTTP 动作默认客户端的重定向/秘密头策略回归测试。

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

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	workflowRedirectSecret    = "workflow-secret-SENTINEL-529"
	workflowRedirectAPIKey    = "workflow-api-key-SENTINEL-529"
	workflowRedirectCustom    = "workflow-custom-SENTINEL-529"
	workflowLocationSecret    = "workflow-location-secret-529"
	workflowSameOriginSuccess = "same-origin-workflow-ok"
)

type workflowRedirectAudit struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (a *workflowRedirectAudit) add(rec plugin.AuditRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.records = append(a.records, rec)
}

func (a *workflowRedirectAudit) snapshot() []plugin.AuditRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]plugin.AuditRecord(nil), a.records...)
}

func workflowVia(t *testing.T, raw string) []*http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatalf("new via request %q: %v", raw, err)
	}
	return []*http.Request{req}
}

func workflowRedirectReq(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, raw, strings.NewReader("payload"))
	if err != nil {
		t.Fatalf("new redirect request %q: %v", raw, err)
	}
	req.Header.Set("Authorization", "Bearer "+workflowRedirectSecret)
	req.Header.Set("X-Api-Key", workflowRedirectAPIKey)
	req.Header.Set("X-Custom", workflowRedirectCustom)
	req.Header.Set("Accept", "application/json")
	return req
}

func TestWorkflowDefaultHTTPClientAndRedirectPolicyMatrix(t *testing.T) {
	client := newDefaultWorkflowHTTPClient()
	if client.CheckRedirect == nil {
		t.Fatal("default workflow client must enforce a redirect policy")
	}
	if client == http.DefaultClient {
		t.Fatal("default workflow client must not be http.DefaultClient")
	}
	if client.Timeout <= 0 {
		t.Fatalf("default workflow client timeout = %s, want bounded", client.Timeout)
	}
	exec := NewExecutor(ExecutorConfig{})
	if got := exec.httpClient(); got == http.DefaultClient || got.CheckRedirect == nil || got.Timeout <= 0 {
		t.Fatalf("executor default client = %p (timeout=%s), want safe default", got, got.Timeout)
	}
	custom := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	injected := NewExecutor(ExecutorConfig{HTTPClient: func(service string) *http.Client {
		if service != "workflow" {
			t.Errorf("service = %q, want workflow", service)
		}
		return custom
	}})
	if injected.httpClient() != custom {
		t.Fatal("injected workflow HTTP client was replaced")
	}

	allowed := []struct {
		name string
		from string
		to   string
	}{
		{"same-origin-https", "https://example.com/hook", "https://example.com/next"},
		{"implicit-to-explicit-default-port", "https://example.com/hook", "https://example.com:443/next"},
		{"explicit-to-implicit-default-port", "https://example.com:443/hook", "https://example.com/next"},
		{"loopback-http-same-origin", "http://127.0.0.1:8080/hook", "http://127.0.0.1:8080/next"},
		{"loopback-ipv6-same-origin", "http://[::1]:8080/hook", "http://[::1]:8080/next"},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			req := workflowRedirectReq(t, tc.to)
			if err := checkWorkflowRedirect(req, workflowVia(t, tc.from)); err != nil {
				t.Fatalf("checkWorkflowRedirect(%s -> %s) = %v, want nil", tc.from, tc.to, err)
			}
			if got := req.Header.Get("Authorization"); got != "Bearer "+workflowRedirectSecret {
				t.Fatalf("same-origin Authorization = %q, want preserved", got)
			}
			if got := req.Header.Get("X-Api-Key"); got != workflowRedirectAPIKey {
				t.Fatalf("same-origin X-Api-Key = %q, want preserved", got)
			}
		})
	}
	rejected := []struct {
		name string
		from string
		to   string
	}{
		{"https-to-http-downgrade", "https://example.com/hook", "http://example.com/hook"},
		{"https-to-http-downgrade-loopback", "https://127.0.0.1:8443/hook", "http://127.0.0.1:8443/hook"},
		{"cross-host", "https://example.com/hook", "https://evil.example.com/hook"},
		{"cross-port", "https://example.com/hook", "https://example.com:8443/hook"},
		{"loopback-ipv6-cross-port", "http://[::1]:8080/hook", "http://[::1]:9090/hook"},
		{"unsupported-ftp", "https://example.com/hook", "ftp://example.com/hook"},
		{"unsupported-file", "https://example.com/hook", "file:///etc/passwd"},
		{"url-userinfo", "https://example.com/hook", "https://user:pass@example.com/hook"},
		{"http-non-loopback", "https://example.com/hook", "http://203.0.113.10/hook"},
		{"cross-origin-query-secret", "https://example.com/hook", "https://evil.example.com/hook?token=" + workflowLocationSecret},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			req := workflowRedirectReq(t, tc.to)
			err := checkWorkflowRedirect(req, workflowVia(t, tc.from))
			if err == nil {
				t.Fatalf("checkWorkflowRedirect(%s -> %s) = nil, want rejection", tc.from, tc.to)
			}
			if !errors.Is(err, errUnsafeURL) {
				t.Fatalf("redirect error = %v, want errUnsafeURL", err)
			}
			for _, secret := range []string{workflowRedirectSecret, workflowRedirectAPIKey, workflowRedirectCustom, workflowLocationSecret} {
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
		req := workflowRedirectReq(t, "http://example.com/hook")
		if err := checkWorkflowRedirect(req, nil); err == nil {
			t.Fatal("non-loopback plain HTTP redirect allowed")
		}
		if len(req.Header) != 0 {
			t.Fatalf("rejected redirect retained headers: %v", req.Header)
		}
	})
	t.Run("too-many-redirects", func(t *testing.T) {
		via := make([]*http.Request, 0, 10)
		for range 10 {
			via = append(via, workflowRedirectReq(t, "https://example.com/step"))
		}
		req := workflowRedirectReq(t, "https://example.com/next")
		err := checkWorkflowRedirect(req, via)
		if err == nil || !errors.Is(err, errUnsafeURL) || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("10 prior hops error = %v, want too many redirects", err)
		}
		if len(req.Header) != 0 {
			t.Fatalf("too-many redirect retained headers: %v", req.Header)
		}
	})
	t.Run("max-hop-boundary-allowed", func(t *testing.T) {
		via := make([]*http.Request, 0, 9)
		for range 9 {
			via = append(via, workflowRedirectReq(t, "https://example.com/step"))
		}
		req := workflowRedirectReq(t, "https://example.com/next")
		if err := checkWorkflowRedirect(req, via); err != nil {
			t.Fatalf("9 prior hops error = %v, want nil", err)
		}
	})
	t.Run("malformed-request", func(t *testing.T) {
		if err := checkWorkflowRedirect(nil, nil); err == nil {
			t.Fatal("nil redirect request allowed")
		}
		if err := checkWorkflowRedirect(&http.Request{}, nil); err == nil {
			t.Fatal("redirect request without URL allowed")
		}
	})
}

func workflowRedirectDoc(t *testing.T, action map[string]any, secrets map[string]any) *Document {
	t.Helper()
	raw := map[string]any{
		"version":     1,
		"dead_letter": true,
		"rules": []any{map[string]any{
			"id":      "http-redirect",
			"trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
			"actions": []any{action},
		}},
	}
	if secrets != nil {
		raw["secrets"] = secrets
	}
	return executorDoc(t, raw)
}

func workflowHTTPActionDoc(t *testing.T, actionURL, timeout string, secrets map[string]any) *Document {
	t.Helper()
	action := map[string]any{
		"type":   "http",
		"url":    actionURL,
		"method": "GET",
		"headers": map[string]any{
			"Authorization": "Bearer secret://api_token",
			"X-Api-Key":     workflowRedirectAPIKey,
			"X-Custom":      workflowRedirectCustom,
		},
	}
	if timeout != "" {
		action["timeout"] = timeout
	}
	return workflowRedirectDoc(t, action, secrets)
}

func workflowRunEvent(t *testing.T, exec *Executor, emit *testEmitter, dedup string) {
	t.Helper()
	ev := executorEvent(event.KindGroupMessage, "hi", dedup)
	if err := exec.ExecuteEvent(engine.NewContext(context.Background(), ev, emit)); err != nil {
		t.Fatalf("ExecuteEvent: %v", err)
	}
}

func TestWorkflowHTTPActionRejectsCrossOriginRedirectAndRedacts(t *testing.T) {
	var targetHits atomic.Int32
	var targetMu sync.Mutex
	var targetHeader http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		targetMu.Lock()
		targetHeader = r.Header.Clone()
		targetMu.Unlock()
		_, _ = io.WriteString(w, workflowSameOriginSuccess)
	}))
	t.Cleanup(target.Close)
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/redirected?token="+workflowLocationSecret, http.StatusFound)
	}))
	t.Cleanup(attacker.Close)

	doc := workflowHTTPActionDoc(t, attacker.URL+"/start", "", map[string]any{"api_token": workflowRedirectSecret})
	emit := &testEmitter{}
	audit := &workflowRedirectAudit{}
	exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Audit = audit.add })
	workflowRunEvent(t, exec, emit, "redirect-attack-529")

	if got := targetHits.Load(); got != 0 {
		t.Fatalf("redirected target received %d requests, want 0", got)
	}
	targetMu.Lock()
	gotHeaders := targetHeader
	targetMu.Unlock()
	if gotHeaders.Get("Authorization") != "" || gotHeaders.Get("X-Api-Key") != "" {
		t.Fatalf("redirected target received secret headers: %v", gotHeaders)
	}
	records := audit.snapshot()
	foundActionErr := false
	for _, rec := range records {
		if rec.Action == "workflow.action" && rec.Meta["action_type"] == "http" {
			if rec.Meta["status"] != "error" {
				t.Fatalf("http action audit status = %v, want error", rec.Meta["status"])
			}
			if msg, _ := rec.Meta["error"].(string); !strings.Contains(msg, "redirect") {
				t.Fatalf("http action audit error = %q, want redirect detail", msg)
			}
			foundActionErr = true
		}
	}
	if !foundActionErr {
		t.Fatalf("no failed http action audit record: %+v", records)
	}
	auditRaw, err := jsonx.Marshal(records)
	if err != nil {
		t.Fatalf("marshal audit records: %v", err)
	}
	deadRaw, err := jsonx.Marshal(exec.DeadLetters())
	if err != nil {
		t.Fatalf("marshal dead letters: %v", err)
	}
	reportRaw, err := jsonx.Marshal(exec.Report())
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	combined := string(auditRaw) + string(deadRaw) + string(reportRaw)
	for _, secret := range []string{workflowRedirectSecret, workflowRedirectAPIKey, workflowRedirectCustom, workflowLocationSecret} {
		if strings.Contains(combined, secret) {
			t.Fatalf("workflow redirect failure leaked %q: %s", secret, combined)
		}
	}
	if exec.Stats().Failures["http-redirect"] != 1 {
		t.Fatalf("rule failures = %+v, want http-redirect=1", exec.Stats().Failures)
	}
}

func TestWorkflowHTTPActionAllowsSameOriginRedirectWithHeaders(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	headers := make(map[string]http.Header)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		headers[r.URL.Path] = r.Header.Clone()
		mu.Unlock()
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			_, _ = io.WriteString(w, workflowSameOriginSuccess)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	doc := workflowHTTPActionDoc(t, server.URL+"/start", "", map[string]any{"api_token": workflowRedirectSecret})
	emit := &testEmitter{}
	audit := &workflowRedirectAudit{}
	exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Audit = audit.add })
	workflowRunEvent(t, exec, emit, "redirect-same-origin-529")

	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 2 || paths[0] != "/start" || paths[1] != "/final" {
		t.Fatalf("request paths = %v, want [/start /final]", paths)
	}
	for _, path := range []string{"/start", "/final"} {
		h := headers[path]
		if got := h.Get("Authorization"); got != "Bearer "+workflowRedirectSecret {
			t.Fatalf("%s Authorization = %q, want resolved secret", path, got)
		}
		if got := h.Get("X-Api-Key"); got != workflowRedirectAPIKey {
			t.Fatalf("%s X-Api-Key = %q", path, got)
		}
		if got := h.Get("X-Custom"); got != workflowRedirectCustom {
			t.Fatalf("%s X-Custom = %q", path, got)
		}
	}
	if exec.Stats().Failures["http-redirect"] != 0 || exec.Stats().Runs["http-redirect"] != 1 {
		t.Fatalf("stats = %+v, want one successful run", exec.Stats())
	}
	for _, rec := range audit.snapshot() {
		if rec.Action == "workflow.action" && rec.Meta["status"] != "ok" {
			t.Fatalf("unexpected action audit status: %+v", rec)
		}
	}
}

func TestWorkflowHTTPActionRejectsRedirectLoopAndMalformedLocation(t *testing.T) {
	t.Run("redirect-loop", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		t.Cleanup(server.Close)
		doc := workflowHTTPActionDoc(t, server.URL+"/loop", "", map[string]any{"api_token": workflowRedirectSecret})
		emit := &testEmitter{}
		audit := &workflowRedirectAudit{}
		exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Audit = audit.add })
		workflowRunEvent(t, exec, emit, "redirect-loop-529")
		if got := hits.Load(); got < 2 || got > 11 {
			t.Fatalf("redirect loop requests = %d, want bounded [2,11]", got)
		}
		raw, err := jsonx.Marshal(audit.snapshot())
		if err != nil {
			t.Fatalf("marshal audit: %v", err)
		}
		if !strings.Contains(string(raw), "too many redirects") {
			t.Fatalf("audit missing too many redirects: %s", raw)
		}
		if strings.Contains(string(raw), workflowRedirectSecret) {
			t.Fatalf("loop audit leaked secret: %s", raw)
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
		doc := workflowHTTPActionDoc(t, server.URL+"/start", "", map[string]any{"api_token": workflowRedirectSecret})
		emit := &testEmitter{}
		audit := &workflowRedirectAudit{}
		exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Audit = audit.add })
		workflowRunEvent(t, exec, emit, "malformed-location-529")
		if hits.Load() != 1 {
			t.Fatalf("malformed Location hits = %d, want 1", hits.Load())
		}
		if exec.Stats().Failures["http-redirect"] != 1 {
			t.Fatalf("failures = %+v, want http-redirect=1", exec.Stats().Failures)
		}
		raw, err := jsonx.Marshal(audit.snapshot())
		if err != nil {
			t.Fatalf("marshal audit: %v", err)
		}
		if strings.Contains(string(raw), workflowRedirectSecret) {
			t.Fatalf("malformed Location audit leaked secret: %s", raw)
		}
	})
}

func TestWorkflowHTTPActionRedirectTimeoutCancelsRequest(t *testing.T) {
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

	virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
	doc := workflowHTTPActionDoc(t, server.URL+"/start", "50ms", map[string]any{"api_token": workflowRedirectSecret})
	emit := &testEmitter{}
	audit := &workflowRedirectAudit{}
	exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) {
		cfg.Clock = virtual
		cfg.Audit = audit.add
	})
	done := make(chan error, 1)
	go func() {
		ev := executorEvent(event.KindGroupMessage, "hi", "redirect-timeout-529")
		done <- exec.ExecuteEvent(engine.NewContext(context.Background(), ev, emit))
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("redirect target was not reached")
	}
	if err := virtual.Advance(50 * time.Millisecond); err != nil {
		t.Fatalf("advance virtual clock: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ExecuteEvent after timeout = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ExecuteEvent did not return promptly after timeout")
	}
	foundTimeout := false
	for _, rec := range audit.snapshot() {
		if rec.Action == "workflow.action" && rec.Meta["action_type"] == "http" {
			if rec.Meta["status"] != "timeout" {
				t.Fatalf("timeout action status = %v, want timeout", rec.Meta["status"])
			}
			foundTimeout = true
		}
	}
	if !foundTimeout {
		t.Fatalf("no timeout action audit record: %+v", audit.snapshot())
	}
	raw, err := jsonx.Marshal(audit.snapshot())
	if err != nil {
		t.Fatalf("marshal audit: %v", err)
	}
	if strings.Contains(string(raw), workflowRedirectSecret) {
		t.Fatalf("timeout audit leaked secret: %s", raw)
	}
}

func TestWorkflowInjectedClientKeepsCallerRedirectPolicy(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, workflowSameOriginSuccess)
	}))
	t.Cleanup(target.Close)
	sourceServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/redirected", http.StatusFound)
	}))
	t.Cleanup(sourceServer.Close)

	var calls atomic.Int32
	custom := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		calls.Add(1)
		return nil
	}}
	doc := workflowHTTPActionDoc(t, sourceServer.URL+"/start", "", map[string]any{"api_token": workflowRedirectSecret})
	emit := &testEmitter{}
	exec := NewExecutor(ExecutorConfig{
		Store:      state.NewMemory(),
		Engine:     engine.New(),
		Emitter:    emit,
		Clock:      clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)),
		Account:    identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"},
		HTTPClient: func(service string) *http.Client { return custom },
	})
	if err := exec.Install(doc); err != nil {
		t.Fatalf("Install: %v", err)
	}
	workflowRunEvent(t, exec, emit, "injected-policy-529")
	if targetHits.Load() != 1 || calls.Load() != 1 {
		t.Fatalf("caller redirect policy not honored: targetHits=%d calls=%d", targetHits.Load(), calls.Load())
	}
	if exec.Stats().Failures["http-redirect"] != 0 {
		t.Fatalf("injected policy failures = %+v", exec.Stats().Failures)
	}
}
