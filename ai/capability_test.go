package ai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type capabilityStubProvider struct {
	caps   ProviderCapabilities
	chat   func(context.Context, Request) (Response, error)
	stream func(context.Context, Request, func(Delta) error) error
}

func (p *capabilityStubProvider) ProviderName() string { return "stub" }
func (p *capabilityStubProvider) Capabilities() ProviderCapabilities {
	return p.caps
}
func (p *capabilityStubProvider) Chat(ctx context.Context, req Request) (Response, error) {
	if p.chat != nil {
		return p.chat(ctx, req)
	}
	return Response{Message: Message{Role: RoleAssistant, Content: "ok"}}, nil
}
func (p *capabilityStubProvider) Stream(ctx context.Context, req Request, fn func(Delta) error) error {
	if p.stream != nil {
		return p.stream(ctx, req, fn)
	}
	return fn(Delta{Content: "ok", Done: true})
}

type legacyStubProvider struct {
	chatCalls   atomic.Int32
	streamCalls atomic.Int32
}

func (p *legacyStubProvider) Chat(context.Context, Request) (Response, error) {
	p.chatCalls.Add(1)
	return Response{Message: Message{Role: RoleAssistant, Content: "legacy"}}, nil
}
func (p *legacyStubProvider) Stream(context.Context, Request, func(Delta) error) error {
	p.streamCalls.Add(1)
	return nil
}

func TestProviderCapabilityMatrixBuiltins(t *testing.T) {
	echo := NewEchoProvider()
	cases := []struct {
		name       string
		provider   Provider
		want       ProviderCapabilities
		missingKey string
	}{
		{
			name:     "echo",
			provider: echo,
			want: ProviderCapabilities{
				Chat:         true,
				Stream:       true,
				ModelListing: true,
			},
		},
		{
			name:     "legacy defaults",
			provider: &legacyStubProvider{},
			want: ProviderCapabilities{
				Chat:              true,
				Stream:            true,
				ToolCallStreaming: true,
			},
		},
	}
	openaiDefault, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	cases = append(cases, struct {
		name       string
		provider   Provider
		want       ProviderCapabilities
		missingKey string
	}{
		name:     "openai default",
		provider: openaiDefault,
		want: ProviderCapabilities{
			Chat:             true,
			Stream:           true,
			MultimodalInput:  true,
			Embeddings:       true,
			ModelListing:     true,
			StructuredOutput: true,
			Reasoning:        true,
		},
	})
	openaiStreamTools, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m", StreamToolCalls: true})
	if err != nil {
		t.Fatalf("NewOpenAIProvider stream tools: %v", err)
	}
	cases = append(cases, struct {
		name       string
		provider   Provider
		want       ProviderCapabilities
		missingKey string
	}{
		name:     "openai stream tool calls",
		provider: openaiStreamTools,
		want: ProviderCapabilities{
			Chat:              true,
			Stream:            true,
			ToolCallStreaming: true,
			MultimodalInput:   true,
			Embeddings:        true,
			ModelListing:      true,
			StructuredOutput:  true,
			Reasoning:         true,
		},
	})
	anthropic, err := NewAnthropicProvider(AnthropicConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	cases = append(cases, struct {
		name       string
		provider   Provider
		want       ProviderCapabilities
		missingKey string
	}{
		name:     "anthropic",
		provider: anthropic,
		want: ProviderCapabilities{
			Chat:                  true,
			Stream:                true,
			ToolCallStreaming:     true,
			MultimodalInput:       true,
			MultimodalToolResults: true,
			ModelListing:          true,
			Reasoning:             true,
		},
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CapabilitiesOf(tc.provider)
			if got != tc.want {
				t.Fatalf("capabilities = %+v, want %+v", got, tc.want)
			}
			for _, capability := range got.Missing() {
				if got.Supports(capability) {
					t.Fatalf("Missing contains supported %q", capability)
				}
			}
			if len(got.Missing()) != 0 && len(got.Missing()) > 20 {
				t.Fatalf("unexpected missing list %+v", got.Missing())
			}
		})
	}
	if stats, ok := any(openaiDefault).(interface {
		EmbedTexts(context.Context, EmbedTextsRequest) (EmbedTextsResponse, error)
	}); !ok {
		t.Fatal("openai declares embeddings capability without adapter")
	} else {
		_ = stats
	}
	resilient, err := NewResilientProvider(openaiDefault, echo, DefaultRetryPolicy())
	if err != nil {
		t.Fatalf("NewResilientProvider: %v", err)
	}
	if got := CapabilitiesOf(resilient); got != CapabilitiesOf(openaiDefault) {
		t.Fatalf("resilient capabilities = %+v, want primary %+v", got, CapabilitiesOf(openaiDefault))
	}
	if got := resilient.ProviderName(); got != "openai" {
		t.Fatalf("resilient provider name = %q", got)
	}
}

func TestUnsupportedCapabilityQueriesReturnTypedErrors(t *testing.T) {
	echo := NewEchoProvider()
	openaiDefault, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	anthropic, err := NewAnthropicProvider(AnthropicConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	legacy := &legacyStubProvider{}

	cases := []struct {
		name       string
		provider   Provider
		capability Capability
		wantErr    bool
	}{
		{"echo multimodal", echo, CapabilityMultimodalInput, true},
		{"echo tool result media", echo, CapabilityMultimodalToolResults, true},
		{"echo embeddings", echo, CapabilityEmbeddings, true},
		{"echo structured", echo, CapabilityStructuredOutput, true},
		{"echo reasoning", echo, CapabilityReasoning, true},
		{"echo tool streaming", echo, CapabilityToolCallStreaming, true},
		{"echo model listing", echo, CapabilityModelListing, false},
		{"openai tool streaming default off", openaiDefault, CapabilityToolCallStreaming, true},
		{"openai tool result media unsupported", openaiDefault, CapabilityMultimodalToolResults, true},
		{"openai embeddings", openaiDefault, CapabilityEmbeddings, false},
		{"openai model listing", openaiDefault, CapabilityModelListing, false},
		{"anthropic embeddings unsupported", anthropic, CapabilityEmbeddings, true},
		{"anthropic structured unsupported", anthropic, CapabilityStructuredOutput, true},
		{"anthropic tool streaming", anthropic, CapabilityToolCallStreaming, false},
		{"anthropic tool result media", anthropic, CapabilityMultimodalToolResults, false},
		{"legacy embeddings", legacy, CapabilityEmbeddings, true},
		{"legacy structured", legacy, CapabilityStructuredOutput, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := RequireCapability(tc.provider, tc.capability)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("RequireCapability = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected typed unsupported capability error")
			}
			if !errors.Is(err, ErrUnsupportedCapability) {
				t.Fatalf("error = %v, want ErrUnsupportedCapability", err)
			}
			var capErr *CapabilityError
			if !errors.As(err, &capErr) {
				t.Fatalf("error = %T, want *CapabilityError", err)
			}
			if capErr.Capability != tc.capability {
				t.Fatalf("capability = %q, want %q", capErr.Capability, tc.capability)
			}
			if capErr.Provider == "" || !strings.Contains(err.Error(), string(tc.capability)) {
				t.Fatalf("error message not actionable: %v", err)
			}
		})
	}

	// 嵌入查询在发送网络请求前失败：Anthropic/Echo 不触达任何服务器。
	var anthropicHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropicHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	t.Cleanup(server.Close)
	remoteAnthropic, err := NewAnthropicProvider(AnthropicConfig{BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatalf("NewAnthropicProvider server: %v", err)
	}
	if _, err := EmbedTexts(context.Background(), remoteAnthropic, EmbedTextsRequest{Model: "embed", Inputs: []string{"hi"}}); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("Anthropic EmbedTexts error = %v, want ErrUnsupportedCapability", err)
	}
	if _, err := ListModels(context.Background(), legacy); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("legacy ListModels error = %v, want ErrUnsupportedCapability", err)
	}
	if anthropicHits.Load() != 0 {
		t.Fatalf("unsupported capability query reached server %d times", anthropicHits.Load())
	}
}

func TestUnsupportedCapabilitiesFailBeforeNetworkRequest(t *testing.T) {
	mediaPart := ContentPart{Type: PartImage, URL: "https://example.com/a.png", MIME: "image/png", MediaHash: strings.Repeat("a", 64)}
	requests := []struct {
		name string
		req  Request
		want error
	}{
		{
			name: "multimodal input",
			req: Request{Messages: []Message{{
				Role: RoleUser, Content: "describe",
				Parts: []ContentPart{mediaPart},
			}}},
			want: ErrUnsupportedCapability,
		},
		{
			name: "structured output",
			req: Request{
				Messages:       []Message{{Role: RoleUser, Content: "json"}},
				ResponseFormat: &ResponseFormat{Type: "json_object"},
			},
			want: ErrUnsupportedCapability,
		},
		{
			name: "reasoning",
			req: Request{
				Messages:  []Message{{Role: RoleUser, Content: "think"}},
				Reasoning: &ReasoningConfig{Effort: "high"},
			},
			want: ErrUnsupportedCapability,
		},
		{
			name: "tool result media",
			req: Request{Messages: []Message{
				{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Name: "tool"}}},
				{Role: RoleTool, ToolCallID: "c1", Name: "tool", Content: "done", Parts: []ContentPart{mediaPart}},
			}},
			want: ErrUnsupportedCapability,
		},
	}
	for _, tc := range requests {
		t.Run(tc.name, func(t *testing.T) {
			echo := NewEchoProvider()
			if _, err := echo.Chat(context.Background(), tc.req); !errors.Is(err, tc.want) {
				t.Fatalf("Echo Chat error = %v, want %v", err, tc.want)
			}
			if err := echo.Stream(context.Background(), tc.req, func(Delta) error { return nil }); !errors.Is(err, tc.want) {
				t.Fatalf("Echo Stream error = %v, want %v", err, tc.want)
			}
		})
	}

	// Anthropic 不支持 structured output：必须在 HTTP 请求前失败。
	var anthropicHits atomic.Int32
	anthropicServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropicHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"ok"}]}`))
	}))
	t.Cleanup(anthropicServer.Close)
	anthropic, err := NewAnthropicProvider(AnthropicConfig{BaseURL: anthropicServer.URL, Model: "m"})
	if err != nil {
		t.Fatalf("NewAnthropicProvider: %v", err)
	}
	req := Request{
		Messages:       []Message{{Role: RoleUser, Content: "json"}},
		ResponseFormat: &ResponseFormat{Type: "json_object"},
	}
	if _, err := anthropic.Chat(context.Background(), req); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("Anthropic structured Chat error = %v", err)
	}
	if err := anthropic.Stream(context.Background(), req, func(Delta) error { return nil }); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("Anthropic structured Stream error = %v", err)
	}
	if anthropicHits.Load() != 0 {
		t.Fatalf("unsupported Anthropic request reached server %d times", anthropicHits.Load())
	}

	// OpenAI Chat Completions 不支持非文本 tool result：同样在 HTTP 前失败。
	var openaiHits atomic.Int32
	openaiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openaiHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(openaiServer.Close)
	openai, err := NewOpenAIProvider(OpenAIConfig{BaseURL: openaiServer.URL, Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	toolReq := Request{Messages: []Message{
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Name: "tool"}}},
		{Role: RoleTool, ToolCallID: "c1", Name: "tool", Content: "done", Parts: []ContentPart{mediaPart}},
	}}
	if _, err := openai.Chat(context.Background(), toolReq); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("OpenAI tool media Chat error = %v", err)
	}
	if err := openai.Stream(context.Background(), toolReq, func(Delta) error { return nil }); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("OpenAI tool media Stream error = %v", err)
	}
	if openaiHits.Load() != 0 {
		t.Fatalf("unsupported OpenAI request reached server %d times", openaiHits.Load())
	}

	// 旧 Provider 默认能力矩阵不声明多模态：校验在调用 Provider 方法前失败。
	legacy := &legacyStubProvider{}
	if err := ValidateRequestCapabilities(legacy, req); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("ValidateRequestCapabilities legacy structured = %v", err)
	}
	if legacy.chatCalls.Load() != 0 || legacy.streamCalls.Load() != 0 {
		t.Fatal("legacy provider method called for unsupported request")
	}

	// 非法结构化格式/推理配置是 ErrInvalidRequest（发送前失败）。
	bad := capabilityStubProvider{caps: ProviderCapabilities{Chat: true, Stream: true, StructuredOutput: true, Reasoning: true}}
	if err := ValidateRequestCapabilities(&bad, Request{
		Messages:       []Message{{Role: RoleUser, Content: "x"}},
		ResponseFormat: &ResponseFormat{Type: "xml"},
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid response format error = %v", err)
	}
	if err := ValidateStreamRequestCapabilities(&bad, Request{
		Messages:  []Message{{Role: RoleUser, Content: "x"}},
		Reasoning: &ReasoningConfig{Effort: "extreme"},
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid reasoning error = %v", err)
	}
}

func TestProviderCapabilityErrorJSONDoesNotLeakSecrets(t *testing.T) {
	provider, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m", APIKey: "sk-capability-secret"})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	req := Request{
		Messages: []Message{{Role: RoleUser, Content: "prompt-sentinel-12345", Parts: []ContentPart{{
			Type: PartImage, URL: "https://example.com/a.png", MIME: "image/png", MediaHash: strings.Repeat("b", 64),
		}}}},
	}
	// OpenAI 支持多模态输入，但用 json 序列化请求时永不包含 raw Data 字段。
	raw, err := jsonx.Marshal(req)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), `"data"`) || strings.Contains(string(raw), "sk-capability-secret") {
		t.Fatalf("serialized request leaked data/secret: %s", raw)
	}
	if err := ValidateRequestCapabilities(provider, req); err != nil {
		t.Fatalf("OpenAI capability request should validate: %v", err)
	}
}
