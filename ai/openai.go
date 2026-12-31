package ai

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	defaultOpenAIBaseURL = "https://api.openai.com/v1"
	defaultOpenAITimeout = 30 * time.Second
	maxErrorBodyBytes    = 4 << 10
	maxResponseBytes     = 8 << 20
)

// OpenAIConfig 是 OpenAI 兼容端点的配置。
type OpenAIConfig struct {
	// BaseURL 是兼容端点前缀（例如 https://api.openai.com/v1）。
	BaseURL string
	// APIKey 为空时不发送 Authorization；内置插件要求 OpenAI 官方端点必须配置。
	APIKey string
	// Model 是默认模型；Request.Model 可以覆盖。
	Model string
	// EmbeddingModel 是 EmbedTexts 的默认嵌入模型；可被请求覆盖。
	EmbeddingModel string
	// Timeout 是单次请求超时，默认 30s。
	Timeout time.Duration
	// MaxTokens 是默认回复上限；0 表示不发送该字段。
	MaxTokens int
	// StreamToolCalls 为 true 时流式响应额外发出 ToolCallDeltas 增量片段；
	// 默认 false 保持旧行为（只在最终 Delta 发出完整 ToolCalls）。
	StreamToolCalls bool
	// ReasoningEffort 是默认推理强度（low|medium|high）；空表示不发送。
	ReasoningEffort string
	// ContentLimits 覆盖默认多模态大小/数量限制。
	ContentLimits *ContentLimits
	// Now 覆盖时钟（仅用于 Retry-After HTTP-date 解析测试）；nil 使用 time.Now。
	Now func() time.Time
	// HTTPClient 可用于测试注入；为空时按 Timeout 构造。
	HTTPClient *http.Client
}

// OpenAIProvider 是 OpenAI Chat Completions 兼容客户端。
//
// 只有调用 Chat/Stream/ListModels/EmbedTexts 时才会访问网络；构造函数不做任何连接。
type OpenAIProvider struct {
	baseURL         string
	apiKey          string
	model           string
	embeddingModel  string
	maxTokens       int
	streamToolCalls bool
	reasoningEffort string
	limits          ContentLimits
	now             func() time.Time
	client          *http.Client
}

// NewOpenAIProvider 校验配置并创建提供方。
func NewOpenAIProvider(cfg OpenAIConfig) (*OpenAIProvider, error) {
	base, err := normalizeEndpointBaseURL("openai", cfg.BaseURL, defaultOpenAIBaseURL)
	if err != nil {
		return nil, err
	}
	limits := DefaultContentLimits()
	if cfg.ContentLimits != nil {
		normalized, limitErr := NormalizeContentLimits(*cfg.ContentLimits)
		if limitErr != nil {
			return nil, limitErr
		}
		limits = normalized
	}
	if effort := strings.ToLower(strings.TrimSpace(cfg.ReasoningEffort)); effort != "" {
		switch effort {
		case "low", "medium", "high":
		default:
			return nil, fmt.Errorf("ai: openai reasoning_effort must be low|medium|high, got %q", cfg.ReasoningEffort)
		}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultOpenAITimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = newEndpointHTTPClient(timeout, false)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &OpenAIProvider{
		baseURL:         base,
		apiKey:          strings.TrimSpace(cfg.APIKey),
		model:           strings.TrimSpace(cfg.Model),
		embeddingModel:  strings.TrimSpace(cfg.EmbeddingModel),
		maxTokens:       cfg.MaxTokens,
		streamToolCalls: cfg.StreamToolCalls,
		reasoningEffort: strings.ToLower(strings.TrimSpace(cfg.ReasoningEffort)),
		limits:          limits,
		now:             now,
		client:          client,
	}, nil
}

// ProviderName 实现 NamedProvider。
func (p *OpenAIProvider) ProviderName() string { return "openai" }

// Capabilities 实现 CapabilityProvider。
//
// OpenAI 兼容 Chat Completions：支持文本/流式/多模态输入/嵌入/模型列表/
// 结构化输出/推理；Chat Completions 工具消息不支持非文本内容
// （MultimodalToolResults=false）；工具调用增量由 StreamToolCalls 配置决定。
func (p *OpenAIProvider) Capabilities() ProviderCapabilities {
	streamToolCalls := false
	if p != nil {
		streamToolCalls = p.streamToolCalls
	}
	return ProviderCapabilities{
		Chat:                  true,
		Stream:                true,
		ToolCallStreaming:     streamToolCalls,
		MultimodalInput:       true,
		MultimodalToolResults: false,
		Embeddings:            true,
		ModelListing:          true,
		StructuredOutput:      true,
		Reasoning:             true,
	}
}

// Model 返回默认模型。
func (p *OpenAIProvider) Model() string {
	if p == nil {
		return ""
	}
	return p.model
}

// Chat 实现 Provider。
func (p *OpenAIProvider) Chat(ctx context.Context, req Request) (Response, error) {
	if p == nil || p.client == nil {
		return Response{}, errors.New("ai: openai provider is not initialized")
	}
	if err := checkContext(ctx); err != nil {
		return Response{}, err
	}
	if err := ValidateRequestContent(req, p.limits); err != nil {
		return Response{}, err
	}
	if err := validateRequestCapabilities(p.ProviderName(), p.Capabilities(), req, false); err != nil {
		return Response{}, err
	}
	httpReq, err := p.newRequest(ctx, req, false)
	if err != nil {
		return Response{}, p.redactError(err, req)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		if ctxErr := checkContext(ctx); ctxErr != nil {
			return Response{}, ctxErr
		}
		return Response{}, p.redactError(wrapRequestError("openai", err), req)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Response{}, p.httpError(resp, req)
	}
	var decoded openAIResponse
	if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
		return Response{}, p.redactError(fmt.Errorf("ai: openai decode response: %w", err), req)
	}
	if decoded.Error != nil {
		return Response{}, &ProviderError{Provider: "openai", Type: decoded.Error.Type, Message: p.redactMessage(decoded.Error.Message, req)}
	}
	if len(decoded.Choices) == 0 {
		return Response{}, &ProviderError{Provider: "openai", Message: "response has no choices"}
	}
	choice := decoded.Choices[0]
	return Response{
		Message:      toMessage(choice.Message),
		Usage:        usageFromOpenAI(decoded.Usage),
		Model:        decoded.Model,
		FinishReason: choice.FinishReason,
	}, nil
}

// Stream 实现 Provider。仅支持 text/event-stream 与普通 JSON 回复。
//
// 流式响应由确定性 SSE 解码器逐帧解析；支持任意分片、CRLF、多行 data、
// 注释/事件字段、文本/推理/工具调用增量交错与终止错误帧。流式响应体始终
// 被关闭，取消或失败时不会遗留 goroutine。
func (p *OpenAIProvider) Stream(ctx context.Context, req Request, fn func(Delta) error) error {
	if p == nil || p.client == nil {
		return errors.New("ai: openai provider is not initialized")
	}
	if fn == nil {
		return errors.New("ai: openai stream callback is nil")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := ValidateRequestContent(req, p.limits); err != nil {
		return err
	}
	if err := validateRequestCapabilities(p.ProviderName(), p.Capabilities(), req, true); err != nil {
		return err
	}
	httpReq, err := p.newRequest(ctx, req, true)
	if err != nil {
		return p.redactError(err, req)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		if ctxErr := checkContext(ctx); ctxErr != nil {
			return ctxErr
		}
		return p.redactError(wrapRequestError("openai", err), req)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return p.httpError(resp, req)
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		var decoded openAIResponse
		if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
			return p.redactError(fmt.Errorf("ai: openai decode response: %w", err), req)
		}
		if decoded.Error != nil {
			return &ProviderError{Provider: "openai", Type: decoded.Error.Type, Message: p.redactMessage(decoded.Error.Message, req)}
		}
		if len(decoded.Choices) == 0 {
			return &ProviderError{Provider: "openai", Message: "response has no choices"}
		}
		msg := toMessage(decoded.Choices[0].Message)
		if msg.Reasoning != "" {
			if err := fn(Delta{Reasoning: msg.Reasoning}); err != nil {
				return err
			}
		}
		if msg.Content != "" {
			if err := fn(Delta{Content: msg.Content}); err != nil {
				return err
			}
		}
		return fn(Delta{ToolCalls: msg.ToolCalls, Usage: usagePtrFromOpenAI(decoded.Usage), Done: true})
	}

	decoder := newSSEDecoder(resp.Body)
	var (
		calls         = make(map[int]ToolCall)
		usage         *Usage
		bufferedBytes int
		sawStream     bool
	)
	for {
		frame, decodeErr := decoder.Next(ctx)
		if errors.Is(decodeErr, io.EOF) {
			break
		}
		if decodeErr != nil {
			if ctxErr := checkContext(ctx); ctxErr != nil {
				return ctxErr
			}
			if errors.Is(decodeErr, ErrStreamProtocol) {
				return p.redactError(fmt.Errorf("ai: openai stream: %w", decodeErr), req)
			}
			return p.redactError(wrapRequestError("openai", decodeErr), req)
		}
		data := strings.TrimSpace(frame.Data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		sawStream = true
		var chunk openAIStreamChunk
		if err := jsonx.Unmarshal([]byte(data), &chunk); err != nil {
			return p.redactError(fmt.Errorf("%w: openai decode stream chunk: %w", ErrStreamProtocol, err), req)
		}
		if chunk.Error != nil {
			return &ProviderError{
				Provider: "openai",
				Type:     chunk.Error.Type,
				Message:  p.redactMessage(chunk.Error.Message, req),
			}
		}
		if chunk.Usage != nil {
			if usage == nil {
				usage = &Usage{}
			}
			mergeUsage(usage, Usage(*chunk.Usage))
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		reasoning := choice.Delta.ReasoningContent
		if reasoning == "" {
			reasoning = choice.Delta.Reasoning
		}
		content := choice.Delta.Content
		var toolDeltas []ToolCallDelta
		for _, delta := range choice.Delta.ToolCalls {
			index := delta.Index
			if index < 0 || index > 64 {
				continue
			}
			args := delta.Function.Arguments
			if len(args) > 0 {
				if len(args) > maxStreamBufferedBytes-bufferedBytes {
					return fmt.Errorf("%w: openai stream tool call arguments exceed %d bytes", ErrStreamProtocol, maxStreamBufferedBytes)
				}
				bufferedBytes += len(args)
			}
			call := calls[index]
			if delta.ID != "" {
				call.ID = delta.ID
			}
			if delta.Function.Name != "" {
				call.Name = delta.Function.Name
			}
			call.Arguments = append(call.Arguments, []byte(args)...)
			calls[index] = call
			if p.streamToolCalls {
				toolDeltas = append(toolDeltas, ToolCallDelta{
					Index:     index,
					ID:        delta.ID,
					Name:      delta.Function.Name,
					Arguments: args,
				})
			}
		}
		if reasoning != "" || content != "" || len(toolDeltas) > 0 {
			if err := fn(Delta{Reasoning: reasoning, Content: content, ToolCallDeltas: toolDeltas}); err != nil {
				return err
			}
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if !sawStream {
		return &ProviderError{Provider: "openai", Message: "stream ended without data"}
	}
	finalCalls := sortedToolCalls(calls)
	return fn(Delta{ToolCalls: finalCalls, Usage: usage, Done: true})
}

func (p *OpenAIProvider) newRequest(ctx context.Context, req Request, stream bool) (*http.Request, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.model
	}
	if model == "" {
		return nil, errors.New("ai: openai model is empty")
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}
	messages, err := toOpenAIRequestMessages(req.Messages)
	if err != nil {
		return nil, err
	}
	body := openAIRequest{
		Model:          model,
		Messages:       messages,
		Tools:          toOpenAITools(req.Tools),
		MaxTokens:      maxTokens,
		Stream:         stream,
		ResponseFormat: toOpenAIResponseFormat(req.ResponseFormat),
	}
	if stream {
		body.StreamOptions = &openAIStreamOptions{IncludeUsage: true}
	}
	effort := p.reasoningEffort
	if req.Reasoning != nil && strings.TrimSpace(req.Reasoning.Effort) != "" {
		effort = strings.ToLower(strings.TrimSpace(req.Reasoning.Effort))
	}
	body.ReasoningEffort = effort
	raw, err := jsonx.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("ai: openai encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("ai: openai request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	return httpReq, nil
}

type openAIRequest struct {
	Model           string                 `json:"model"`
	Messages        []openAIRequestMessage `json:"messages"`
	Tools           []openAITool           `json:"tools,omitempty"`
	MaxTokens       int                    `json:"max_tokens,omitzero"`
	Stream          bool                   `json:"stream,omitzero"`
	StreamOptions   *openAIStreamOptions   `json:"stream_options,omitempty"`
	ResponseFormat  *openAIResponseFormat  `json:"response_format,omitempty"`
	ReasoningEffort string                 `json:"reasoning_effort,omitempty"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitzero"`
}

type openAIResponseFormat struct {
	Type       string            `json:"type"`
	JSONSchema *openAIJSONSchema `json:"json_schema,omitempty"`
}

type openAIJSONSchema struct {
	Name   string     `json:"name"`
	Schema RawMessage `json:"schema"`
	Strict bool       `json:"strict,omitempty"`
}

func toOpenAIResponseFormat(format *ResponseFormat) *openAIResponseFormat {
	if format == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(format.Type)) {
	case "text":
		return &openAIResponseFormat{Type: "text"}
	case "json_object":
		return &openAIResponseFormat{Type: "json_object"}
	case "json_schema":
		return &openAIResponseFormat{
			Type: "json_schema",
			JSONSchema: &openAIJSONSchema{
				Name:   strings.TrimSpace(format.Name),
				Schema: format.Schema,
				Strict: format.Strict,
			},
		}
	default:
		return &openAIResponseFormat{Type: strings.ToLower(strings.TrimSpace(format.Type))}
	}
}

type openAIRequestMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIContentPart struct {
	Type       string            `json:"type"`
	Text       string            `json:"text,omitempty"`
	ImageURL   *openAIImageURL   `json:"image_url,omitempty"`
	InputAudio *openAIInputAudio `json:"input_audio,omitempty"`
	File       *openAIFile       `json:"file,omitempty"`
}

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAIInputAudio struct {
	Data   string `json:"data"`
	Format string `json:"format"`
}

type openAIFile struct {
	FileName string `json:"filename,omitempty"`
	FileData string `json:"file_data"`
}

type openAIMessage struct {
	Role             string           `json:"role"`
	Content          string           `json:"content,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	Reasoning        string           `json:"reasoning,omitempty"`
	Name             string           `json:"name,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIFunction struct {
	Name        string     `json:"name,omitempty"`
	Description string     `json:"description,omitempty"`
	Parameters  RawMessage `json:"parameters,omitempty"`
	Arguments   string     `json:"arguments,omitempty"`
}

type openAIToolCall struct {
	ID       string         `json:"id,omitempty"`
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message      openAIMessage `json:"message"`
		FinishReason string        `json:"finish_reason,omitempty"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
	Error *openAIError `json:"error,omitempty"`
}

type openAIUsage struct {
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens,omitempty"`
}

func usageFromOpenAI(usage *openAIUsage) Usage {
	if usage == nil {
		return Usage{}
	}
	return Usage(*usage)
}

func usagePtrFromOpenAI(usage *openAIUsage) *Usage {
	if usage == nil {
		return nil
	}
	converted := Usage(*usage)
	return &converted
}

func mergeUsage(dst *Usage, src Usage) {
	if dst == nil {
		return
	}
	if src.PromptTokens > 0 {
		dst.PromptTokens = src.PromptTokens
	}
	if src.CompletionTokens > 0 {
		dst.CompletionTokens = src.CompletionTokens
	}
	if src.TotalTokens > 0 {
		dst.TotalTokens = src.TotalTokens
	}
}

type openAIError struct {
	Message string `json:"message"`
	Type    string `json:"type,omitempty"`
	Code    any    `json:"code,omitempty"`
}

type openAIStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content,omitempty"`
			ReasoningContent string `json:"reasoning_content,omitempty"`
			Reasoning        string `json:"reasoning,omitempty"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id,omitempty"`
				Type     string `json:"type,omitempty"`
				Function struct {
					Name      string `json:"name,omitempty"`
					Arguments string `json:"arguments,omitempty"`
				} `json:"function"`
			} `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason,omitempty"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage,omitempty"`
	Error *openAIError `json:"error,omitempty"`
}

func toOpenAIRequestMessages(messages []Message) ([]openAIRequestMessage, error) {
	out := make([]openAIRequestMessage, 0, len(messages))
	for _, msg := range messages {
		item := openAIRequestMessage{
			Role:       string(msg.Role),
			Name:       msg.Name,
			ToolCallID: msg.ToolCallID,
		}
		for _, call := range msg.ToolCalls {
			args := normalizeArguments(call.Arguments)
			item.ToolCalls = append(item.ToolCalls, openAIToolCall{
				ID:   call.ID,
				Type: "function",
				Function: openAIFunction{
					Name:      call.Name,
					Arguments: string(args),
				},
			})
		}
		hasMedia := false
		for _, part := range msg.Parts {
			if part.Type != PartText {
				hasMedia = true
				break
			}
		}
		if !hasMedia {
			text := MessageText(msg)
			if text != "" {
				item.Content = text
			}
			out = append(out, item)
			continue
		}
		if msg.Role == RoleTool {
			return nil, &CapabilityError{
				Provider:   "openai",
				Capability: CapabilityMultimodalToolResults,
				Feature:    "multimodal_tool_results",
				Detail:     "OpenAI Chat Completions tool messages only support text content",
			}
		}
		parts, err := encodeOpenAIContentParts(MessageParts(msg))
		if err != nil {
			return nil, err
		}
		item.Content = parts
		out = append(out, item)
	}
	return out, nil
}

func encodeOpenAIContentParts(parts []ContentPart) ([]openAIContentPart, error) {
	out := make([]openAIContentPart, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case PartText:
			if part.Text != "" {
				out = append(out, openAIContentPart{Type: "text", Text: part.Text})
			}
		case PartImage:
			u := strings.TrimSpace(part.URL)
			if len(part.Data) > 0 {
				u = "data:" + NormalizeMIME(part.MIME) + ";base64," + base64.StdEncoding.EncodeToString(part.Data)
			}
			if u == "" {
				return nil, fmt.Errorf("%w: openai image part requires inline media bytes or url (media_hash=%s)", ErrMediaReferenceMissing, part.MediaHash)
			}
			out = append(out, openAIContentPart{Type: "image_url", ImageURL: &openAIImageURL{URL: u}})
		case PartAudio:
			var format string
			switch NormalizeMIME(part.MIME) {
			case "audio/mpeg", "audio/mp3":
				format = "mp3"
			case "audio/wav", "audio/x-wav":
				format = "wav"
			default:
				return nil, &CapabilityError{
					Provider:   "openai",
					Capability: CapabilityMultimodalInput,
					Feature:    "audio_input",
					Detail:     fmt.Sprintf("OpenAI input_audio does not support mime %q", part.MIME),
				}
			}
			if len(part.Data) == 0 {
				return nil, fmt.Errorf("%w: openai audio input requires inline media bytes (media_hash=%s); url-only audio is not supported", ErrMediaReferenceMissing, part.MediaHash)
			}
			out = append(out, openAIContentPart{
				Type:       "input_audio",
				InputAudio: &openAIInputAudio{Data: base64.StdEncoding.EncodeToString(part.Data), Format: format},
			})
		case PartFile:
			if len(part.Data) == 0 {
				return nil, fmt.Errorf("%w: openai file input requires inline media bytes (media_hash=%s); url-only files are not supported", ErrMediaReferenceMissing, part.MediaHash)
			}
			name := strings.TrimSpace(part.Name)
			if name == "" {
				name = "file"
			}
			out = append(out, openAIContentPart{
				Type: "file",
				File: &openAIFile{
					FileName: name,
					FileData: "data:" + NormalizeMIME(part.MIME) + ";base64," + base64.StdEncoding.EncodeToString(part.Data),
				},
			})
		default:
			return nil, fmt.Errorf("%w: unsupported openai content part type %q", ErrInvalidContent, part.Type)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: openai content parts are empty", ErrInvalidContent)
	}
	return out, nil
}

func toOpenAITools(tools []Tool) []openAITool {
	out := make([]openAITool, 0, len(tools))
	for _, tool := range tools {
		params := tool.Schema
		if len(params) == 0 || !params.IsValid() {
			params = RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, openAITool{
			Type: "function",
			Function: openAIFunction{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  params,
			},
		})
	}
	return out
}

func toMessage(msg openAIMessage) Message {
	out := Message{
		Role:       Role(msg.Role),
		Content:    msg.Content,
		Reasoning:  msg.ReasoningContent,
		Name:       msg.Name,
		ToolCallID: msg.ToolCallID,
	}
	if out.Reasoning == "" {
		out.Reasoning = msg.Reasoning
	}
	if out.Role == "" {
		out.Role = RoleAssistant
	}
	for i, call := range msg.ToolCalls {
		id := call.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", i+1)
		}
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:        id,
			Name:      call.Function.Name,
			Arguments: normalizeArguments(RawMessage(call.Function.Arguments)),
		})
	}
	return out
}

func sortedToolCalls(calls map[int]ToolCall) []ToolCall {
	if len(calls) == 0 {
		return nil
	}
	indexes := make([]int, 0, len(calls))
	for index := range calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	out := make([]ToolCall, 0, len(indexes))
	for i, index := range indexes {
		call := calls[index]
		if call.ID == "" {
			call.ID = fmt.Sprintf("call_%d", i+1)
		}
		call.Arguments = normalizeArguments(call.Arguments)
		out = append(out, call)
	}
	return out
}

func normalizeArguments(raw RawMessage) RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !RawMessage(trimmed).IsValid() {
		return RawMessage(`{}`)
	}
	return RawMessage(append([]byte(nil), trimmed...))
}

func providerHTTPErrorWithNow(provider string, resp *http.Response, req Request, apiKey string, now func() time.Time) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	message := strings.TrimSpace(string(body))
	var decoded struct {
		Message string `json:"message,omitempty"`
		Type    string `json:"type,omitempty"`
		Code    any    `json:"code,omitempty"`
		Error   *struct {
			Message string `json:"message"`
			Type    string `json:"type,omitempty"`
			Code    any    `json:"code,omitempty"`
		} `json:"error,omitempty"`
	}
	if jsonx.Unmarshal(body, &decoded) == nil {
		switch {
		case decoded.Error != nil && strings.TrimSpace(decoded.Error.Message) != "":
			message = decoded.Error.Message
			if decoded.Error.Type != "" {
				decoded.Type = decoded.Error.Type
			}
		case strings.TrimSpace(decoded.Message) != "":
			message = decoded.Message
		}
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	message = redactProviderMessage(message, apiKey, req)
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), now)
	return &ProviderError{Provider: provider, Status: resp.StatusCode, Message: message, Type: decoded.Type, RetryAfter: retryAfter}
}

func (p *OpenAIProvider) httpError(resp *http.Response, req Request) error {
	return providerHTTPErrorWithNow("openai", resp, req, p.apiKey, p.now)
}

func (p *OpenAIProvider) redactMessage(message string, req Request) string {
	return redactProviderMessage(message, p.apiKey, req)
}

func (p *OpenAIProvider) redactError(err error, req Request) error {
	return redactProviderError(err, p.apiKey, req)
}

func decodeLimitedJSON(r io.Reader, out any) error {
	raw, err := io.ReadAll(io.LimitReader(r, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxResponseBytes {
		return errors.New("response exceeds size limit")
	}
	return jsonx.Unmarshal(raw, out)
}

func wrapRequestError(provider string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || isTimeout(err) {
		return fmt.Errorf("ai: %s request: %w", provider, err)
	}
	return fmt.Errorf("ai: %s request: %w", provider, err)
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// newEndpointHTTPClient 构造带重定向策略的默认客户端。
//
// 初始端点已校验为 https 或回环 http；重定向同样必须留在兼容端点边界内，
// 避免 https→http 降级或把请求（及自定义头）重定向到其它主机。调用方注入的
// HTTPClient 保持原样，由调用方自行负责其传输与重定向策略。
func newEndpointHTTPClient(timeout time.Duration, allowInsecureHTTP bool) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return checkEndpointRedirect(req, via, allowInsecureHTTP)
		},
	}
}

func checkEndpointRedirect(req *http.Request, via []*http.Request, allowInsecureHTTP bool) error {
	if len(via) >= 10 {
		return errors.New("ai: stopped after 10 redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("ai: invalid redirect")
	}
	switch scheme := strings.ToLower(req.URL.Scheme); scheme {
	case "https":
	case "http":
		if !allowInsecureHTTP && !isLoopbackHost(req.URL.Hostname()) {
			return fmt.Errorf("ai: redirect to insecure endpoint rejected: %s", req.URL.Host)
		}
	default:
		return fmt.Errorf("ai: redirect scheme %q rejected", req.URL.Scheme)
	}
	host := strings.TrimSpace(req.URL.Hostname())
	if host == "" {
		return errors.New("ai: redirect has no host")
	}
	if len(via) > 0 && via[0] != nil && via[0].URL != nil {
		origin := strings.TrimSpace(via[0].URL.Hostname())
		if origin != "" && !strings.EqualFold(origin, host) {
			return fmt.Errorf("ai: redirect to different host rejected: %s", req.URL.Host)
		}
	}
	return nil
}
