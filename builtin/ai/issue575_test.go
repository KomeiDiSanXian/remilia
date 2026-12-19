package ai

// 回归 #575：对应修复的确定性回归测试。

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type anthropicRecordedBlock struct {
	Type      string           `json:"type"`
	Text      string           `json:"text,omitempty"`
	Thinking  string           `json:"thinking,omitempty"`
	Signature string           `json:"signature,omitempty"`
	Data      string           `json:"data,omitempty"`
	ID        string           `json:"id,omitempty"`
	Name      string           `json:"name,omitempty"`
	Input     jsonx.RawMessage `json:"input,omitempty"`
}

type anthropicRecordedMessage struct {
	Role    string                   `json:"role"`
	Content []anthropicRecordedBlock `json:"content"`
}

type anthropicRecordedRequest struct {
	Messages []anthropicRecordedMessage `json:"messages"`
}

func assistantBlocksFromRequest(t *testing.T, raw []byte) []anthropicRecordedBlock {
	t.Helper()
	var req anthropicRecordedRequest
	if err := jsonx.Unmarshal(raw, &req); err != nil {
		t.Fatalf("decode anthropic request: %v (%s)", err, raw)
	}
	for _, msg := range req.Messages {
		if msg.Role == "assistant" {
			return msg.Content
		}
	}
	t.Fatalf("assistant message missing in request: %s", raw)
	return nil
}

func TestAIAnthropicThinkingToolLoopReplaysSignedBlocks575(t *testing.T) {
	const (
		thinking  = "hidden 575 thought"
		signature = "sig-575-tool-loop-ABCDEF"
		redacted  = "encrypted-575-block"
		secretKey = "sk-ant-issue575-live-secret"
	)
	var (
		mu          sync.Mutex
		rawRequests [][]byte
		calls       atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		n := calls.Add(1)
		mu.Lock()
		rawRequests = append(rawRequests, raw)
		mu.Unlock()
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != secretKey {
			t.Errorf("unexpected request path/key: %s/%q", r.URL.Path, r.Header.Get("x-api-key"))
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{
				"id":"msg_575_tool","type":"message","role":"assistant","model":"claude-test",
				"content":[
					{"type":"thinking","thinking":"`+thinking+`","signature":"`+signature+`"},
					{"type":"redacted_thinking","data":"`+redacted+`"},
					{"type":"text","text":"calling lookup"},
					{"type":"tool_use","id":"toolu_575","name":"lookup","input":{"q":"value"}}
				],
				"stop_reason":"tool_use",
				"usage":{"input_tokens":20,"output_tokens":10}
			}`)
			return
		}
		_, _ = io.WriteString(w, `{
			"id":"msg_575_final","type":"message","role":"assistant","model":"claude-test",
			"content":[{"type":"text","text":"final after tool"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":30,"output_tokens":5}
		}`)
	}))
	t.Cleanup(server.Close)

	var toolRuns atomic.Int32
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider":         "anthropic",
		"base_url":         server.URL + "/v1",
		"api_key":          secretKey,
		"model":            "claude-test",
		"max_tokens":       16384,
		"reasoning_effort": "high",
		"stream":           false,
		"max_tool_rounds":  2,
		"session":          map[string]any{"enabled": true, "history_limit": 10},
	}, nil)
	if err := p.registry.Register(coreai.Tool{Name: "lookup", Permission: "ai.tool.lookup"}, coreai.ToolExecutorFunc(func(_ context.Context, args jsonx.RawMessage) (string, error) {
		toolRuns.Add(1)
		return "tool result for " + string(args), nil
	})); err != nil {
		t.Fatalf("Register tool: %v", err)
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.lookup")

	processEvent(t, eng, em, aiEvent("anthropic-thinking-tool-575", "g", "u", "/ai call the tool"))
	if calls.Load() != 2 {
		t.Fatalf("anthropic provider calls = %d, want 2 (tool round + final)", calls.Load())
	}
	if toolRuns.Load() != 1 {
		t.Fatalf("tool executions = %d, want 1", toolRuns.Load())
	}
	if !strings.Contains(em.text(), "final after tool") {
		t.Fatalf("reply = %q", em.text())
	}
	mu.Lock()
	if len(rawRequests) != 2 {
		mu.Unlock()
		t.Fatalf("recorded requests = %d, want 2", len(rawRequests))
	}
	secondRequest := append([]byte(nil), rawRequests[1]...)
	mu.Unlock()

	blocks := assistantBlocksFromRequest(t, secondRequest)
	if len(blocks) < 4 {
		t.Fatalf("second request assistant blocks = %+v", blocks)
	}
	if blocks[0].Type != "thinking" || blocks[0].Thinking != thinking || blocks[0].Signature != signature {
		t.Fatalf("replayed thinking block = %+v", blocks[0])
	}
	if blocks[1].Type != "redacted_thinking" || blocks[1].Data != redacted {
		t.Fatalf("replayed redacted block = %+v", blocks[1])
	}
	if blocks[2].Type != "text" || blocks[2].Text != "calling lookup" {
		t.Fatalf("replayed text block = %+v", blocks[2])
	}
	if blocks[3].Type != "tool_use" || blocks[3].ID != "toolu_575" || blocks[3].Name != "lookup" {
		t.Fatalf("replayed tool_use block = %+v", blocks[3])
	}

	reply := em.text()
	if strings.Contains(reply, signature) || strings.Contains(reply, redacted) {
		t.Fatalf("reply leaked thinking signature/data: %q", reply)
	}
	rec, err := p.Sessions().Load(context.Background(), "g")
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	for _, entry := range rec.Entries {
		if strings.Contains(entry.Content, signature) || strings.Contains(entry.Content, redacted) {
			t.Fatalf("session entry leaked thinking signature/data: %+v", entry)
		}
	}
}

func TestAIAnthropicStreamingThinkingToolLoopReplaysSignedBlocks575(t *testing.T) {
	const (
		thinking  = "stream thought 575"
		signature = "sig-575-stream-loop-XYZ"
		secretKey = "sk-ant-issue575-stream-secret"
	)
	var (
		mu          sync.Mutex
		rawRequests [][]byte
		calls       atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		n := calls.Add(1)
		mu.Lock()
		rawRequests = append(rawRequests, raw)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			sse := strings.Join([]string{
				"event: message_start",
				`data: {"type":"message_start","message":{"id":"msg_stream_tool_575","model":"claude-test","usage":{"input_tokens":15,"output_tokens":0}}}`,
				"",
				"event: content_block_start",
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
				"",
				"event: content_block_delta",
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"` + thinking + `"}}`,
				"",
				"event: content_block_delta",
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + signature[:8] + `"}}`,
				"",
				"event: content_block_delta",
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + signature[8:] + `"}}`,
				"",
				"event: content_block_stop",
				`data: {"type":"content_block_stop","index":0}`,
				"",
				"event: content_block_start",
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
				"",
				"event: content_block_delta",
				`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"stream tool"}}`,
				"",
				"event: content_block_stop",
				`data: {"type":"content_block_stop","index":1}`,
				"",
				"event: content_block_start",
				`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_stream_575","name":"lookup","input":{}}}`,
				"",
				"event: content_block_delta",
				`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"stream\"}"}}`,
				"",
				"event: content_block_stop",
				`data: {"type":"content_block_stop","index":2}`,
				"",
				"event: message_delta",
				`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}`,
				"",
				"event: message_stop",
				`data: {"type":"message_stop"}`,
				"",
				"",
			}, "\n")
			_, _ = io.WriteString(w, sse)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_stream_final_575","type":"message","role":"assistant","model":"claude-test",
			"content":[{"type":"text","text":"stream final answer"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":25,"output_tokens":4}
		}`)
	}))
	t.Cleanup(server.Close)

	var toolRuns atomic.Int32
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider":         "anthropic",
		"base_url":         server.URL + "/v1",
		"api_key":          secretKey,
		"model":            "claude-test",
		"max_tokens":       16384,
		"reasoning_effort": "high",
		"stream":           true,
		"max_tool_rounds":  2,
		"session":          map[string]any{"enabled": true, "history_limit": 10},
	}, map[string]any{"platform": fakePlatform{stream: true}})
	if err := p.registry.Register(coreai.Tool{Name: "lookup", Permission: "ai.tool.lookup"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		toolRuns.Add(1)
		return "stream tool result", nil
	})); err != nil {
		t.Fatalf("Register tool: %v", err)
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.lookup")

	processEvent(t, eng, em, aiEvent("anthropic-stream-thinking-tool-575", "g", "u", "/ai stream the tool"))
	if calls.Load() != 2 {
		t.Fatalf("anthropic provider calls = %d, want 2", calls.Load())
	}
	if toolRuns.Load() != 1 {
		t.Fatalf("tool executions = %d, want 1", toolRuns.Load())
	}
	if !strings.Contains(em.text(), "stream final answer") {
		t.Fatalf("reply = %q", em.text())
	}
	mu.Lock()
	if len(rawRequests) != 2 {
		mu.Unlock()
		t.Fatalf("recorded requests = %d, want 2", len(rawRequests))
	}
	secondRequest := append([]byte(nil), rawRequests[1]...)
	mu.Unlock()

	blocks := assistantBlocksFromRequest(t, secondRequest)
	if len(blocks) != 3 {
		t.Fatalf("second request assistant blocks = %+v, want thinking+text+tool_use", blocks)
	}
	if blocks[0].Type != "thinking" || blocks[0].Thinking != thinking || blocks[0].Signature != signature {
		t.Fatalf("replayed streaming thinking block = %+v", blocks[0])
	}
	if blocks[1].Type != "text" || blocks[1].Text != "stream tool" {
		t.Fatalf("replayed streaming text block = %+v", blocks[1])
	}
	if blocks[2].Type != "tool_use" || blocks[2].ID != "toolu_stream_575" {
		t.Fatalf("replayed streaming tool block = %+v", blocks[2])
	}
	if strings.Contains(em.text(), signature) {
		t.Fatalf("reply leaked streaming signature: %q", em.text())
	}
}

func TestAIAnthropicReasoningBudgetCapRejectedBeforeProvider575(t *testing.T) {
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider":         "anthropic",
		"base_url":         "http://127.0.0.1:1/v1",
		"api_key":          "sk-ant-issue575-cap-key",
		"model":            "claude-test",
		"max_tokens":       16384,
		"reasoning_effort": "high",
		"stream":           false,
		"session":          map[string]any{"enabled": true, "history_limit": 10},
	}, nil)
	provider := &usageProvider{}
	p.provider = provider
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("cap-enable", "g", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("cap-budget", "g", "admin", "/ai policy budget 1000"))
	em.reset()
	processEvent(t, eng, em, aiEvent("cap-request", "g", "u", "/ai hello cap"))
	calls, _ := provider.snapshot()
	if calls != 0 {
		t.Fatalf("provider calls = %d, want 0 (cap below thinking budget must reject before network)", calls)
	}
	reply := em.text()
	if !strings.Contains(reply, "预算不足") || !strings.Contains(reply, "推理预算") {
		t.Fatalf("cap rejection reply = %q", reply)
	}
	usage, err := p.Usage(context.Background(), "g")
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if usage.TokensUsed != 0 || usage.PendingCount != 0 {
		t.Fatalf("usage after rejected cap = %+v, want zero/zero", usage)
	}
	if p.metrics.budgetDenied.Load() < 1 {
		t.Fatalf("budget_denied metric = %d, want >=1", p.metrics.budgetDenied.Load())
	}
}
