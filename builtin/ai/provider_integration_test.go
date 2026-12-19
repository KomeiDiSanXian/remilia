package ai

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestAIOpenAIRetryDoesNotDuplicateToolExecution(t *testing.T) {
	const apiKey = "sk-openai-retry-secret"
	var (
		hits     atomic.Int32
		mu       sync.Mutex
		bodies   []string
		toolRuns atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"counter","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"total_tokens":3}}`)
		case 2:
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited","type":"rate_limit_error"}}`)
		default:
			_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"done after retry"},"finish_reason":"stop"}],"usage":{"total_tokens":5}}`)
		}
	}))
	t.Cleanup(server.Close)

	eng, _, em, p := startAIHost(t, map[string]any{
		"provider":        "openai",
		"base_url":        server.URL + "/v1",
		"api_key":         apiKey,
		"model":           "m",
		"stream":          false,
		"timeout":         "5s",
		"max_tool_rounds": 2,
		"retry": map[string]any{
			"max_attempts":    3,
			"base_delay":      "100ms",
			"max_delay":       "500ms",
			"max_retry_after": "5s",
		},
	}, nil)
	var (
		sleepMu sync.Mutex
		sleeps  []time.Duration
	)
	p.retryWait = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		sleepMu.Lock()
		sleeps = append(sleeps, d)
		sleepMu.Unlock()
		return nil
	}
	if err := p.registry.Register(coreai.Tool{Name: "counter"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		toolRuns.Add(1)
		return "tool-result", nil
	})); err != nil {
		t.Fatalf("Register tool: %v", err)
	}
	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("retry-tool", "g", "u", "/ai use counter"))

	if reply := em.text(); !strings.Contains(reply, "done after retry") {
		t.Fatalf("reply = %q", reply)
	}
	if toolRuns.Load() != 1 {
		t.Fatalf("tool executions = %d, want 1 (retry must not re-execute tool)", toolRuns.Load())
	}
	if count := len(audits); count != 1 || audits[0].Action != "ai.tool" || audits[0].Meta["status"] != "ok" {
		t.Fatalf("audits = %+v", audits)
	}
	if hits.Load() != 3 {
		t.Fatalf("provider HTTP hits = %d, want 3 (round1 + 429 + retry)", hits.Load())
	}
	sleepMu.Lock()
	gotSleeps := append([]time.Duration(nil), sleeps...)
	sleepMu.Unlock()
	if len(gotSleeps) != 1 || gotSleeps[0] != 2*time.Second {
		t.Fatalf("retry sleeps = %v, want [2s] honoring Retry-After", gotSleeps)
	}

	// 最后一次请求包含且仅包含一条工具结果消息，没有重复执行/重复回填。
	mu.Lock()
	lastBody := bodies[len(bodies)-1]
	mu.Unlock()
	var decoded struct {
		Messages []struct {
			Role       string           `json:"role"`
			Content    jsonx.RawMessage `json:"content"`
			ToolCallID string           `json:"tool_call_id"`
		} `json:"messages"`
	}
	if err := jsonx.Unmarshal([]byte(lastBody), &decoded); err != nil {
		t.Fatalf("decode last request: %v", err)
	}
	toolMessages := 0
	for _, msg := range decoded.Messages {
		if msg.Role == "tool" {
			toolMessages++
			if msg.ToolCallID != "call_1" || !strings.Contains(string(msg.Content), "tool-result") {
				t.Fatalf("tool message = %+v", msg)
			}
		}
	}
	if toolMessages != 1 {
		t.Fatalf("tool messages = %d, want 1: %+v", toolMessages, decoded.Messages)
	}
	if strings.Contains(lastBody, apiKey) {
		t.Fatalf("request body leaked api key? (header auth expected, body should not): %s", lastBody)
	}
}

func TestAIOpenAIRetryNonTransientAndFallback(t *testing.T) {
	t.Run("401 not retried and no fallback", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"bad key"}}`)
		}))
		t.Cleanup(server.Close)
		eng, _, em, p := startAIHost(t, map[string]any{
			"provider": "openai",
			"base_url": server.URL + "/v1",
			"api_key":  "sk-nontransient-secret",
			"model":    "m",
			"stream":   false,
			"retry": map[string]any{
				"max_attempts": 3, "base_delay": "10ms", "max_delay": "100ms", "max_retry_after": "1s",
			},
			"fallback": map[string]any{"provider": "echo"},
		}, nil)
		var sleeps atomic.Int32
		p.retryWait = func(context.Context, time.Duration) error {
			sleeps.Add(1)
			return nil
		}
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("nontransient", "g", "u", "/ai hello"))
		reply := em.text()
		if !strings.Contains(reply, "AI 调用失败") || strings.Contains(reply, "echo:") {
			t.Fatalf("reply = %q", reply)
		}
		if hits.Load() != 1 || sleeps.Load() != 0 {
			t.Fatalf("hits=%d sleeps=%d, want 1/0", hits.Load(), sleeps.Load())
		}
	})

	t.Run("transient failure falls back to echo", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"temporarily unavailable"}}`)
		}))
		t.Cleanup(server.Close)
		eng, _, em, p := startAIHost(t, map[string]any{
			"provider": "openai",
			"base_url": server.URL + "/v1",
			"api_key":  "sk-fallback-secret",
			"model":    "m",
			"stream":   false,
			"retry": map[string]any{
				"max_attempts": 2, "base_delay": "10ms", "max_delay": "100ms", "max_retry_after": "1s",
			},
			"fallback": map[string]any{"provider": "echo"},
		}, nil)
		var sleeps []time.Duration
		var mu sync.Mutex
		p.retryWait = func(ctx context.Context, d time.Duration) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			mu.Lock()
			sleeps = append(sleeps, d)
			mu.Unlock()
			return nil
		}
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("fallback-echo", "g", "u", "/ai fallback please"))
		if reply := em.text(); !strings.Contains(reply, "echo: fallback please") {
			t.Fatalf("fallback reply = %q", reply)
		}
		mu.Lock()
		got := append([]time.Duration(nil), sleeps...)
		mu.Unlock()
		if hits.Load() != 2 || len(got) != 1 || got[0] != 10*time.Millisecond {
			t.Fatalf("hits=%d sleeps=%v, want 2 and [10ms]", hits.Load(), got)
		}
	})
}

func TestAIStreamingOpenAIToolCallReasoningAndUnsupportedPlatformFallback(t *testing.T) {
	const apiKey = "sk-openai-stream-integration"
	var (
		hits     atomic.Int32
		mu       sync.Mutex
		bodies   []string
		toolRuns atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		n := hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"internal-thought-secret\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"counter\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"more-thinking\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"final \"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":9}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
	t.Cleanup(server.Close)
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider":          "openai",
		"base_url":          server.URL + "/v1",
		"api_key":           apiKey,
		"model":             "m",
		"stream":            true,
		"stream_tool_calls": true,
		"max_tool_rounds":   2,
		"retry":             map[string]any{"max_attempts": 1},
	}, map[string]any{"platform": fakePlatform{stream: true}})
	p.retryWait = func(context.Context, time.Duration) error { return nil }
	if err := p.registry.Register(coreai.Tool{Name: "counter"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		toolRuns.Add(1)
		return "tool-ok", nil
	})); err != nil {
		t.Fatalf("Register tool: %v", err)
	}
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("stream-tool", "g", "u", "/ai use tool"))

	if toolRuns.Load() != 1 {
		t.Fatalf("tool executions = %d, want 1", toolRuns.Load())
	}
	var final *event.Segment
	var finalSeen bool
	allText := em.text()
	for _, eff := range em.snapshot() {
		if eff.Message.Stream != nil && eff.Message.Stream.Final {
			finalSeen = true
			if len(eff.Message.Segments) > 0 {
				seg := eff.Message.Segments[0]
				final = &seg
			}
		}
	}
	if !finalSeen || final == nil || final.Text != "final answer" {
		t.Fatalf("final stream = %+v (seen=%v), all text = %q", final, finalSeen, allText)
	}
	if strings.Contains(allText, "internal-thought-secret") || strings.Contains(allText, "more-thinking") {
		t.Fatalf("reasoning leaked into platform reply: %q", allText)
	}
	if hits.Load() != 2 {
		t.Fatalf("provider hits = %d, want 2", hits.Load())
	}
	mu.Lock()
	secondBody := bodies[1]
	mu.Unlock()
	if !strings.Contains(secondBody, `"tool_call_id":"call_1"`) || !strings.Contains(secondBody, "tool-ok") {
		t.Fatalf("second streaming request missing tool result: %s", secondBody)
	}

	// 平台不支持流式：OpenAI 配置 stream=true 时退化为非流式 Chat，发送 stream=false。
	var fallbackHits atomic.Int32
	var fallbackBody atomic.Value
	fallbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		fallbackBody.Store(string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"fallback-openai"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(fallbackServer.Close)
	eng2, _, em2, _ := startAIHost(t, map[string]any{
		"provider": "openai",
		"base_url": fallbackServer.URL + "/v1",
		"api_key":  apiKey,
		"model":    "m",
		"stream":   true,
		"retry":    map[string]any{"max_attempts": 1},
	}, nil)
	grantPermission(t, eng2, em2, "u", permissionUse)
	processEvent(t, eng2, em2, aiEvent("no-stream-platform", "g", "u", "/ai hello"))
	if !strings.Contains(em2.text(), "fallback-openai") {
		t.Fatalf("fallback reply = %q", em2.text())
	}
	for _, eff := range em2.snapshot() {
		if eff.Message.Stream != nil {
			t.Fatalf("unsupported platform received stream effect: %+v", eff.Message.Stream)
		}
	}
	if fallbackHits.Load() != 1 {
		t.Fatalf("fallback server hits = %d, want 1", fallbackHits.Load())
	}
	raw, _ := fallbackBody.Load().(string)
	if strings.Contains(raw, `"stream":true`) {
		t.Fatalf("fallback request should be non-streaming: %s", raw)
	}
}

func TestAIMultimodalReferenceFlowAndToolResultMedia(t *testing.T) {
	makeMediaEvent := func(id, text string, seg event.Segment) event.Event {
		ev := aiEvent(id, "g", "u", text)
		ev.Segments = []event.Segment{{Type: event.SegmentText, Text: text}, seg}
		return ev
	}

	t.Run("openai url image reference", func(t *testing.T) {
		var hits atomic.Int32
		var body atomic.Value
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			body.Store(string(raw))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"seen"},"finish_reason":"stop"}]}`)
		}))
		t.Cleanup(server.Close)
		eng, _, em, _ := startAIHost(t, map[string]any{
			"provider": "openai", "base_url": server.URL + "/v1", "api_key": "sk-mm-url", "model": "m",
			"stream": false, "retry": map[string]any{"max_attempts": 1},
		}, nil)
		grantPermission(t, eng, em, "u", permissionUse)
		ev := makeMediaEvent("img-url", "/ai describe image", event.Segment{
			Type: event.SegmentImage, URL: "https://example.com/photo.png", MIME: "image/png",
			Name: "photo.png", MediaHash: strings.Repeat("a", 64), Size: 128,
		})
		processEvent(t, eng, em, ev)
		if reply := em.text(); !strings.Contains(reply, "seen") {
			t.Fatalf("reply = %q", reply)
		}
		raw, _ := body.Load().(string)
		if !strings.Contains(raw, `"type":"image_url"`) || !strings.Contains(raw, "https://example.com/photo.png") {
			t.Fatalf("openai multimodal request = %s", raw)
		}
		if strings.Contains(raw, `"data":"`) {
			t.Fatalf("openai request unexpectedly serialized raw data field: %s", raw)
		}
		if hits.Load() != 1 {
			t.Fatalf("hits = %d, want 1", hits.Load())
		}
	})

	t.Run("media cache reference resolves bytes ephemerally", func(t *testing.T) {
		store, err := media.Open(media.Config{Dir: t.TempDir()})
		if err != nil {
			t.Fatalf("media.Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		pngBytes := []byte("\x89PNG\r\n\x1a\nCACHE-IMAGE-BYTES")
		ref, err := store.Put(context.Background(), pngBytes, media.Meta{MIME: "image/png", Name: "cached.png"})
		if err != nil {
			t.Fatalf("media.Put: %v", err)
		}
		var hits atomic.Int32
		var body atomic.Value
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			body.Store(string(raw))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"cached seen"},"finish_reason":"stop"}]}`)
		}))
		t.Cleanup(server.Close)
		eng, _, em, _ := startAIHost(t, map[string]any{
			"provider": "openai", "base_url": server.URL + "/v1", "api_key": "sk-mm-cache", "model": "m",
			"stream": false, "retry": map[string]any{"max_attempts": 1},
		}, map[string]any{plugin.ServiceMedia: &media.Cache{Store: store}})
		grantPermission(t, eng, em, "u", permissionUse)
		ev := makeMediaEvent("img-cache", "/ai describe cached image", event.Segment{
			Type: event.SegmentImage, MediaHash: ref.Hash, MIME: "image/png",
		})
		processEvent(t, eng, em, ev)
		if reply := em.text(); !strings.Contains(reply, "cached seen") {
			t.Fatalf("reply = %q", reply)
		}
		raw, _ := body.Load().(string)
		wantData := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
		if !strings.Contains(raw, `"type":"image_url"`) || !strings.Contains(raw, wantData) {
			t.Fatalf("cached media request = %s, want data URL", raw)
		}
		if hits.Load() != 1 {
			t.Fatalf("hits = %d, want 1", hits.Load())
		}
	})

	t.Run("echo rejects multimodal input with typed error", func(t *testing.T) {
		eng, _, em, _ := startAIHost(t, map[string]any{
			"provider": "echo", "stream": false, "retry": map[string]any{"max_attempts": 1},
		}, nil)
		grantPermission(t, eng, em, "u", permissionUse)
		ev := makeMediaEvent("echo-img", "/ai describe", event.Segment{
			Type: event.SegmentImage, URL: "https://example.com/a.png", MIME: "image/png",
			MediaHash: strings.Repeat("b", 64),
		})
		processEvent(t, eng, em, ev)
		reply := em.text()
		if !strings.Contains(reply, "AI 调用失败") || !strings.Contains(reply, "multimodal_input") {
			t.Fatalf("echo multimodal reply = %q", reply)
		}
	})

	t.Run("oversize image rejected before provider request", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
		}))
		t.Cleanup(server.Close)
		eng, _, em, _ := startAIHost(t, map[string]any{
			"provider": "openai", "base_url": server.URL + "/v1", "api_key": "sk-mm-limit", "model": "m",
			"stream": false, "retry": map[string]any{"max_attempts": 1},
			"multimodal": map[string]any{"max_image_bytes": 64},
		}, nil)
		grantPermission(t, eng, em, "u", permissionUse)
		ev := makeMediaEvent("img-big", "/ai describe", event.Segment{
			Type: event.SegmentImage, URL: "https://example.com/big.png", MIME: "image/png",
			MediaHash: strings.Repeat("c", 64), Size: 128,
		})
		processEvent(t, eng, em, ev)
		reply := em.text()
		if !strings.Contains(reply, "AI 调用失败") || !strings.Contains(reply, "exceeds limit") {
			t.Fatalf("oversize reply = %q", reply)
		}
		if hits.Load() != 0 {
			t.Fatalf("oversize media reached provider %d times", hits.Load())
		}
	})

	t.Run("anthropic tool result image encoded via executor", func(t *testing.T) {
		var hits atomic.Int32
		var mu sync.Mutex
		var bodies []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(raw))
			mu.Unlock()
			n := hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = io.WriteString(w, `{"type":"message","role":"assistant","model":"m","content":[{"type":"tool_use","id":"toolu_1","name":"rich","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`)
				return
			}
			_, _ = io.WriteString(w, `{"type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"rich done"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		}))
		t.Cleanup(server.Close)
		eng, _, em, p := startAIHost(t, map[string]any{
			"provider": "anthropic", "base_url": server.URL + "/v1", "api_key": "sk-ant-tool-media", "model": "m",
			"stream": false, "max_tool_rounds": 2, "retry": map[string]any{"max_attempts": 1},
		}, nil)
		rich := &richToolExecutor{result: coreai.ToolResult{
			Content: "see image",
			Parts: []coreai.ContentPart{{
				Type: coreai.PartImage, URL: "https://example.com/tool.png", MIME: "image/png", MediaHash: strings.Repeat("d", 64),
			}},
		}}
		if err := p.registry.Register(coreai.Tool{Name: "rich"}, rich); err != nil {
			t.Fatalf("Register rich tool: %v", err)
		}
		var audits []plugin.AuditRecord
		p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("rich-tool", "g", "u", "/ai use rich"))
		if reply := em.text(); !strings.Contains(reply, "rich done") {
			t.Fatalf("reply = %q", reply)
		}
		if rich.calls.Load() != 1 || len(audits) != 1 || audits[0].Meta["status"] != "ok" {
			t.Fatalf("rich calls=%d audits=%+v", rich.calls.Load(), audits)
		}
		mu.Lock()
		second := bodies[len(bodies)-1]
		mu.Unlock()
		for _, want := range []string{`"type":"tool_result"`, `"type":"image"`, `"type":"url"`, "https://example.com/tool.png", "see image"} {
			if !strings.Contains(second, want) {
				t.Fatalf("anthropic tool result request missing %q: %s", want, second)
			}
		}
	})
}

type richToolExecutor struct {
	calls  atomic.Int32
	result coreai.ToolResult
}

func (e *richToolExecutor) Execute(ctx context.Context, args jsonx.RawMessage) (string, error) {
	result, err := e.ExecuteResult(ctx, args)
	return result.Content, err
}

func (e *richToolExecutor) ExecuteResult(context.Context, jsonx.RawMessage) (coreai.ToolResult, error) {
	e.calls.Add(1)
	return e.result, nil
}

func TestAIProviderErrorRedactsKeyPromptAcrossReplyLogsStatusAndAudit(t *testing.T) {
	const apiKey = "sk-integration-redact-sentinel"
	const prompt = "PROMPT-SENTINEL-INTEGRATION-12345"
	var seenAuth atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid key `+apiKey+` header `+r.Header.Get("Authorization")+` prompt `+prompt+`"}}`)
	}))
	t.Cleanup(server.Close)
	eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
		"provider": "openai",
		"base_url": server.URL + "/v1",
		"api_key":  apiKey,
		"model":    "m",
		"stream":   false,
		"retry":    map[string]any{"max_attempts": 1},
	}, nil)
	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("redact-provider", "g", "u", "/ai "+prompt))
	if got, _ := seenAuth.Load().(string); got != "Bearer "+apiKey {
		t.Fatalf("Authorization header = %q, want bearer key sent to configured endpoint", got)
	}
	reply := em.text()
	if !strings.Contains(reply, "AI 调用失败") || !strings.Contains(reply, "[REDACTED]") {
		t.Fatalf("reply = %q, want failure with redaction", reply)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("redact-status", "g", "admin", "/ai status"))
	statusReply := em.text()
	em.reset()
	processEvent(t, eng, em, aiEvent("redact-tools", "g", "admin", "/ai tools"))
	toolsReply := em.text()
	outputs := []string{reply, statusReply, toolsReply, logs.String()}
	for _, audit := range audits {
		outputs = append(outputs, audit.Content)
		for key, value := range audit.Meta {
			outputs = append(outputs, key+"="+value.(string))
		}
	}
	for _, text := range outputs {
		for _, forbidden := range []string{apiKey, prompt, "Bearer " + apiKey} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("output leaked %q: %q", forbidden, text)
			}
		}
	}
}
