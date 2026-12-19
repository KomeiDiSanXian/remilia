package ai

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Capability 是 Provider 能力矩阵中的能力标识。
type Capability string

const (
	// CapabilityChat 表示非流式对话。
	CapabilityChat Capability = "chat"
	// CapabilityStream 表示流式对话。
	CapabilityStream Capability = "stream"
	// CapabilityToolCallStreaming 表示流式增量发送工具调用参数片段的回调
	// （Delta.ToolCallDeltas；最终完整 ToolCalls 仍会随 Done 发出）。
	CapabilityToolCallStreaming Capability = "tool_call_streaming"
	// CapabilityMultimodalInput 表示用户/系统等消息中的多模态输入。
	CapabilityMultimodalInput Capability = "multimodal_input"
	// CapabilityMultimodalToolResults 表示 RoleTool 消息携带非文本内容。
	CapabilityMultimodalToolResults Capability = "multimodal_tool_results"
	// CapabilityEmbeddings 表示 Provider 自身提供文本嵌入接口。
	CapabilityEmbeddings Capability = "embeddings"
	// CapabilityModelListing 表示 Provider 支持列出模型。
	CapabilityModelListing Capability = "model_listing"
	// CapabilityStructuredOutput 表示请求可要求结构化输出（ResponseFormat）。
	CapabilityStructuredOutput Capability = "structured_output"
	// CapabilityReasoning 表示请求可启用推理控制或返回推理增量。
	CapabilityReasoning Capability = "reasoning"
)

// ErrUnsupportedCapability 是查询/使用 Provider 不支持能力时的 typed error。
var ErrUnsupportedCapability = errors.New("ai: provider capability is not supported")

// ErrInvalidRequest 表示请求字段组合非法（在发送网络请求前返回）。
var ErrInvalidRequest = errors.New("ai: invalid request")

// ProviderCapabilities 是各内置 Provider 的能力矩阵。
//
// 字段为 true 表示该能力可用；调用方应通过 CheckCapability /
// ValidateRequestCapabilities 在发送网络请求前验证，而不是猜测或静默降级。
type ProviderCapabilities struct {
	Chat                  bool `json:"chat"`
	Stream                bool `json:"stream"`
	ToolCallStreaming     bool `json:"tool_call_streaming"`
	MultimodalInput       bool `json:"multimodal_input"`
	MultimodalToolResults bool `json:"multimodal_tool_results"`
	Embeddings            bool `json:"embeddings"`
	ModelListing          bool `json:"model_listing"`
	StructuredOutput      bool `json:"structured_output"`
	Reasoning             bool `json:"reasoning"`
}

// Supports 报告能力矩阵是否包含指定能力。
func (c ProviderCapabilities) Supports(capability Capability) bool {
	switch capability {
	case CapabilityChat:
		return c.Chat
	case CapabilityStream:
		return c.Stream
	case CapabilityToolCallStreaming:
		return c.ToolCallStreaming
	case CapabilityMultimodalInput:
		return c.MultimodalInput
	case CapabilityMultimodalToolResults:
		return c.MultimodalToolResults
	case CapabilityEmbeddings:
		return c.Embeddings
	case CapabilityModelListing:
		return c.ModelListing
	case CapabilityStructuredOutput:
		return c.StructuredOutput
	case CapabilityReasoning:
		return c.Reasoning
	default:
		return false
	}
}

// Missing 返回能力矩阵缺少的能力列表（按稳定顺序排序）。
func (c ProviderCapabilities) Missing() []Capability {
	all := []Capability{
		CapabilityChat,
		CapabilityStream,
		CapabilityToolCallStreaming,
		CapabilityMultimodalInput,
		CapabilityMultimodalToolResults,
		CapabilityEmbeddings,
		CapabilityModelListing,
		CapabilityStructuredOutput,
		CapabilityReasoning,
	}
	var missing []Capability
	for _, capability := range all {
		if !c.Supports(capability) {
			missing = append(missing, capability)
		}
	}
	slices.Sort(missing)
	return missing
}

// CapabilityProvider 是可选接口：Provider 实现它以声明能力矩阵。
//
// 仅实现 Chat/Stream 的旧 Provider 兼容为 Chat+Stream+ToolCallStreaming
// 可用（它们仍可把完整 ToolCalls 随最终 Delta 发出），其余能力默认不可用，
// 查询时返回 *CapabilityError（errors.Is ErrUnsupportedCapability）。
type CapabilityProvider interface {
	Capabilities() ProviderCapabilities
}

// CapabilityError 是不支持能力/特性的 typed error；errors.Is(err,
// ErrUnsupportedCapability) 恒为真。
type CapabilityError struct {
	Provider   string
	Capability Capability
	// Feature 是更细粒度的特性名（例如 "audio_input"、"stream_tool_calls"）。
	Feature string
	Detail  string
}

func (e *CapabilityError) Error() string {
	if e == nil {
		return "ai: provider capability is not supported"
	}
	provider := strings.TrimSpace(e.Provider)
	if provider == "" {
		provider = "provider"
	}
	target := strings.TrimSpace(e.Feature)
	if target == "" {
		target = string(e.Capability)
	}
	message := fmt.Sprintf("ai: %s does not support %s", provider, target)
	if e.Capability != "" && target != string(e.Capability) {
		message += " (" + string(e.Capability) + ")"
	}
	if detail := strings.TrimSpace(e.Detail); detail != "" {
		message += ": " + detail
	}
	return message
}

// Unwrap 让 errors.Is(err, ErrUnsupportedCapability) 成立。
func (e *CapabilityError) Unwrap() error { return ErrUnsupportedCapability }

// NamedProvider 是可选接口：返回 Provider 的稳定名称，用于错误与日志。
type NamedProvider interface {
	ProviderName() string
}

// ProviderNameOf 返回 Provider 的稳定名称；未实现 NamedProvider 时返回 "provider"。
func ProviderNameOf(provider Provider) string {
	if provider == nil {
		return "provider"
	}
	if named, ok := provider.(NamedProvider); ok {
		if name := strings.TrimSpace(named.ProviderName()); name != "" {
			return name
		}
	}
	return "provider"
}

// CapabilitiesOf 返回 Provider 的能力矩阵。
//
// 未实现 CapabilityProvider 的旧 Provider 按兼容契约视为支持 Chat/Stream
// 及最终 Delta 工具调用（ToolCallStreaming 也视为可用，因为旧 Stream 可携带
// 完整 ToolCalls）；多模态、嵌入、模型列表、结构化与推理默认不可用。
func CapabilitiesOf(provider Provider) ProviderCapabilities {
	if provider == nil {
		return ProviderCapabilities{}
	}
	if declarer, ok := provider.(CapabilityProvider); ok {
		return declarer.Capabilities()
	}
	return ProviderCapabilities{
		Chat:              true,
		Stream:            true,
		ToolCallStreaming: true,
	}
}

// RequireCapability 查询 Provider 是否支持指定能力；不支持时返回
// *CapabilityError（可配合 errors.Is(err, ErrUnsupportedCapability) 判断）。
func RequireCapability(provider Provider, capability Capability) error {
	if provider == nil {
		return &CapabilityError{Provider: "provider", Capability: capability, Detail: "provider is nil"}
	}
	caps := CapabilitiesOf(provider)
	if caps.Supports(capability) {
		return nil
	}
	return &CapabilityError{
		Provider:   ProviderNameOf(provider),
		Capability: capability,
		Detail:     "capability matrix reports unsupported",
	}
}

// Require 校验指定 Provider 名称的能力矩阵；用于已有矩阵的实现。
func (c ProviderCapabilities) Require(provider string, capability Capability) error {
	if c.Supports(capability) {
		return nil
	}
	return &CapabilityError{
		Provider:   provider,
		Capability: capability,
		Detail:     "capability matrix reports unsupported",
	}
}

// validateRequest 校验请求特性是否在能力矩阵内，并在发送网络请求前失败。
func validateRequestCapabilities(provider string, caps ProviderCapabilities, req Request, streaming bool) error {
	if streaming {
		if err := caps.Require(provider, CapabilityStream); err != nil {
			return err
		}
	} else if err := caps.Require(provider, CapabilityChat); err != nil {
		return err
	}
	if req.ResponseFormat != nil {
		if err := validateResponseFormat(req.ResponseFormat); err != nil {
			return err
		}
		if err := caps.Require(provider, CapabilityStructuredOutput); err != nil {
			return err
		}
	}
	if req.Reasoning != nil {
		if err := validateReasoningConfig(req.Reasoning); err != nil {
			return err
		}
		if err := caps.Require(provider, CapabilityReasoning); err != nil {
			return err
		}
	}
	hasInputMedia, hasToolResultMedia := requestMediaFlags(req.Messages)
	if hasInputMedia {
		if err := caps.Require(provider, CapabilityMultimodalInput); err != nil {
			return err
		}
	}
	if hasToolResultMedia {
		if err := caps.Require(provider, CapabilityMultimodalToolResults); err != nil {
			return err
		}
	}
	return nil
}

// ValidateRequestCapabilities 校验非流式请求与 Provider 能力矩阵；不支持的
// 特性在发送任何网络请求前返回 typed error。
func ValidateRequestCapabilities(provider Provider, req Request) error {
	if provider == nil {
		return &CapabilityError{Provider: "provider", Capability: CapabilityChat, Detail: "provider is nil"}
	}
	return validateRequestCapabilities(ProviderNameOf(provider), CapabilitiesOf(provider), req, false)
}

// ValidateStreamRequestCapabilities 校验流式请求与 Provider 能力矩阵。
func ValidateStreamRequestCapabilities(provider Provider, req Request) error {
	if provider == nil {
		return &CapabilityError{Provider: "provider", Capability: CapabilityStream, Detail: "provider is nil"}
	}
	return validateRequestCapabilities(ProviderNameOf(provider), CapabilitiesOf(provider), req, true)
}

// ValidateCapabilities 按给定 Provider 名称与能力矩阵校验请求（适用于包装器）。
func ValidateCapabilities(provider string, caps ProviderCapabilities, req Request, streaming bool) error {
	return validateRequestCapabilities(provider, caps, req, streaming)
}

func validateResponseFormat(format *ResponseFormat) error {
	if format == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(format.Type)) {
	case "text", "json_object":
		return nil
	case "json_schema":
		if strings.TrimSpace(format.Name) == "" {
			return fmt.Errorf("%w: response_format.name is required for json_schema", ErrInvalidRequest)
		}
		if len(format.Schema) == 0 || !format.Schema.IsValid() {
			return fmt.Errorf("%w: response_format.schema must be valid JSON for json_schema", ErrInvalidRequest)
		}
		return nil
	default:
		return fmt.Errorf("%w: response_format.type must be text|json_object|json_schema, got %q", ErrInvalidRequest, format.Type)
	}
}

func validateReasoningConfig(reasoning *ReasoningConfig) error {
	if reasoning == nil {
		return nil
	}
	if effort := strings.ToLower(strings.TrimSpace(reasoning.Effort)); effort != "" {
		switch effort {
		case "low", "medium", "high":
		default:
			return fmt.Errorf("%w: reasoning.effort must be low|medium|high, got %q", ErrInvalidRequest, reasoning.Effort)
		}
	}
	if reasoning.BudgetTokens < 0 {
		return fmt.Errorf("%w: reasoning.budget_tokens must be >= 0", ErrInvalidRequest)
	}
	return nil
}

// requestMediaFlags 返回请求是否包含非文本输入/工具结果，以及是否包含被
// provider 能力声明覆盖的多模态内容。
func requestMediaFlags(messages []Message) (inputMedia, toolResultMedia bool) {
	for _, msg := range messages {
		for _, part := range MessageParts(msg) {
			if part.Type == PartText {
				continue
			}
			if msg.Role == RoleTool {
				toolResultMedia = true
				continue
			}
			inputMedia = true
		}
	}
	return inputMedia, toolResultMedia
}

// checkContext 返回 ctx 的取消/超时错误；nil context 视为 Background。
func checkContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}
