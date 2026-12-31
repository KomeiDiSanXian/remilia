package ai

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	defaultAnthropicBaseURL   = "https://api.anthropic.com/v1"
	defaultAnthropicVersion   = "2023-06-01"
	defaultAnthropicTimeout   = 30 * time.Second
	defaultAnthropicMaxTokens = 1024
)

// AnthropicConfig 是 Anthropic Messages API 兼容端点的配置。
type AnthropicConfig struct {
	BaseURL       string
	APIKey        string
	APIVersion    string
	Model         string
	Timeout       time.Duration
	MaxTokens     int
	ContentLimits *ContentLimits
	Now           func() time.Time
	HTTPClient    *http.Client
}

// AnthropicProvider 是 Anthropic Messages API 兼容客户端。
type AnthropicProvider struct {
	baseURL    string
	apiKey     string
	apiVersion string
	model      string
	maxTokens  int
	limits     ContentLimits
	now        func() time.Time
	client     *http.Client
}

// NewAnthropicProvider 校验配置并创建提供方；不做任何网络连接。
func NewAnthropicProvider(cfg AnthropicConfig) (*AnthropicProvider, error) {
	base, err := normalizeEndpointBaseURL("anthropic", cfg.BaseURL, defaultAnthropicBaseURL)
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
	version := strings.TrimSpace(cfg.APIVersion)
	if version == "" {
		version = defaultAnthropicVersion
	}
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultAnthropicTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = newEndpointHTTPClient(timeout, false)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &AnthropicProvider{
		baseURL:    base,
		apiKey:     strings.TrimSpace(cfg.APIKey),
		apiVersion: version,
		model:      strings.TrimSpace(cfg.Model),
		maxTokens:  maxTokens,
		limits:     limits,
		now:        now,
		client:     client,
	}, nil
}

// ProviderName 实现 NamedProvider。
func (p *AnthropicProvider) ProviderName() string { return "anthropic" }

// Capabilities 实现 CapabilityProvider。
//
// Anthropic 兼容 Messages API：支持文本、流式、工具调用增量、多模态输入与
// 工具结果、模型列表、推理（extended thinking）；嵌套嵌入接口与结构化输出
// 不在此 Provider 内（查询/请求返回 typed unsupported error）。
func (p *AnthropicProvider) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Chat:                  true,
		Stream:                true,
		ToolCallStreaming:     true,
		MultimodalInput:       true,
		MultimodalToolResults: true,
		ModelListing:          true,
		Reasoning:             true,
	}
}

// Model 返回默认模型。
func (p *AnthropicProvider) Model() string {
	if p == nil {
		return ""
	}
	return p.model
}

// Chat 实现 Provider。
func (p *AnthropicProvider) Chat(ctx context.Context, req Request) (Response, error) {
	if p == nil || p.client == nil {
		return Response{}, errors.New("ai: anthropic provider is not initialized")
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
		return Response{}, p.redactError(wrapRequestError("anthropic", err), req)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Response{}, p.httpError(resp, req)
	}
	var decoded anthropicResponse
	if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
		return Response{}, p.redactError(fmt.Errorf("ai: anthropic decode response: %w", err), req)
	}
	if decoded.Error != nil {
		return Response{}, p.providerErrorFor(decoded.Error, 0, req)
	}
	message, finish, err := toAnthropicMessage(decoded)
	if err != nil {
		return Response{}, p.redactError(err, req)
	}
	return Response{
		Message:      message,
		Usage:        toAnthropicUsageValue(decoded.Usage),
		Model:        decoded.Model,
		FinishReason: finish,
	}, nil
}

// Stream 实现 Provider。
func (p *AnthropicProvider) Stream(ctx context.Context, req Request, fn func(Delta) error) error {
	if p == nil || p.client == nil {
		return errors.New("ai: anthropic provider is not initialized")
	}
	if fn == nil {
		return errors.New("ai: anthropic stream callback is nil")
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
		return p.redactError(wrapRequestError("anthropic", err), req)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return p.httpError(resp, req)
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		var decoded anthropicResponse
		if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
			return p.redactError(fmt.Errorf("ai: anthropic decode response: %w", err), req)
		}
		if decoded.Error != nil {
			return p.providerErrorFor(decoded.Error, 0, req)
		}
		msg, _, err := toAnthropicMessage(decoded)
		if err != nil {
			return p.redactError(err, req)
		}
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
		return fn(Delta{ToolCalls: msg.ToolCalls, ThinkingBlocks: msg.ThinkingBlocks, Usage: anthropicUsagePtr(decoded.Usage), Done: true})
	}

	decoder := newSSEDecoder(resp.Body)
	type toolState struct {
		id   string
		name string
		args bytes.Buffer
	}
	type thinkingState struct {
		kind      string
		thinking  strings.Builder
		signature strings.Builder
		data      string
	}
	toolStates := make(map[int]*toolState)
	thinkingStates := make(map[int]*thinkingState)
	blockKinds := make(map[int]string)
	var (
		usage         anthropicUsage
		hasUsage      bool
		bufferedBytes int
		sawEvent      bool
	)
	addBuffered := func(n int) error {
		if n <= 0 {
			return nil
		}
		if n > maxStreamBufferedBytes-bufferedBytes {
			return fmt.Errorf("%w: anthropic stream buffered content exceeds %d bytes", ErrStreamProtocol, maxStreamBufferedBytes)
		}
		bufferedBytes += n
		return nil
	}
	emitFinal := func() error {
		finalCalls := make([]ToolCall, 0, len(toolStates))
		indexes := make([]int, 0, len(toolStates))
		for index := range toolStates {
			indexes = append(indexes, index)
		}
		sort.Ints(indexes)
		for i, index := range indexes {
			state := toolStates[index]
			id := strings.TrimSpace(state.id)
			if id == "" {
				id = fmt.Sprintf("call_%d", i+1)
			}
			finalCalls = append(finalCalls, ToolCall{
				ID:        id,
				Name:      state.name,
				Arguments: normalizeArguments(RawMessage(state.args.Bytes())),
			})
		}
		thinkingIndexes := make([]int, 0, len(thinkingStates))
		for index := range thinkingStates {
			thinkingIndexes = append(thinkingIndexes, index)
		}
		sort.Ints(thinkingIndexes)
		var thinkingBlocks []ThinkingBlock
		for _, index := range thinkingIndexes {
			state := thinkingStates[index]
			if state == nil {
				continue
			}
			switch state.kind {
			case "thinking":
				if state.thinking.Len() == 0 && state.signature.Len() == 0 {
					continue
				}
				thinkingBlocks = append(thinkingBlocks, ThinkingBlock{
					Type:      "thinking",
					Thinking:  state.thinking.String(),
					Signature: state.signature.String(),
				})
			case "redacted_thinking":
				if state.data == "" {
					continue
				}
				thinkingBlocks = append(thinkingBlocks, ThinkingBlock{Type: "redacted_thinking", Data: state.data})
			}
		}
		var converted *Usage
		if hasUsage {
			value := toAnthropicUsage(usage)
			converted = &value
		}
		return fn(Delta{ToolCalls: finalCalls, ThinkingBlocks: thinkingBlocks, Usage: converted, Done: true})
	}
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
				return p.redactError(fmt.Errorf("ai: anthropic stream: %w", decodeErr), req)
			}
			return p.redactError(wrapRequestError("anthropic", decodeErr), req)
		}
		data := strings.TrimSpace(frame.Data)
		if data == "" {
			continue
		}
		eventType := strings.TrimSpace(frame.Event)
		var envelope struct {
			Type string `json:"type"`
		}
		if err := jsonx.Unmarshal([]byte(data), &envelope); err != nil {
			return p.redactError(fmt.Errorf("%w: anthropic decode stream event: %v", ErrStreamProtocol, err), req)
		}
		if eventType == "" {
			eventType = envelope.Type
		}
		switch eventType {
		case "ping":
			continue
		case "message_start":
			sawEvent = true
			var payload struct {
				Message struct {
					Model string          `json:"model,omitempty"`
					Usage *anthropicUsage `json:"usage"`
				} `json:"message"`
			}
			if err := jsonx.Unmarshal([]byte(data), &payload); err != nil {
				return p.redactError(fmt.Errorf("%w: anthropic decode message_start: %v", ErrStreamProtocol, err), req)
			}
			if payload.Message.Usage != nil {
				hasUsage = true
				if payload.Message.Usage.InputTokens > 0 || payload.Message.Usage.OutputTokens > 0 {
					usage.InputTokens = payload.Message.Usage.InputTokens
					usage.OutputTokens = payload.Message.Usage.OutputTokens
				}
			}
		case "content_block_start":
			sawEvent = true
			var payload struct {
				Index        int `json:"index"`
				ContentBlock struct {
					Type      string     `json:"type"`
					Text      string     `json:"text,omitempty"`
					Thinking  string     `json:"thinking,omitempty"`
					Signature string     `json:"signature,omitempty"`
					Data      string     `json:"data,omitempty"`
					ID        string     `json:"id,omitempty"`
					Name      string     `json:"name,omitempty"`
					Input     RawMessage `json:"input,omitempty"`
				} `json:"content_block"`
			}
			if err := jsonx.Unmarshal([]byte(data), &payload); err != nil {
				return p.redactError(fmt.Errorf("%w: anthropic decode content_block_start: %v", ErrStreamProtocol, err), req)
			}
			index := payload.Index
			if err := validateAnthropicBlockIndex(index); err != nil {
				return err
			}
			blockKinds[index] = payload.ContentBlock.Type
			switch payload.ContentBlock.Type {
			case "thinking", "redacted_thinking":
				if err := addBuffered(len(payload.ContentBlock.Thinking) + len(payload.ContentBlock.Signature) + len(payload.ContentBlock.Data)); err != nil {
					return err
				}
				state := &thinkingState{
					kind: payload.ContentBlock.Type,
					data: payload.ContentBlock.Data,
				}
				state.thinking.WriteString(payload.ContentBlock.Thinking)
				state.signature.WriteString(payload.ContentBlock.Signature)
				thinkingStates[index] = state
			}
			switch payload.ContentBlock.Type {
			case "tool_use":
				state := &toolState{id: payload.ContentBlock.ID, name: payload.ContentBlock.Name}
				if len(payload.ContentBlock.Input) > 0 {
					trimmed := bytes.TrimSpace(payload.ContentBlock.Input)
					if string(trimmed) != "{}" && string(trimmed) != "null" {
						if err := addBuffered(len(trimmed)); err != nil {
							return err
						}
						state.args.Write(trimmed)
					}
				}
				toolStates[index] = state
				if err := fn(Delta{ToolCallDeltas: []ToolCallDelta{{
					Index: index,
					ID:    state.id,
					Name:  state.name,
				}}}); err != nil {
					return err
				}
			case "text":
				if payload.ContentBlock.Text != "" {
					if err := fn(Delta{Content: payload.ContentBlock.Text}); err != nil {
						return err
					}
				}
			case "thinking":
				if payload.ContentBlock.Thinking != "" {
					if err := fn(Delta{Reasoning: payload.ContentBlock.Thinking}); err != nil {
						return err
					}
				}
			}
		case "content_block_delta":
			sawEvent = true
			var payload struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text,omitempty"`
					PartialJSON string `json:"partial_json,omitempty"`
					Thinking    string `json:"thinking,omitempty"`
					Signature   string `json:"signature,omitempty"`
				} `json:"delta"`
			}
			if err := jsonx.Unmarshal([]byte(data), &payload); err != nil {
				return p.redactError(fmt.Errorf("%w: anthropic decode content_block_delta: %v", ErrStreamProtocol, err), req)
			}
			index := payload.Index
			if err := validateAnthropicBlockIndex(index); err != nil {
				return err
			}
			switch payload.Delta.Type {
			case "text_delta":
				if payload.Delta.Text != "" {
					if err := fn(Delta{Content: payload.Delta.Text}); err != nil {
						return err
					}
				}
			case "input_json_delta":
				if err := addBuffered(len(payload.Delta.PartialJSON)); err != nil {
					return err
				}
				state := toolStates[index]
				if state == nil {
					state = &toolState{}
					toolStates[index] = state
					blockKinds[index] = "tool_use"
				}
				state.args.WriteString(payload.Delta.PartialJSON)
				if err := fn(Delta{ToolCallDeltas: []ToolCallDelta{{
					Index:     index,
					Arguments: payload.Delta.PartialJSON,
				}}}); err != nil {
					return err
				}
			case "thinking_delta":
				if err := addBuffered(len(payload.Delta.Thinking)); err != nil {
					return err
				}
				if state := thinkingStates[index]; state != nil {
					state.thinking.WriteString(payload.Delta.Thinking)
				} else {
					state = &thinkingState{kind: "thinking"}
					state.thinking.WriteString(payload.Delta.Thinking)
					thinkingStates[index] = state
				}
				if payload.Delta.Thinking != "" {
					if err := fn(Delta{Reasoning: payload.Delta.Thinking}); err != nil {
						return err
					}
				}
			case "signature_delta":
				if err := addBuffered(len(payload.Delta.Signature)); err != nil {
					return err
				}
				state := thinkingStates[index]
				if state == nil {
					state = &thinkingState{kind: "thinking"}
					thinkingStates[index] = state
				}
				state.signature.WriteString(payload.Delta.Signature)
			default:
				// 未知 delta 类型忽略，保持流可继续。
			}
		case "content_block_stop":
			sawEvent = true
			var payload struct {
				Index int `json:"index"`
			}
			if err := jsonx.Unmarshal([]byte(data), &payload); err != nil {
				return p.redactError(fmt.Errorf("%w: anthropic decode content_block_stop: %v", ErrStreamProtocol, err), req)
			}
			if err := validateAnthropicBlockIndex(payload.Index); err != nil {
				return err
			}
		case "message_delta":
			sawEvent = true
			var payload struct {
				Delta struct {
					StopReason string `json:"stop_reason,omitempty"`
				} `json:"delta"`
				Usage *anthropicUsage `json:"usage"`
			}
			if err := jsonx.Unmarshal([]byte(data), &payload); err != nil {
				return p.redactError(fmt.Errorf("%w: anthropic decode message_delta: %v", ErrStreamProtocol, err), req)
			}
			if payload.Usage != nil {
				hasUsage = true
				if payload.Usage.OutputTokens > 0 {
					usage.OutputTokens = payload.Usage.OutputTokens
				}
				if payload.Usage.InputTokens > 0 {
					usage.InputTokens = payload.Usage.InputTokens
				}
			}
		case "message_stop":
			return emitFinal()
		case "error":
			var payload struct {
				Error *anthropicErrorDetail `json:"error"`
			}
			if err := jsonx.Unmarshal([]byte(data), &payload); err != nil {
				return p.redactError(fmt.Errorf("%w: anthropic decode error event: %v", ErrStreamProtocol, err), req)
			}
			if payload.Error == nil {
				return &ProviderError{Provider: "anthropic", Message: "stream error"}
			}
			return p.providerErrorFor(payload.Error, 0, req)
		default:
			// 未知事件忽略。
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if !sawEvent {
		return &ProviderError{Provider: "anthropic", Message: "stream ended without data"}
	}
	return fmt.Errorf("%w: anthropic stream ended before message_stop", ErrStreamProtocol)
}

func (p *AnthropicProvider) newRequest(ctx context.Context, req Request, stream bool) (*http.Request, error) {
	payload, err := p.buildRequest(req, stream)
	if err != nil {
		return nil, err
	}
	raw, err := jsonx.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("ai: anthropic encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/messages", bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("ai: anthropic request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	httpReq.Header.Set("anthropic-version", p.apiVersion)
	if p.apiKey != "" {
		httpReq.Header.Set("x-api-key", p.apiKey)
	}
	return httpReq, nil
}

type anthropicRequest struct {
	Model     string             `json:"model"`
	MaxTokens int                `json:"max_tokens"`
	System    string             `json:"system,omitempty"`
	Messages  []anthropicMessage `json:"messages"`
	Tools     []anthropicTool    `json:"tools,omitempty"`
	Stream    bool               `json:"stream,omitzero"`
	Thinking  *anthropicThinking `json:"thinking,omitempty"`
}

type anthropicMessage struct {
	Role    string           `json:"role"`
	Content []anthropicBlock `json:"content"`
}

type anthropicBlock struct {
	Type      string           `json:"type"`
	Text      string           `json:"text,omitempty"`
	Thinking  string           `json:"thinking,omitempty"`
	Signature string           `json:"signature,omitempty"`
	Data      string           `json:"data,omitempty"`
	Source    *anthropicSource `json:"source,omitempty"`
	ID        string           `json:"id,omitempty"`
	Name      string           `json:"name,omitempty"`
	Input     RawMessage       `json:"input,omitempty"`
	ToolUseID string           `json:"tool_use_id,omitempty"`
	Content   []anthropicBlock `json:"content,omitempty"`
	Title     string           `json:"title,omitempty"`
}

type anthropicSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type anthropicTool struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	InputSchema RawMessage `json:"input_schema"`
}

type anthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens"`
}

func (p *AnthropicProvider) buildRequest(req Request, stream bool) (anthropicRequest, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.model
	}
	if model == "" {
		return anthropicRequest{}, errors.New("ai: anthropic model is empty")
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}
	out := anthropicRequest{
		Model:     model,
		MaxTokens: maxTokens,
		Stream:    stream,
	}
	var systemSections []string
	appendMessage := func(role string, blocks []anthropicBlock) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == role {
			out.Messages[n-1].Content = append(out.Messages[n-1].Content, blocks...)
			return
		}
		out.Messages = append(out.Messages, anthropicMessage{Role: role, Content: blocks})
	}
	for _, msg := range req.Messages {
		switch msg.Role {
		case RoleSystem:
			parts := MessageParts(msg)
			var text strings.Builder
			for _, part := range parts {
				if part.Type != PartText {
					return anthropicRequest{}, fmt.Errorf("%w: system message only supports text", ErrInvalidContent)
				}
				text.WriteString(part.Text)
			}
			if value := strings.TrimSpace(text.String()); value != "" {
				systemSections = append(systemSections, value)
			}
		case RoleUser:
			blocks, err := encodeAnthropicParts(MessageParts(msg))
			if err != nil {
				return anthropicRequest{}, err
			}
			appendMessage("user", blocks)
		case RoleAssistant:
			var blocks []anthropicBlock
			for _, block := range msg.ThinkingBlocks {
				switch block.Type {
				case "thinking":
					blocks = append(blocks, anthropicBlock{
						Type:      "thinking",
						Thinking:  block.Thinking,
						Signature: block.Signature,
					})
				case "redacted_thinking":
					blocks = append(blocks, anthropicBlock{Type: "redacted_thinking", Data: block.Data})
				}
			}
			if len(msg.ThinkingBlocks) == 0 && msg.Reasoning != "" {
				blocks = append(blocks, anthropicBlock{Type: "thinking", Thinking: msg.Reasoning})
			}
			for _, part := range MessageParts(msg) {
				if part.Type != PartText {
					return anthropicRequest{}, fmt.Errorf("%w: assistant message only supports text and tool calls", ErrInvalidContent)
				}
				if part.Text != "" {
					blocks = append(blocks, anthropicBlock{Type: "text", Text: part.Text})
				}
			}
			for _, call := range msg.ToolCalls {
				blocks = append(blocks, anthropicBlock{
					Type:  "tool_use",
					ID:    call.ID,
					Name:  call.Name,
					Input: normalizeArguments(call.Arguments),
				})
			}
			appendMessage("assistant", blocks)
		case RoleTool:
			if strings.TrimSpace(msg.ToolCallID) == "" {
				return anthropicRequest{}, fmt.Errorf("%w: anthropic tool result requires tool_call_id", ErrInvalidRequest)
			}
			inner, err := encodeAnthropicParts(MessageParts(msg))
			if err != nil {
				return anthropicRequest{}, err
			}
			if len(inner) == 0 {
				inner = []anthropicBlock{{Type: "text", Text: ""}}
			}
			appendMessage("user", []anthropicBlock{{
				Type:      "tool_result",
				ToolUseID: msg.ToolCallID,
				Content:   inner,
			}})
		default:
			return anthropicRequest{}, fmt.Errorf("%w: unsupported role %q", ErrInvalidContent, msg.Role)
		}
	}
	out.System = strings.Join(systemSections, "\n\n")
	for _, tool := range req.Tools {
		schema := tool.Schema
		if len(schema) == 0 || !schema.IsValid() {
			schema = RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, anthropicTool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: schema,
		})
	}
	if req.Reasoning != nil {
		budget := AnthropicReasoningBudget(req.Reasoning.Effort, req.Reasoning.BudgetTokens)
		if maxTokens <= 1024 {
			return anthropicRequest{}, fmt.Errorf("%w: anthropic reasoning requires max_tokens > 1024", ErrInvalidRequest)
		}
		if budget >= maxTokens {
			return anthropicRequest{}, fmt.Errorf("%w: anthropic reasoning budget_tokens (%d) must be less than max_tokens (%d)", ErrInvalidRequest, budget, maxTokens)
		}
		out.Thinking = &anthropicThinking{Type: "enabled", BudgetTokens: budget}
	}
	return out, nil
}

// AnthropicReasoningBudget 返回 Anthropic extended thinking 的有效预算：
// 显式 BudgetTokens 优先，否则按 low/medium/high 映射 1024/4096/8192，
// 最小 1024。调用方可用它保证预算严格小于 max_tokens。
func AnthropicReasoningBudget(effort string, budgetTokens int) int {
	budget := budgetTokens
	if budget <= 0 {
		switch strings.ToLower(strings.TrimSpace(effort)) {
		case "high":
			budget = 8192
		case "medium":
			budget = 4096
		default:
			budget = 1024
		}
	}
	if budget < 1024 {
		budget = 1024
	}
	return budget
}

func encodeAnthropicParts(parts []ContentPart) ([]anthropicBlock, error) {
	out := make([]anthropicBlock, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case PartText:
			if part.Text != "" {
				out = append(out, anthropicBlock{Type: "text", Text: part.Text})
			}
		case PartImage:
			source, err := anthropicMediaSource(part)
			if err != nil {
				return nil, err
			}
			out = append(out, anthropicBlock{Type: "image", Source: source})
		case PartFile:
			source, err := anthropicMediaSource(part)
			if err != nil {
				return nil, err
			}
			out = append(out, anthropicBlock{Type: "document", Source: source, Title: part.Name})
		case PartAudio:
			return nil, &CapabilityError{
				Provider:   "anthropic",
				Capability: CapabilityMultimodalInput,
				Feature:    "audio_input",
				Detail:     "Anthropic Messages API does not support audio content parts",
			}
		default:
			return nil, fmt.Errorf("%w: unsupported anthropic content part type %q", ErrInvalidContent, part.Type)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: message has no encodable content parts", ErrInvalidContent)
	}
	return out, nil
}

func anthropicMediaSource(part ContentPart) (*anthropicSource, error) {
	if len(part.Data) > 0 {
		return &anthropicSource{
			Type:      "base64",
			MediaType: NormalizeMIME(part.MIME),
			Data:      base64.StdEncoding.EncodeToString(part.Data),
		}, nil
	}
	if u := strings.TrimSpace(part.URL); u != "" {
		return &anthropicSource{Type: "url", URL: u}, nil
	}
	return nil, fmt.Errorf("%w: anthropic %s part requires inline media bytes or url (media_hash=%s)", ErrMediaReferenceMissing, part.Type, part.MediaHash)
}

type anthropicUsage struct {
	InputTokens  int `json:"input_tokens,omitempty"`
	OutputTokens int `json:"output_tokens,omitempty"`
}

func toAnthropicUsage(usage anthropicUsage) Usage {
	return Usage{
		PromptTokens:     usage.InputTokens,
		CompletionTokens: usage.OutputTokens,
		TotalTokens:      usage.InputTokens + usage.OutputTokens,
	}
}

func toAnthropicUsageValue(usage *anthropicUsage) Usage {
	if usage == nil {
		return Usage{}
	}
	return toAnthropicUsage(*usage)
}

func anthropicUsagePtr(usage *anthropicUsage) *Usage {
	if usage == nil {
		return nil
	}
	converted := toAnthropicUsage(*usage)
	return &converted
}

type anthropicErrorDetail struct {
	Type    string `json:"type,omitempty"`
	Message string `json:"message"`
}

type anthropicResponse struct {
	ID         string                   `json:"id"`
	Type       string                   `json:"type"`
	Role       string                   `json:"role"`
	Model      string                   `json:"model"`
	Content    []anthropicResponseBlock `json:"content"`
	StopReason string                   `json:"stop_reason"`
	Usage      *anthropicUsage          `json:"usage"`
	Error      *anthropicErrorDetail    `json:"error,omitempty"`
}

type anthropicResponseBlock struct {
	Type      string     `json:"type"`
	Text      string     `json:"text,omitempty"`
	Thinking  string     `json:"thinking,omitempty"`
	Signature string     `json:"signature,omitempty"`
	Data      string     `json:"data,omitempty"`
	ID        string     `json:"id,omitempty"`
	Name      string     `json:"name,omitempty"`
	Input     RawMessage `json:"input,omitempty"`
}

const maxAnthropicBlockIndex = 1023

func validateAnthropicBlockIndex(index int) error {
	if index < 0 || index > maxAnthropicBlockIndex {
		return fmt.Errorf("%w: anthropic content block index %d out of range", ErrStreamProtocol, index)
	}
	return nil
}

func toAnthropicMessage(decoded anthropicResponse) (Message, string, error) {
	out := Message{Role: RoleAssistant}
	var text, reasoning strings.Builder
	toolIndex := 0
	for _, block := range decoded.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "thinking":
			reasoning.WriteString(block.Thinking)
			out.ThinkingBlocks = append(out.ThinkingBlocks, ThinkingBlock{
				Type:      "thinking",
				Thinking:  block.Thinking,
				Signature: block.Signature,
			})
		case "redacted_thinking":
			out.ThinkingBlocks = append(out.ThinkingBlocks, ThinkingBlock{
				Type: "redacted_thinking",
				Data: block.Data,
			})
		case "tool_use":
			id := strings.TrimSpace(block.ID)
			if id == "" {
				id = fmt.Sprintf("call_%d", toolIndex+1)
			}
			toolIndex++
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:        id,
				Name:      block.Name,
				Arguments: normalizeArguments(block.Input),
			})
		default:
			// 未知 block 忽略。
		}
	}
	out.Content = text.String()
	out.Reasoning = reasoning.String()
	return out, decoded.StopReason, nil
}

func (p *AnthropicProvider) httpError(resp *http.Response, req Request) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	var envelope struct {
		Type  string                `json:"type"`
		Error *anthropicErrorDetail `json:"error"`
	}
	message := strings.TrimSpace(string(body))
	detail := (*anthropicErrorDetail)(nil)
	if jsonx.Unmarshal(body, &envelope) == nil {
		if envelope.Error != nil {
			detail = envelope.Error
			if strings.TrimSpace(envelope.Error.Message) != "" {
				message = envelope.Error.Message
			}
		}
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	message = redactProviderMessage(message, p.apiKey, req)
	providerErr := &ProviderError{
		Provider:   "anthropic",
		Status:     resp.StatusCode,
		Message:    message,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), p.now),
	}
	if detail != nil {
		providerErr.Type = detail.Type
	}
	return providerErr
}

func (p *AnthropicProvider) redactError(err error, req Request) error {
	return redactProviderError(err, p.apiKey, req)
}

func (p *AnthropicProvider) providerErrorFor(detail *anthropicErrorDetail, status int, req Request) error {
	if detail == nil {
		detail = &anthropicErrorDetail{Message: "anthropic provider error"}
	}
	providerErr := &ProviderError{
		Provider: "anthropic",
		Status:   status,
		Type:     detail.Type,
		Message:  redactProviderMessage(detail.Message, p.apiKey, req),
	}
	switch detail.Type {
	case "overloaded_error":
		providerErr.Status = 529
		providerErr.Transient = true
	case "rate_limit_error":
		providerErr.Status = 429
		providerErr.Transient = true
	case "api_error":
		providerErr.Status = 500
		providerErr.Transient = true
	case "authentication_error":
		if providerErr.Status == 0 {
			providerErr.Status = http.StatusUnauthorized
		}
	case "permission_error":
		if providerErr.Status == 0 {
			providerErr.Status = http.StatusForbidden
		}
	case "not_found_error":
		if providerErr.Status == 0 {
			providerErr.Status = http.StatusNotFound
		}
	case "invalid_request_error":
		if providerErr.Status == 0 {
			providerErr.Status = http.StatusBadRequest
		}
	}
	return providerErr
}

// ListModels 实现 ModelLister：Anthropic GET /models。
func (p *AnthropicProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
	if p == nil || p.client == nil {
		return nil, errors.New("ai: anthropic provider is not initialized")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	endpoint := p.baseURL + "/models?limit=1000"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, p.redactError(fmt.Errorf("ai: anthropic models request: %w", err), Request{})
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("anthropic-version", p.apiVersion)
	if p.apiKey != "" {
		httpReq.Header.Set("x-api-key", p.apiKey)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		if ctxErr := checkContext(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, p.redactError(wrapRequestError("anthropic", err), Request{})
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, p.httpError(resp, Request{})
	}
	var decoded struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name,omitempty"`
			CreatedAt   string `json:"created_at,omitempty"`
		} `json:"data"`
		Error *anthropicErrorDetail `json:"error,omitempty"`
	}
	if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
		return nil, p.redactError(fmt.Errorf("ai: anthropic decode models response: %w", err), Request{})
	}
	if decoded.Error != nil {
		return nil, p.providerErrorFor(decoded.Error, 0, Request{})
	}
	out := make([]ModelInfo, 0, len(decoded.Data))
	for _, item := range decoded.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		info := ModelInfo{ID: id, Provider: "anthropic", DisplayName: strings.TrimSpace(item.DisplayName)}
		if raw := strings.TrimSpace(item.CreatedAt); raw != "" {
			if created, err := time.Parse(time.RFC3339, raw); err == nil {
				info.CreatedAt = created.UTC()
			}
		}
		out = append(out, info)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

var _ Provider = (*AnthropicProvider)(nil)
var _ CapabilityProvider = (*AnthropicProvider)(nil)
var _ ModelLister = (*AnthropicProvider)(nil)
