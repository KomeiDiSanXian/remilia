package ai

// 回归 #575：对应修复的确定性回归测试。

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

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestAnthropicProviderThinkingBlocksPreservedAndReplayed575(t *testing.T) {
	const (
		thinking   = "step-by-step internal reasoning"
		signature  = "sig-issue575-abcdef"
		redacted   = "encrypted-thinking-data-575"
		apiKey     = "sk-ant-issue575-unused"
		toolCallID = "toolu_575_1"
	)
	var (
		mu       sync.Mutex
		requests []anthropicRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded anthropicRequest
		if err := jsonx.Unmarshal(raw, &decoded); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, decoded)
		n := len(requests)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{
				"id":"msg_575_1","type":"message","role":"assistant","model":"claude-test",
				"content":[
					{"type":"thinking","thinking":"`+thinking+`","signature":"`+signature+`"},
					{"type":"redacted_thinking","data":"`+redacted+`"},
					{"type":"text","text":"checking tool"},
					{"type":"tool_use","id":"`+toolCallID+`","name":"lookup","input":{"q":"x"}}
				],
				"stop_reason":"tool_use",
				"usage":{"input_tokens":10,"output_tokens":5}
			}`)
			return
		}
		_, _ = io.WriteString(w, `{
			"id":"msg_575_2","type":"message","role":"assistant","model":"claude-test",
			"content":[{"type":"text","text":"done"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":12,"output_tokens":3}
		}`)
	}))
	t.Cleanup(server.Close)

	provider, err := NewAnthropicProvider(AnthropicConfig{
		BaseURL: server.URL + "/v1",
		APIKey:  apiKey,
		Model:   "claude-test",
	})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	first, err := provider.Chat(context.Background(), Request{
		MaxTokens: 16384,
		Reasoning: &ReasoningConfig{Effort: "high"},
		Messages:  []Message{{Role: RoleUser, Content: "use the lookup tool"}},
	})
	if err != nil {
		t.Fatalf("first Chat: %v", err)
	}
	if first.Message.Content != "checking tool" || first.Message.Reasoning != thinking {
		t.Fatalf("first message = %+v", first.Message)
	}
	if len(first.Message.ThinkingBlocks) != 2 {
		t.Fatalf("thinking blocks = %+v", first.Message.ThinkingBlocks)
	}
	if first.Message.ThinkingBlocks[0].Type != "thinking" ||
		first.Message.ThinkingBlocks[0].Thinking != thinking ||
		first.Message.ThinkingBlocks[0].Signature != signature {
		t.Fatalf("thinking block = %+v", first.Message.ThinkingBlocks[0])
	}
	if first.Message.ThinkingBlocks[1].Type != "redacted_thinking" || first.Message.ThinkingBlocks[1].Data != redacted {
		t.Fatalf("redacted thinking block = %+v", first.Message.ThinkingBlocks[1])
	}
	if strings.Contains(first.Message.Content, signature) || strings.Contains(first.Message.Reasoning, signature) {
		t.Fatalf("signature leaked into visible/reasoning content: %+v", first.Message)
	}

	// 工具轮：把上一轮 assistant 消息（含签名 thinking 块）原样回传。
	nextReq := Request{
		MaxTokens: 16384,
		Reasoning: &ReasoningConfig{Effort: "high"},
		Messages: []Message{
			{Role: RoleUser, Content: "use the lookup tool"},
			first.Message,
			{Role: RoleTool, ToolCallID: toolCallID, Name: "lookup", Content: "tool result"},
		},
	}
	if _, err := provider.Chat(context.Background(), nextReq); err != nil {
		t.Fatalf("second Chat: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	var assistant *anthropicMessage
	for i := range requests[1].Messages {
		if requests[1].Messages[i].Role == "assistant" {
			assistant = &requests[1].Messages[i]
			break
		}
	}
	if assistant == nil {
		t.Fatalf("second request missing assistant message: %+v", requests[1].Messages)
	}
	if len(assistant.Content) != 4 {
		t.Fatalf("assistant blocks = %+v, want thinking+redacted_thinking+text+tool_use", assistant.Content)
	}
	if assistant.Content[0].Type != "thinking" || assistant.Content[0].Thinking != thinking ||
		assistant.Content[0].Signature != signature {
		t.Fatalf("replayed thinking block = %+v", assistant.Content[0])
	}
	if assistant.Content[1].Type != "redacted_thinking" || assistant.Content[1].Data != redacted {
		t.Fatalf("replayed redacted block = %+v", assistant.Content[1])
	}
	if assistant.Content[2].Type != "text" || assistant.Content[2].Text != "checking tool" {
		t.Fatalf("replayed text block = %+v", assistant.Content[2])
	}
	if assistant.Content[3].Type != "tool_use" || assistant.Content[3].ID != toolCallID || assistant.Content[3].Name != "lookup" {
		t.Fatalf("replayed tool_use block = %+v", assistant.Content[3])
	}
}

func TestAnthropicProviderStreamThinkingSignatureCollected575(t *testing.T) {
	const (
		signature = "sig-stream-issue575-ZXCV"
		redacted  = "redacted-stream-data-575"
		thinking  = "think split"
	)
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_stream_575","model":"claude-test","usage":{"input_tokens":8,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think "}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"split"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + signature[:12] + `"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + signature[12:] + `"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"` + redacted + `"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":1}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"visible"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":2}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_stream_575","name":"lookup","input":{}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"y\"}"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":3}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":6}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")
	var mu sync.Mutex
	var requests []anthropicRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded anthropicRequest
		if err := jsonx.Unmarshal(raw, &decoded); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		requests = append(requests, decoded)
		n := len(requests)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(server.Close)

	provider, err := NewAnthropicProvider(AnthropicConfig{
		BaseURL: server.URL + "/v1",
		APIKey:  "sk-ant-stream-575",
		Model:   "claude-test",
	})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	var (
		content  strings.Builder
		reason   strings.Builder
		finals   []Delta
		streamed []Delta
	)
	err = provider.Stream(context.Background(), Request{
		MaxTokens: 16384,
		Reasoning: &ReasoningConfig{Effort: "medium"},
		Messages:  []Message{{Role: RoleUser, Content: "stream tool"}},
	}, func(d Delta) error {
		streamed = append(streamed, d)
		content.WriteString(d.Content)
		reason.WriteString(d.Reasoning)
		if d.Done {
			finals = append(finals, d)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if content.String() != "visible" || reason.String() != thinking {
		t.Fatalf("stream content/reasoning = %q/%q", content.String(), reason.String())
	}
	if len(finals) != 1 {
		t.Fatalf("final deltas = %+v", finals)
	}
	final := finals[0]
	if len(final.ThinkingBlocks) != 2 {
		t.Fatalf("final thinking blocks = %+v", final.ThinkingBlocks)
	}
	if final.ThinkingBlocks[0].Type != "thinking" || final.ThinkingBlocks[0].Thinking != thinking ||
		final.ThinkingBlocks[0].Signature != signature {
		t.Fatalf("streamed thinking block = %+v", final.ThinkingBlocks[0])
	}
	if final.ThinkingBlocks[1].Type != "redacted_thinking" || final.ThinkingBlocks[1].Data != redacted {
		t.Fatalf("streamed redacted block = %+v", final.ThinkingBlocks[1])
	}
	if len(final.ToolCalls) != 1 || final.ToolCalls[0].ID != "toolu_stream_575" || string(final.ToolCalls[0].Arguments) != `{"q":"y"}` {
		t.Fatalf("streamed tool calls = %+v", final.ToolCalls)
	}
	for _, d := range streamed {
		if strings.Contains(d.Content, signature) || strings.Contains(d.Reasoning, signature) {
			t.Fatalf("stream delta leaked signature outside ThinkingBlocks: %+v", d)
		}
	}

	// 用流式得到的 ThinkingBlocks 组装工具轮消息并回放。
	replayReq := Request{
		MaxTokens: 16384,
		Reasoning: &ReasoningConfig{Effort: "medium"},
		Messages: []Message{
			{Role: RoleUser, Content: "stream tool"},
			{
				Role:           RoleAssistant,
				Content:        content.String(),
				Reasoning:      reason.String(),
				ToolCalls:      final.ToolCalls,
				ThinkingBlocks: final.ThinkingBlocks,
			},
			{Role: RoleTool, ToolCallID: "toolu_stream_575", Name: "lookup", Content: "result"},
		},
	}
	if _, err := provider.Chat(context.Background(), replayReq); err != nil {
		t.Fatalf("replay Chat: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	var assistant *anthropicMessage
	for i := range requests[1].Messages {
		if requests[1].Messages[i].Role == "assistant" {
			assistant = &requests[1].Messages[i]
			break
		}
	}
	if assistant == nil || len(assistant.Content) < 4 {
		t.Fatalf("replayed assistant = %+v", assistant)
	}
	if assistant.Content[0].Type != "thinking" || assistant.Content[0].Thinking != thinking ||
		assistant.Content[0].Signature != signature {
		t.Fatalf("replayed streamed thinking = %+v", assistant.Content[0])
	}
	if assistant.Content[1].Type != "redacted_thinking" || assistant.Content[1].Data != redacted {
		t.Fatalf("replayed streamed redacted = %+v", assistant.Content[1])
	}
}

func TestAnthropicProviderRejectsInvalidReasoningBudgetBeforeNetwork575(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("unexpected network request: %s", r.URL.Path)
	}))
	t.Cleanup(server.Close)
	provider, err := NewAnthropicProvider(AnthropicConfig{
		BaseURL: server.URL + "/v1",
		APIKey:  "sk-ant-invalid-575",
		Model:   "claude-test",
	})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	cases := []struct {
		name      string
		maxTokens int
		effort    string
	}{
		{name: "high default", maxTokens: 2048, effort: "high"},
		{name: "medium default", maxTokens: 4096, effort: "medium"},
		{name: "low boundary", maxTokens: 1024, effort: "low"},
		{name: "custom budget boundary", maxTokens: 1024, effort: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reasoning := &ReasoningConfig{Effort: tc.effort}
			if tc.name == "custom budget boundary" {
				reasoning.BudgetTokens = 1024
			}
			req := Request{
				MaxTokens: tc.maxTokens,
				Reasoning: reasoning,
				Messages:  []Message{{Role: RoleUser, Content: "hi"}},
			}
			if _, err := provider.Chat(context.Background(), req); !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "max_tokens") {
				t.Fatalf("Chat error = %v, want ErrInvalidRequest mentioning max_tokens", err)
			}
			if err := provider.Stream(context.Background(), req, func(Delta) error { return nil }); !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "max_tokens") {
				t.Fatalf("Stream error = %v, want ErrInvalidRequest mentioning max_tokens", err)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("invalid reasoning requests reached network: %d", hits.Load())
	}
}
