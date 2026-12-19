package ai

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestAnthropicProviderChatTextToolsHeadersAndErrors(t *testing.T) {
	const apiKey = "sk-ant-secret-12345"
	const prompt = "PROMPT-SENTINEL-ANTHROPIC-987"
	var (
		mu           sync.Mutex
		requests     []anthropicRequest
		responseMode atomic.Int32
		gotHeaders   []http.Header
		gotPaths     []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var decoded anthropicRequest
		if err := jsonx.Unmarshal(raw, &decoded); err != nil {
			t.Errorf("decode anthropic request: %v (%s)", err, raw)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, decoded)
		gotHeaders = append(gotHeaders, r.Header.Clone())
		gotPaths = append(gotPaths, r.URL.Path)
		mu.Unlock()
		switch responseMode.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"id":"msg_1","type":"message","role":"assistant","model":"claude-test",
				"content":[
					{"type":"thinking","thinking":"internal thought"},
					{"type":"text","text":"hello"},
					{"type":"tool_use","id":"toolu_1","name":"search","input":{"q":"x"}}
				],
				"stop_reason":"tool_use",
				"usage":{"input_tokens":11,"output_tokens":4}
			}`)
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid key `+apiKey+` for prompt `+prompt+`"}}`)
		case 3:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down `+prompt+`"}}`)
		}
	}))
	t.Cleanup(server.Close)

	provider, err := NewAnthropicProvider(AnthropicConfig{
		BaseURL:    server.URL + "/v1",
		APIKey:     apiKey,
		APIVersion: "2023-06-01",
		Model:      "claude-default",
		MaxTokens:  512,
		Timeout:    2 * time.Second,
		Now:        func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	imageData := []byte("\x89PNG\r\n\x1a\nIMAGE")
	imagePart, err := NewMediaPart(PartImage, imageData, "image/png", "shot.png")
	if err != nil {
		t.Fatalf("NewMediaPart: %v", err)
	}
	filePart, err := NewMediaPart(PartFile, []byte("%PDF-1.4"), "application/pdf", "doc.pdf")
	if err != nil {
		t.Fatalf("NewMediaPart file: %v", err)
	}
	audioRef := ContentPart{Type: PartAudio, URL: "https://example.com/a.mp3", MIME: "audio/mpeg", MediaHash: strings.Repeat("c", 64)}

	// 文本 + 工具 + 推理 + 多模态输入 + 工具结果编码。
	req := Request{
		Model:     "claude-override",
		MaxTokens: 8192,
		Reasoning: &ReasoningConfig{Effort: "medium"},
		Messages: []Message{
			{Role: RoleSystem, Content: "system one"},
			{Role: RoleSystem, Content: "system two"},
			{Role: RoleUser, Content: "describe", Parts: []ContentPart{
				imagePart,
				{Type: PartImage, URL: "https://example.com/remote.png", MIME: "image/png", MediaHash: strings.Repeat("d", 64)},
				filePart,
			}},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "toolu_1", Name: "search", Arguments: jsonx.RawMessage(`{"q":"x"}`)}}},
			{Role: RoleTool, ToolCallID: "toolu_1", Name: "search", Content: "result", Parts: []ContentPart{imagePart}},
		},
		Tools: []Tool{{
			Name:        "search",
			Description: "search things",
			Schema:      jsonx.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
		}},
	}
	resp, err := provider.Chat(context.Background(), req)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Model != "claude-test" || resp.FinishReason != "tool_use" || resp.Message.Content != "hello" || resp.Message.Reasoning != "internal thought" {
		t.Fatalf("response = %+v", resp)
	}
	if resp.Usage.PromptTokens != 11 || resp.Usage.CompletionTokens != 4 || resp.Usage.TotalTokens != 15 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
	}
	call := resp.Message.ToolCalls[0]
	if call.ID != "toolu_1" || call.Name != "search" || string(call.Arguments) != `{"q":"x"}` {
		t.Fatalf("tool call = %+v", call)
	}
	if len(requests) != 1 {
		t.Fatalf("requests = %d", len(requests))
	}
	got := requests[0]
	if got.Model != "claude-override" || got.MaxTokens != 8192 || got.Stream {
		t.Fatalf("request header = %+v", got)
	}
	if got.System != "system one\n\nsystem two" {
		t.Fatalf("system = %q", got.System)
	}
	if got.Thinking == nil || got.Thinking.Type != "enabled" || got.Thinking.BudgetTokens != 4096 {
		t.Fatalf("thinking = %+v", got.Thinking)
	}
	if len(got.Tools) != 1 || got.Tools[0].Name != "search" || string(got.Tools[0].InputSchema) != `{"type":"object","properties":{"q":{"type":"string"}}}` {
		t.Fatalf("tools = %+v", got.Tools)
	}
	// user(image) + assistant(tool_use) + user(tool_result)
	if len(got.Messages) != 3 {
		t.Fatalf("messages = %+v", got.Messages)
	}
	userBlocks := got.Messages[0].Content
	if got.Messages[0].Role != "user" || len(userBlocks) != 4 {
		t.Fatalf("user message = %+v", got.Messages[0])
	}
	if userBlocks[0].Type != "text" || userBlocks[0].Text != "describe" {
		t.Fatalf("user text block = %+v", userBlocks[0])
	}
	if userBlocks[1].Type != "image" || userBlocks[1].Source == nil || userBlocks[1].Source.Type != "base64" ||
		userBlocks[1].Source.MediaType != "image/png" || userBlocks[1].Source.Data != base64.StdEncoding.EncodeToString(imageData) {
		t.Fatalf("user inline image block = %+v", userBlocks[1])
	}
	if userBlocks[2].Type != "image" || userBlocks[2].Source == nil || userBlocks[2].Source.Type != "url" || userBlocks[2].Source.URL != "https://example.com/remote.png" {
		t.Fatalf("user url image block = %+v", userBlocks[2])
	}
	if userBlocks[3].Type != "document" || userBlocks[3].Source == nil || userBlocks[3].Source.Data != base64.StdEncoding.EncodeToString([]byte("%PDF-1.4")) || userBlocks[3].Title != "doc.pdf" {
		t.Fatalf("user document block = %+v", userBlocks[3])
	}
	assistant := got.Messages[1]
	if assistant.Role != "assistant" || len(assistant.Content) != 1 || assistant.Content[0].Type != "tool_use" ||
		assistant.Content[0].ID != "toolu_1" || assistant.Content[0].Name != "search" || string(assistant.Content[0].Input) != `{"q":"x"}` {
		t.Fatalf("assistant message = %+v", assistant)
	}
	toolMsg := got.Messages[2]
	if toolMsg.Role != "user" || len(toolMsg.Content) != 1 || toolMsg.Content[0].Type != "tool_result" || toolMsg.Content[0].ToolUseID != "toolu_1" {
		t.Fatalf("tool result message = %+v", toolMsg)
	}
	if len(toolMsg.Content[0].Content) != 2 || toolMsg.Content[0].Content[0].Text != "result" ||
		toolMsg.Content[0].Content[1].Type != "image" || toolMsg.Content[0].Content[1].Source == nil ||
		toolMsg.Content[0].Content[1].Source.Data != base64.StdEncoding.EncodeToString(imageData) {
		t.Fatalf("tool result content = %+v", toolMsg.Content[0].Content)
	}
	// 请求头契约。
	headers := gotHeaders[0]
	if headers.Get("x-api-key") != apiKey || headers.Get("anthropic-version") != "2023-06-01" ||
		headers.Get("Content-Type") != "application/json" || headers.Get("Accept") != "application/json" ||
		headers.Get("Authorization") != "" {
		t.Fatalf("headers = %+v", headers)
	}
	if gotPaths[0] != "/v1/messages" {
		t.Fatalf("path = %q", gotPaths[0])
	}

	// 不支持 audio 与 structured output：在发送请求前返回 typed error。
	beforeHits := len(requests)
	audioReq := Request{Messages: []Message{{Role: RoleUser, Content: "listen", Parts: []ContentPart{audioRef}}}}
	_, err = provider.Chat(context.Background(), audioReq)
	if !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("audio Chat error = %v, want ErrUnsupportedCapability", err)
	}
	if len(requests) != beforeHits {
		t.Fatal("audio request reached server")
	}
	mediaHashOnly := Request{Messages: []Message{{Role: RoleUser, Content: "image", Parts: []ContentPart{{
		Type: PartImage, MIME: "image/png", MediaHash: imagePart.MediaHash,
	}}}}}
	_, err = provider.Chat(context.Background(), mediaHashOnly)
	if !errors.Is(err, ErrMediaReferenceMissing) {
		t.Fatalf("missing media bytes error = %v, want ErrMediaReferenceMissing", err)
	}
	if len(requests) != beforeHits {
		t.Fatal("missing media request reached server")
	}

	// 401 错误映射 + 脱敏 + Retry-After。
	responseMode.Store(2)
	_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: prompt}}})
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) {
		t.Fatalf("401 error = %v, want *ProviderError", err)
	}
	if providerErr.Provider != "anthropic" || providerErr.Status != http.StatusUnauthorized || providerErr.Type != "authentication_error" {
		t.Fatalf("401 provider error = %+v", providerErr)
	}
	for _, forbidden := range []string{apiKey, prompt} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("401 error leaked %q: %v", forbidden, err)
		}
	}
	if !strings.Contains(providerErr.Message, "[REDACTED]") {
		t.Fatalf("401 message not redacted: %q", providerErr.Message)
	}

	responseMode.Store(3)
	_, err = provider.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: prompt}}})
	if !errors.As(err, &providerErr) || providerErr.Status != http.StatusTooManyRequests || providerErr.RetryAfter != 2*time.Second {
		t.Fatalf("429 provider error = %+v (%v)", providerErr, err)
	}
	if strings.Contains(err.Error(), prompt) || strings.Contains(err.Error(), apiKey) {
		t.Fatalf("429 error leaked secret/prompt: %v", err)
	}
}

func TestAnthropicProviderStreamInterleavedFragmentedAssemblyAndFaults(t *testing.T) {
	const apiKey = "sk-ant-stream-secret"
	sseBody := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":10,"output_tokens":0}}}`,
		"",
		"event: ping",
		`data: {"type":"ping"}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"think "}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"search","input":{}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"x\"}"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":2}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"more"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")

	type result struct {
		content   string
		reasoning string
		deltas    []ToolCallDelta
		finals    []Delta
	}
	run := func(t *testing.T, body io.Reader, contentType string, headers *http.Header) (result, error) {
		t.Helper()
		var gotHeaders http.Header
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotHeaders = r.Header.Clone()
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return nil, err
			}
			header := make(http.Header)
			if contentType != "" {
				header.Set("Content-Type", contentType)
			}
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: header, Body: io.NopCloser(body)}, nil
		})}
		provider, err := NewAnthropicProvider(AnthropicConfig{
			BaseURL:    "http://127.0.0.1:1/v1",
			APIKey:     apiKey,
			Model:      "claude-test",
			HTTPClient: client,
		})
		if err != nil {
			t.Fatalf("NewAnthropicProvider: %v", err)
		}
		var out result
		var content, reasoning strings.Builder
		err = provider.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d Delta) error {
			content.WriteString(d.Content)
			reasoning.WriteString(d.Reasoning)
			out.deltas = append(out.deltas, d.ToolCallDeltas...)
			if d.Done {
				out.finals = append(out.finals, d)
			}
			return nil
		})
		out.content = content.String()
		out.reasoning = reasoning.String()
		if headers != nil {
			*headers = gotHeaders
		}
		return out, err
	}

	var headers http.Header
	whole, err := run(t, io.NopCloser(strings.NewReader(sseBody)), "text/event-stream", &headers)
	if err != nil {
		t.Fatalf("Stream whole: %v", err)
	}
	if headers.Get("Accept") != "text/event-stream" || headers.Get("x-api-key") != apiKey || headers.Get("anthropic-version") != defaultAnthropicVersion {
		t.Fatalf("stream headers = %+v", headers)
	}
	// 逐字节分片输入应得到完全一致的结果（确定性）。
	fragmented, err := run(t, io.NopCloser(&chunkReader{data: []byte(sseBody), size: 1}), "text/event-stream", nil)
	if err != nil {
		t.Fatalf("Stream fragmented: %v", err)
	}
	if whole.content != "Hello" || whole.reasoning != "think more" {
		t.Fatalf("content/reasoning = %q/%q", whole.content, whole.reasoning)
	}
	if fragmented.content != whole.content || fragmented.reasoning != whole.reasoning ||
		len(fragmented.deltas) != len(whole.deltas) || len(fragmented.finals) != 1 {
		t.Fatalf("fragmented result differs: whole=%+v fragmented=%+v", whole, fragmented)
	}
	if len(whole.finals) != 1 {
		t.Fatalf("final deltas = %+v", whole.finals)
	}
	final := whole.finals[0]
	if !final.Done || final.Usage == nil || final.Usage.PromptTokens != 10 || final.Usage.CompletionTokens != 5 || final.Usage.TotalTokens != 15 {
		t.Fatalf("final delta = %+v", final)
	}
	if len(final.ToolCalls) != 1 || final.ToolCalls[0].ID != "toolu_1" || final.ToolCalls[0].Name != "search" || string(final.ToolCalls[0].Arguments) != `{"q":"x"}` {
		t.Fatalf("final tool calls = %+v", final.ToolCalls)
	}
	// 工具增量应包含 start(ID/Name) 与两个参数片段，且合计不丢不重。
	var argFragments strings.Builder
	var sawStart bool
	for _, d := range whole.deltas {
		if d.Index == 2 {
			if d.ID == "toolu_1" && d.Name == "search" {
				sawStart = true
			}
			argFragments.WriteString(d.Arguments)
		}
	}
	if !sawStart || argFragments.String() != `{"q":"x"}` {
		t.Fatalf("tool deltas = %+v (args=%q)", whole.deltas, argFragments.String())
	}

	// 缺失 message_stop 的中途截断：返回协议错误，不发送最终工具调用。
	truncatedBody := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"usage":{"input_tokens":1}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_t","name":"search","input":{}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"half"}}`,
		"",
	}, "\n")
	truncated, err := run(t, io.NopCloser(strings.NewReader(truncatedBody)), "text/event-stream", nil)
	if !errors.Is(err, ErrStreamProtocol) {
		t.Fatalf("truncated Stream error = %v, want ErrStreamProtocol", err)
	}
	if len(truncated.finals) != 0 {
		t.Fatalf("truncated stream emitted final delta: %+v", truncated.finals)
	}

	// 畸形 JSON 分片：协议错误，无最终回调。
	malformedBody := "event: message_start\ndata: {not-json}\n\n"
	malformed, err := run(t, io.NopCloser(strings.NewReader(malformedBody)), "text/event-stream", nil)
	if !errors.Is(err, ErrStreamProtocol) || len(malformed.finals) != 0 {
		t.Fatalf("malformed stream = (%+v, %v)", malformed, err)
	}

	// 流内 error 事件映射为 ProviderError（overloaded 为可重试 529）并脱敏。
	errorBody := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy " + apiKey + "\"}}\n\n"
	_, err = run(t, io.NopCloser(strings.NewReader(errorBody)), "text/event-stream", nil)
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Status != 529 || !providerErr.Transient || strings.Contains(err.Error(), apiKey) {
		t.Fatalf("stream error event = %+v (%v)", providerErr, err)
	}

	// application/json 回退。
	jsonFallback := `{"type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"json"}],"usage":{"input_tokens":1,"output_tokens":2}}`
	fallback, err := run(t, io.NopCloser(strings.NewReader(jsonFallback)), "application/json", nil)
	if err != nil || fallback.content != "json" || len(fallback.finals) != 1 || !fallback.finals[0].Done {
		t.Fatalf("json fallback = (%+v, %v)", fallback, err)
	}
}

func TestAnthropicProviderListModelsAndConfigValidation(t *testing.T) {
	const apiKey = "sk-ant-list-secret"
	var seenPath, seenKey, seenVersion string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenKey = r.Header.Get("x-api-key")
		seenVersion = r.Header.Get("anthropic-version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"id":"claude-sonnet","display_name":"Claude Sonnet","created_at":"2026-01-02T03:04:05Z","type":"model"},
			{"id":"claude-haiku","display_name":"Claude Haiku","created_at":"2026-01-01T00:00:00Z","type":"model"}
		],"has_more":false}`)
	}))
	t.Cleanup(server.Close)

	provider, err := NewAnthropicProvider(AnthropicConfig{BaseURL: server.URL + "/v1", APIKey: apiKey, Model: "m"})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	models, err := ListModels(context.Background(), provider)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if seenPath != "/v1/models" || seenKey != apiKey || seenVersion != defaultAnthropicVersion {
		t.Fatalf("models request = path %q key %q version %q", seenPath, seenKey, seenVersion)
	}
	if len(models) != 2 || models[0].ID != "claude-haiku" || models[1].ID != "claude-sonnet" || models[0].Provider != "anthropic" ||
		models[0].CreatedAt != time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("models = %+v", models)
	}

	// 配置校验：非回环 http 拒绝、回环允许、非法 scheme 拒绝、空模型在请求前失败。
	if _, err := NewAnthropicProvider(AnthropicConfig{BaseURL: "http://example.com/v1", Model: "m"}); err == nil {
		t.Fatal("insecure non-loopback anthropic base_url accepted")
	}
	if _, err := NewAnthropicProvider(AnthropicConfig{BaseURL: "ftp://127.0.0.1/v1", Model: "m"}); err == nil {
		t.Fatal("invalid anthropic base_url scheme accepted")
	}
	if _, err := NewAnthropicProvider(AnthropicConfig{BaseURL: "https://user:pass@example.com/v1", Model: "m"}); err == nil {
		t.Fatal("anthropic base_url with credentials accepted")
	}
	if _, err := NewAnthropicProvider(AnthropicConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m", ContentLimits: &ContentLimits{MaxImageBytes: -1}}); err == nil {
		t.Fatal("invalid anthropic content limits accepted")
	}
	if _, err := NewAnthropicProvider(AnthropicConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m"}); err != nil {
		t.Fatalf("loopback anthropic endpoint rejected: %v", err)
	}
	emptyModel, err := NewAnthropicProvider(AnthropicConfig{BaseURL: "http://127.0.0.1:1/v1"})
	if err != nil {
		t.Fatalf("NewAnthropicProvider empty model: %v", err)
	}
	if _, err := emptyModel.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); err == nil || !strings.Contains(err.Error(), "model is empty") {
		t.Fatalf("empty model error = %v", err)
	}
}

func TestAnthropicProviderCancellationAndBodyClose(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	provider, err := NewAnthropicProvider(AnthropicConfig{BaseURL: server.URL + "/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-entered
		cancel()
	}()
	err = provider.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Stream cancel error = %v, want context.Canceled", err)
	}

	// pre-canceled context 不触达服务器。
	var hits atomic.Int32
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(server2.Close)
	provider2, err := NewAnthropicProvider(AnthropicConfig{BaseURL: server2.URL + "/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	canceled, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if _, err := provider2.Chat(canceled, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Chat cancel error = %v", err)
	}
	if err := provider2.Stream(canceled, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(Delta) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stream cancel error = %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("pre-canceled anthropic request reached server %d times", hits.Load())
	}
}
