package ai

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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
	// Timeout 是单次请求超时，默认 30s。
	Timeout time.Duration
	// MaxTokens 是默认回复上限；0 表示不发送该字段。
	MaxTokens int
	// HTTPClient 可用于测试注入；为空时按 Timeout 构造。
	HTTPClient *http.Client
}

// OpenAIProvider 是 OpenAI Chat Completions 兼容客户端。
//
// 只有调用 Chat/Stream 时才会访问网络；构造函数不做任何连接。
type OpenAIProvider struct {
	baseURL   string
	apiKey    string
	model     string
	maxTokens int
	client    *http.Client
}

// NewOpenAIProvider 校验配置并创建提供方。
func NewOpenAIProvider(cfg OpenAIConfig) (*OpenAIProvider, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = defaultOpenAIBaseURL
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("ai: openai base_url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("ai: openai base_url must be http(s), got %q", u.Scheme)
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("ai: openai base_url must use https unless it is loopback: %s", base)
	}
	if u.Host == "" {
		return nil, errors.New("ai: openai base_url has no host")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultOpenAITimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = newEndpointHTTPClient(timeout, false)
	}
	return &OpenAIProvider{
		baseURL:   strings.TrimRight(base, "/"),
		apiKey:    strings.TrimSpace(cfg.APIKey),
		model:     strings.TrimSpace(cfg.Model),
		maxTokens: cfg.MaxTokens,
		client:    client,
	}, nil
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
	httpReq, err := p.newRequest(ctx, req, false)
	if err != nil {
		return Response{}, err
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return Response{}, wrapRequestError("openai", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Response{}, providerHTTPError("openai", resp)
	}
	var decoded openAIResponse
	if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
		return Response{}, fmt.Errorf("ai: openai decode response: %w", err)
	}
	if decoded.Error != nil {
		return Response{}, &ProviderError{Provider: "openai", Message: decoded.Error.Message}
	}
	if len(decoded.Choices) == 0 {
		return Response{}, &ProviderError{Provider: "openai", Message: "response has no choices"}
	}
	choice := decoded.Choices[0]
	return Response{
		Message:      toMessage(choice.Message),
		Usage:        Usage(decoded.Usage),
		Model:        decoded.Model,
		FinishReason: choice.FinishReason,
	}, nil
}

// Stream 实现 Provider。仅支持 text/event-stream 与普通 JSON 回复。
func (p *OpenAIProvider) Stream(ctx context.Context, req Request, fn func(Delta) error) error {
	if p == nil || p.client == nil {
		return errors.New("ai: openai provider is not initialized")
	}
	if fn == nil {
		return errors.New("ai: openai stream callback is nil")
	}
	httpReq, err := p.newRequest(ctx, req, true)
	if err != nil {
		return err
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return wrapRequestError("openai", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return providerHTTPError("openai", resp)
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		var decoded openAIResponse
		if err := decodeLimitedJSON(resp.Body, &decoded); err != nil {
			return fmt.Errorf("ai: openai decode response: %w", err)
		}
		if decoded.Error != nil {
			return &ProviderError{Provider: "openai", Message: decoded.Error.Message}
		}
		if len(decoded.Choices) == 0 {
			return &ProviderError{Provider: "openai", Message: "response has no choices"}
		}
		msg := toMessage(decoded.Choices[0].Message)
		if msg.Content != "" {
			if err := fn(Delta{Content: msg.Content}); err != nil {
				return err
			}
		}
		usage := Usage(decoded.Usage)
		return fn(Delta{ToolCalls: msg.ToolCalls, Usage: &usage, Done: true})
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), maxResponseBytes)
	var (
		content   strings.Builder
		calls     = make(map[int]ToolCall)
		usage     Usage
		finish    string
		sawStream bool
	)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		sawStream = true
		var chunk openAIStreamChunk
		if err := jsonx.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("ai: openai decode stream chunk: %w", err)
		}
		if chunk.Error != nil {
			return &ProviderError{Provider: "openai", Message: chunk.Error.Message}
		}
		if chunk.Usage != nil {
			usage = Usage(*chunk.Usage)
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != "" {
			finish = choice.FinishReason
		}
		if choice.Delta.Content != "" {
			content.WriteString(choice.Delta.Content)
			if err := fn(Delta{Content: choice.Delta.Content}); err != nil {
				return err
			}
		}
		for _, delta := range choice.Delta.ToolCalls {
			index := delta.Index
			if index < 0 || index > 64 {
				continue
			}
			call := calls[index]
			if delta.ID != "" {
				call.ID = delta.ID
			}
			if delta.Function.Name != "" {
				call.Name = delta.Function.Name
			}
			call.Arguments = append(call.Arguments, []byte(delta.Function.Arguments)...)
			calls[index] = call
		}
	}
	if err := scanner.Err(); err != nil {
		return wrapRequestError("openai", err)
	}
	if !sawStream {
		return &ProviderError{Provider: "openai", Message: "stream ended without data"}
	}
	finalCalls := sortedToolCalls(calls)
	final := Delta{ToolCalls: finalCalls, Usage: &usage, Done: true}
	if finish != "" || content.Len() > 0 || len(finalCalls) > 0 || usage != (Usage{}) {
		return fn(final)
	}
	return fn(Delta{Done: true})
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
	body := openAIRequest{
		Model:     model,
		Messages:  toOpenAIMessages(req.Messages),
		Tools:     toOpenAITools(req.Tools),
		MaxTokens: maxTokens,
		Stream:    stream,
	}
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
	Model     string          `json:"model"`
	Messages  []openAIMessage `json:"messages"`
	Tools     []openAITool    `json:"tools,omitempty"`
	MaxTokens int             `json:"max_tokens,omitzero"`
	Stream    bool            `json:"stream,omitzero"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIFunction struct {
	Name        string           `json:"name,omitempty"`
	Description string           `json:"description,omitempty"`
	Parameters  jsonx.RawMessage `json:"parameters,omitempty"`
	Arguments   string           `json:"arguments,omitempty"`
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
	Usage openAIUsage  `json:"usage"`
	Error *openAIError `json:"error,omitempty"`
}

type openAIUsage struct {
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens,omitempty"`
}

type openAIError struct {
	Message string `json:"message"`
	Type    string `json:"type,omitempty"`
}

type openAIStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content,omitempty"`
			ToolCalls []struct {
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

func toOpenAIMessages(messages []Message) []openAIMessage {
	out := make([]openAIMessage, 0, len(messages))
	for _, msg := range messages {
		item := openAIMessage{
			Role:       string(msg.Role),
			Content:    msg.Content,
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
		out = append(out, item)
	}
	return out
}

func toOpenAITools(tools []Tool) []openAITool {
	out := make([]openAITool, 0, len(tools))
	for _, tool := range tools {
		params := tool.Schema
		if len(params) == 0 || !params.IsValid() {
			params = jsonx.RawMessage(`{"type":"object","properties":{}}`)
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
		Name:       msg.Name,
		ToolCallID: msg.ToolCallID,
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
			Arguments: normalizeArguments(jsonx.RawMessage(call.Function.Arguments)),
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

func normalizeArguments(raw jsonx.RawMessage) jsonx.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !jsonx.RawMessage(trimmed).IsValid() {
		return jsonx.RawMessage(`{}`)
	}
	return jsonx.RawMessage(append([]byte(nil), trimmed...))
}

func providerHTTPError(provider string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	message := strings.TrimSpace(string(body))
	var decoded openAIError
	if jsonx.Unmarshal(body, &decoded) == nil && decoded.Message != "" {
		message = decoded.Message
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	return &ProviderError{Provider: provider, Status: resp.StatusCode, Message: message}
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

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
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
