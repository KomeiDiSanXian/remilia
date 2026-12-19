package workflow

// #529：builtin workflow 插件未注入 HTTPClient 时的重定向/秘密头策略回归测试。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	pluginRedirectSecret      = "plugin-workflow-secret-SENTINEL-529"
	pluginRedirectAPIKey      = "plugin-workflow-api-key-SENTINEL-529"
	pluginRedirectLocation    = "plugin-workflow-location-secret-529"
	pluginRedirectSuccessBody = "plugin-same-origin-ok"
)

func TestWorkflowPluginDefaultHTTPClientRejectsUnsafeRedirectAndRedacts(t *testing.T) {
	var targetHits atomic.Int32
	var targetMu sync.Mutex
	var targetHeader http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		targetMu.Lock()
		targetHeader = r.Header.Clone()
		targetMu.Unlock()
		_, _ = io.WriteString(w, pluginRedirectSuccessBody)
	}))
	t.Cleanup(target.Close)
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/redirected?token="+pluginRedirectLocation, http.StatusFound)
	}))
	t.Cleanup(attacker.Close)

	cfg := buildConfig(
		map[string]any{
			"id":      "fetch",
			"trigger": triggerCommand("fetch"),
			"actions": listOf(map[string]any{
				"type":   "http",
				"url":    attacker.URL + "/start",
				"method": "GET",
				"headers": map[string]any{
					"Authorization": "Bearer secret://api_token",
					"X-Api-Key":     pluginRedirectAPIKey,
				},
			}),
		},
	)
	cfg["secrets"] = map[string]any{"api_token": pluginRedirectSecret}
	h := newHarness(t, harnessOptions{config: cfg, omitHTTPClient: true})
	if h.workflow == nil {
		t.Fatal("workflow plugin not loaded")
	}
	if err := processEvent(h, eventOf(event.KindGroupMessage, "/fetch")); err != nil {
		t.Fatalf("process: %v", err)
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("redirected target received %d requests, want 0", got)
	}
	targetMu.Lock()
	gotHeaders := targetHeader
	targetMu.Unlock()
	if gotHeaders.Get("Authorization") != "" || gotHeaders.Get("X-Api-Key") != "" {
		t.Fatalf("redirected target received secret headers: %v", gotHeaders)
	}
	records := h.audit.snapshot()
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
		t.Fatalf("marshal audit: %v", err)
	}
	deadRaw, err := jsonx.Marshal(h.workflow.DeadLetters())
	if err != nil {
		t.Fatalf("marshal dead letters: %v", err)
	}
	reportRaw, err := jsonx.Marshal(h.workflow.DryRunReport())
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	combined := string(auditRaw) + string(deadRaw) + string(reportRaw)
	for _, secret := range []string{pluginRedirectSecret, pluginRedirectAPIKey, pluginRedirectLocation} {
		if strings.Contains(combined, secret) {
			t.Fatalf("workflow redirect failure leaked %q: %s", secret, combined)
		}
	}
	if h.workflow.Stats().Failures["fetch"] != 1 {
		t.Fatalf("failures = %+v, want fetch=1", h.workflow.Stats().Failures)
	}
}

func TestWorkflowPluginDefaultHTTPClientAllowsSameOriginRedirect(t *testing.T) {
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
			_, _ = io.WriteString(w, pluginRedirectSuccessBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	cfg := buildConfig(
		map[string]any{
			"id":      "fetch",
			"trigger": triggerCommand("fetch"),
			"actions": listOf(map[string]any{
				"type":   "http",
				"url":    server.URL + "/start",
				"method": "GET",
				"headers": map[string]any{
					"Authorization": "Bearer secret://api_token",
					"X-Api-Key":     pluginRedirectAPIKey,
				},
			}),
		},
	)
	cfg["secrets"] = map[string]any{"api_token": pluginRedirectSecret}
	h := newHarness(t, harnessOptions{config: cfg, omitHTTPClient: true})
	if err := processEvent(h, eventOf(event.KindGroupMessage, "/fetch")); err != nil {
		t.Fatalf("process: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 2 || paths[0] != "/start" || paths[1] != "/final" {
		t.Fatalf("request paths = %v, want [/start /final]", paths)
	}
	for _, path := range []string{"/start", "/final"} {
		if got := headers[path].Get("Authorization"); got != "Bearer "+pluginRedirectSecret {
			t.Fatalf("%s Authorization = %q, want resolved secret", path, got)
		}
		if got := headers[path].Get("X-Api-Key"); got != pluginRedirectAPIKey {
			t.Fatalf("%s X-Api-Key = %q", path, got)
		}
	}
	if h.workflow.Stats().Failures["fetch"] != 0 || h.workflow.Stats().Runs["fetch"] != 1 {
		t.Fatalf("stats = %+v, want one successful run", h.workflow.Stats())
	}
}
