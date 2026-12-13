package ai

import (
	"context"
	"fmt"
	"strings"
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

// Message 是一条对话消息。
type Message struct {
	Role    Role   `json:"role"`
	Content string `json:"content,omitempty"`
	Name    string `json:"name,omitempty"`
	// ToolCallID 对应 RoleTool 消息回填的工具调用 ID。
	ToolCallID string `json:"tool_call_id,omitempty"`
	// ToolCalls 仅用于 RoleAssistant 消息。
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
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

// Delta 是流式回复的一段增量。
//
// Content 是增量正文；Done 为 true 表示流结束。允许在最后一个 Delta 中
// 同时携带 ToolCalls（部分模型只在流结束时给出工具调用）。
type Delta struct {
	Content   string     `json:"content,omitempty"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	Usage     *Usage     `json:"usage,omitempty"`
	Done      bool       `json:"done,omitzero"`
}

// Provider 是模型提供方抽象。
//
// 实现不得依赖包级可变状态；所有请求都必须在 ctx 取消时尽快返回。
type Provider interface {
	Chat(ctx context.Context, req Request) (Response, error)
	Stream(ctx context.Context, req Request, fn func(Delta) error) error
}

// ProviderError 是提供方返回的可读错误。
type ProviderError struct {
	Provider string
	Status   int
	Message  string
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

// Chat 实现 Provider。
func (p *EchoProvider) Chat(ctx context.Context, req Request) (Response, error) {
	if err := ctx.Err(); err != nil {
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
		end := start + size
		if end > len(text) {
			end = len(text)
		}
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
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == RoleUser {
			return messages[i].Content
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
