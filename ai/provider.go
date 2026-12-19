package ai

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// Role 是对话消息角色。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolCall 是模型请求的一次工具调用。
type ToolCall struct {
	ID string `json:"id"`
	// Name 是工具名（对 MCP 工具是暴露给模型的名字）。
	Name string `json:"name"`
	// Arguments 是 JSON 对象；空值表示 {}。
	Arguments jsonx.RawMessage `json:"arguments,omitempty"`
}

// ThinkingBlock 是 Anthropic extended thinking 返回的思考/脱敏思考块。
//
// Type 为 "thinking"（带 Thinking 与 Signature）或 "redacted_thinking"
// （带 Data）。它只用于同一轮工具循环内按上游要求原样回放，不进入用户可见
// 回复、日志、审计或持久化会话历史。
type ThinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
}

// Message 是一条对话消息。
//
// Content 是纯文本快捷字段；Parts 是附加的多模态内容分片（text/image/audio/
// file）。RoleTool 消息的 Parts 可携带文本之外的媒体引用；Data 永不持久化。
type Message struct {
	Role    Role   `json:"role"`
	Content string `json:"content,omitempty"`
	// Parts 是附加内容分片；文本分片与 Content 一起构成消息正文。
	Parts []ContentPart `json:"parts,omitempty"`
	Name  string        `json:"name,omitempty"`
	// ToolCallID 对应 RoleTool 消息回填的工具调用 ID。
	ToolCallID string `json:"tool_call_id,omitempty"`
	// ToolCalls 仅用于 RoleAssistant 消息。
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// Reasoning 是 Provider 返回的推理/思考文本（不发送到平台）。
	Reasoning string `json:"reasoning,omitempty"`
	// ThinkingBlocks 保存带签名的 Provider 思考块（如 Anthropic extended
	// thinking），供同一助手轮的工具多轮回放；不向用户展示。
	ThinkingBlocks []ThinkingBlock `json:"thinking_blocks,omitempty"`
}

// ResponseFormat 是结构化输出请求配置。
type ResponseFormat struct {
	// Type 为 text、json_object 或 json_schema。
	Type   string           `json:"type"`
	Name   string           `json:"name,omitempty"`
	Schema jsonx.RawMessage `json:"schema,omitempty"`
	Strict bool             `json:"strict,omitempty"`
}

// ReasoningConfig 是推理控制配置。
type ReasoningConfig struct {
	// Effort 为 low、medium 或 high（OpenAI 语义）；空表示 Provider 默认。
	Effort string `json:"effort,omitempty"`
	// BudgetTokens 是推理 token 预算（Anthropic thinking 语义）；0 表示默认。
	BudgetTokens int `json:"budget_tokens,omitempty"`
}

// Request 是一次模型请求。
type Request struct {
	// Model 为空时使用 Provider 的默认模型。
	Model    string    `json:"model,omitempty"`
	Messages []Message `json:"messages"`
	// Tools 是本次请求可用的工具定义；Permission/执行器不会发给模型。
	Tools []Tool `json:"tools,omitempty"`
	// MaxTokens 是回复 token 上限；0 表示使用 Provider 默认值。
	MaxTokens int `json:"max_tokens,omitzero"`
	// ResponseFormat 要求结构化输出；不支持的 Provider 返回 typed error。
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`
	// Reasoning 控制推理强度/预算；不支持的 Provider 返回 typed error。
	Reasoning *ReasoningConfig `json:"reasoning,omitempty"`
}

// Usage 是 token 用量。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens,omitempty"`
}

// Response 是一次非流式回复。
type Response struct {
	Message      Message `json:"message"`
	Usage        Usage   `json:"usage"`
	Model        string  `json:"model,omitempty"`
	FinishReason string  `json:"finish_reason,omitempty"`
}

// ToolCallDelta 是流式工具调用的增量片段。
//
// Index 标识同一工具调用；ID/Name 通常只在首个片段出现，Arguments 是 JSON
// 参数字符串的任意分片（可能为空）。消费者应拼接到完成后的完整 ToolCall，
// 不要在未完成时执行工具。
type ToolCallDelta struct {
	Index     int    `json:"index"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// Delta 是流式回复的一段增量。
//
// Content 是增量正文；Reasoning 是推理/思考增量；Done 为 true 表示流结束。
// 允许在最后一个 Delta 中同时携带完整 ToolCalls（部分模型只在流结束时给出
// 工具调用）；ToolCallDeltas 仅在 Provider 支持并启用流式工具调用时发送。
type Delta struct {
	Content        string          `json:"content,omitempty"`
	Reasoning      string          `json:"reasoning,omitempty"`
	ToolCalls      []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallDeltas []ToolCallDelta `json:"tool_call_deltas,omitempty"`
	// ThinkingBlocks 在最终 Delta 携带本次响应的带签名思考块（若 Provider
	// 支持 extended thinking）；调用方可在工具循环中回放，不展示给用户。
	ThinkingBlocks []ThinkingBlock `json:"thinking_blocks,omitempty"`
	Usage          *Usage          `json:"usage,omitempty"`
	Done           bool            `json:"done,omitzero"`
}

// Provider 是模型提供方抽象。
//
// 实现不得依赖包级可变状态；所有请求都必须在 ctx 取消时尽快返回。
type Provider interface {
	Chat(ctx context.Context, req Request) (Response, error)
	Stream(ctx context.Context, req Request, fn func(Delta) error) error
}

// ProviderError 是提供方返回的可读错误。
//
// Message 已经过 Provider 级脱敏（API key 与长提示词不会原样出现）；
// RetryAfter 来自 429/503 的 Retry-After 响应头；Type/Code 用于分类。
type ProviderError struct {
	Provider   string
	Status     int
	Message    string
	Type       string        `json:"type,omitempty"`
	Code       string        `json:"code,omitempty"`
	RetryAfter time.Duration `json:"-"`
	// Transient 表示上游错误体明确声明为可重试（例如流内 overloaded_error）。
	Transient bool `json:"-"`
}

func (e *ProviderError) Error() string {
	if e == nil {
		return "ai: provider error"
	}
	if e.Status > 0 {
		return fmt.Sprintf("ai: %s http %d: %s", e.Provider, e.Status, e.Message)
	}
	if e.Provider != "" {
		return fmt.Sprintf("ai: %s: %s", e.Provider, e.Message)
	}
	return "ai: " + e.Message
}

// EchoProvider 是离线、确定性的测试/演练提供方。
//
// 行为：
//   - 最后一条消息是 tool 时，返回该工具结果的摘要；
//   - 最后一条 user 消息包含 `[[tool:<name> <json>]]` 指令时，返回对应的
//     工具调用（最多 4 个）；否则返回 "echo: <正文>"。
//
// 它不会访问网络，适合迁移演练、单元测试和没有模型的开发环境。
type EchoProvider struct {
	// Prefix 是非工具回复的前缀，默认 "echo: "。
	Prefix string
	// ChunkRunes 是 Stream 每段增量的最大 rune 数，默认 4。
	ChunkRunes int
}

// NewEchoProvider 创建离线回显提供方。
func NewEchoProvider() *EchoProvider {
	return &EchoProvider{Prefix: "echo: ", ChunkRunes: 4}
}

// ProviderName 实现 NamedProvider。
func (p *EchoProvider) ProviderName() string { return "echo" }

// Capabilities 实现 CapabilityProvider：Echo 支持离线对话/流式/模型列表，
// 不支持多模态、工具结果媒体、嵌入、结构化输出、推理与工具调用增量流式。
func (p *EchoProvider) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Chat:         true,
		Stream:       true,
		ModelListing: true,
	}
}

func (p *EchoProvider) validate(req Request, streaming bool) error {
	if err := ValidateRequestContent(req, DefaultContentLimits()); err != nil {
		return err
	}
	return validateRequestCapabilities(p.ProviderName(), p.Capabilities(), req, streaming)
}

// Chat 实现 Provider。
func (p *EchoProvider) Chat(ctx context.Context, req Request) (Response, error) {
	if err := checkContext(ctx); err != nil {
		return Response{}, err
	}
	if err := p.validate(req, false); err != nil {
		return Response{}, err
	}
	resp := Response{Model: requestModel(req.Model, "echo")}
	if last := lastMessage(req.Messages); last != nil && last.Role == RoleTool {
		resp.Message = Message{
			Role:    RoleAssistant,
			Content: p.prefix() + "工具结果（" + last.Name + "）：" + truncateRunes(last.Content, 200),
		}
		return resp, nil
	}
	content := lastUserContent(req.Messages)
	if calls := parseEchoToolCalls(content); len(calls) > 0 {
		resp.Message = Message{Role: RoleAssistant, ToolCalls: calls}
		return resp, nil
	}
	resp.Message = Message{Role: RoleAssistant, Content: p.prefix() + content}
	return resp, nil
}

// Stream 实现 Provider：先走 Chat 的确定性决策，再按 rune 切分正文。
func (p *EchoProvider) Stream(ctx context.Context, req Request, fn func(Delta) error) error {
	if fn == nil {
		return fmt.Errorf("ai: echo stream callback is nil")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := p.validate(req, true); err != nil {
		return err
	}
	resp, err := p.Chat(ctx, req)
	if err != nil {
		return err
	}
	if len(resp.Message.ToolCalls) > 0 {
		return fn(Delta{ToolCalls: append([]ToolCall(nil), resp.Message.ToolCalls...), Done: true})
	}
	size := p.ChunkRunes
	if size <= 0 {
		size = 4
	}
	text := []rune(resp.Message.Content)
	for start := 0; start < len(text); start += size {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+size, len(text))
		if err := fn(Delta{Content: string(text[start:end])}); err != nil {
			return err
		}
	}
	if len(text) == 0 {
		return fn(Delta{Done: true})
	}
	return fn(Delta{Done: true, Usage: &resp.Usage})
}

func (p *EchoProvider) prefix() string {
	if p == nil || p.Prefix == "" {
		return "echo: "
	}
	return p.Prefix
}

func requestModel(model, fallback string) string {
	if strings.TrimSpace(model) != "" {
		return model
	}
	return fallback
}

func lastMessage(messages []Message) *Message {
	if len(messages) == 0 {
		return nil
	}
	return &messages[len(messages)-1]
}

func lastUserContent(messages []Message) string {
	for _, message := range slices.Backward(messages) {
		if message.Role == RoleUser {
			return message.Content
		}
	}
	return ""
}

// parseEchoToolCalls 解析 `[[tool:name {json}]]` 形式的测试指令。
func parseEchoToolCalls(content string) []ToolCall {
	const open, closeTag = "[[tool:", "]]"
	var calls []ToolCall
	rest := content
	for {
		start := strings.Index(rest, open)
		if start < 0 {
			break
		}
		rest = rest[start+len(open):]
		end := strings.Index(rest, closeTag)
		if end < 0 {
			break
		}
		body := strings.TrimSpace(rest[:end])
		rest = rest[end+len(closeTag):]
		name, raw, _ := strings.Cut(body, " ")
		name = strings.TrimSpace(name)
		if !validToolName(name) {
			continue
		}
		args := jsonx.RawMessage("{}")
		if raw = strings.TrimSpace(raw); raw != "" && jsonx.RawMessage(raw).IsValid() {
			args = jsonx.RawMessage(append([]byte(nil), raw...))
		}
		calls = append(calls, ToolCall{
			ID:        fmt.Sprintf("echo_call_%d", len(calls)+1),
			Name:      name,
			Arguments: args,
		})
		if len(calls) >= 4 {
			break
		}
	}
	return calls
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max]) + "…"
}
