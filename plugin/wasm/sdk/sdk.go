// Package sdk 是 Remilia v2 WASM 插件的 Go guest SDK（#425）。
//
// SDK 提供两部分能力：
//   - 声明式 guest 程序模型（Module/HostCall/Effect）：描述 handle 调用期间
//     按顺序执行的宿主能力调用与返回效果，并可通过 BuildModule/WriteModule
//     在纯 Go 环境下生成符合 v2 ABI 的 .wasm 模块，不依赖 TinyGo、Rust、
//     wat2wasm 或网络；
//   - 协议/响应辅助函数，便于测试、脚手架和自定义构建管线复用。
//
// 生成的模块仍完全遵守 plugin/wasm 的 ABI：只导出 memory/alloc/handle，
// 只导入显式声明的 remilia_host 函数；能力是否授予仍由宿主 Manifest 决定。
// 需要更复杂运行时逻辑（动态 JSON 解析、字符串处理等）的作者可以继续使用
// Rust/C/TinyGo 手写 guest，或把 SDK 生成的模块作为测试夹具/起点。
package sdk

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	// SchemaVersion 是请求/响应 JSON 的 schema 版本，与宿主 ABI 一致。
	SchemaVersion uint32 = 1
	// PageSize 是 WASM 线性内存页大小（64 KiB）。
	PageSize uint32 = 65536
	// DefaultMemoryPages 是生成模块的默认线性内存页数。
	DefaultMemoryPages uint32 = 4
	// MaxMemoryPages 是生成器允许的最大页数（与 wazero 上限一致）。
	MaxMemoryPages uint32 = 65536
	// RequestBufferSize 是为 alloc 预留的请求缓冲区大小（64 KiB）。
	RequestBufferSize uint32 = 64 << 10
	// DefaultOutCap 是能力宿主函数 guest 输出缓冲区的默认大小。
	DefaultOutCap uint32 = 4096
	// MaxOutCap 是生成器允许的单次宿主调用输出缓冲区上限。
	MaxOutCap uint32 = 64 << 10
)

// Function 是 guest 可导入的 remilia_host 宿主函数名。
type Function string

// 可导入的宿主函数名（与 plugin/wasm 常量保持一致）。
const (
	FunctionLog       Function = "host_log"
	FunctionNow       Function = "host_now"
	FunctionState     Function = "host_state"
	FunctionConfig    Function = "host_config"
	FunctionScheduler Function = "host_scheduler"
	FunctionAudit     Function = "host_audit"
	FunctionHTTP      Function = "host_http"
	FunctionMedia     Function = "host_media"
	FunctionI18N      Function = "host_i18n"
)

// ErrInvalidModule 表示 Module 声明无法生成合法 ABI 模块。
var ErrInvalidModule = errors.New("wasm sdk: invalid module")

// Effect 是 guest 可返回的效果 JSON 结构（与 effect.Effect 的 wire schema 对齐，
// 但不依赖 effect 包的重依赖，保证生成项目可离线构建）。
type Effect struct {
	ID       string      `json:"id,omitempty"`
	DedupKey string      `json:"dedup_key,omitempty"`
	GroupID  string      `json:"group_id,omitempty"`
	Ordinal  int         `json:"ordinal,omitempty"`
	ShardKey string      `json:"shard_key,omitempty"`
	ReplyTo  string      `json:"reply_to,omitempty"`
	Target   string      `json:"target,omitempty"`
	Action   string      `json:"action"`
	Chat     *event.Chat `json:"chat,omitempty"`
	Message  Message     `json:"message"`
}

// Message 是效果消息的 wire 子集；复杂字段可直接用 Module.ResponseJSON 覆盖。
type Message struct {
	Segments  []event.Segment `json:"segments,omitempty"`
	Markdown  string          `json:"markdown,omitempty"`
	MessageID string          `json:"message_id,omitempty"`
	MediaHash string          `json:"media_hash,omitempty"`
}

// SendAction 是发送效果的 action 值。
const SendAction = "send"

// TextEffect 构造一个"发送文本"效果；宿主会补齐 chat/id/dedup 等身份字段。
func TextEffect(text string) Effect {
	return Effect{
		Action: SendAction,
		Message: Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
		},
	}
}

// HostCall 描述 handle 执行期间对 remilia_host 的一次调用。
//
// 对于七个能力函数（host_state/host_config/...），Request 是传给宿主的 JSON
// 请求字符串；对于 host_log，Request 是日志文本、Level 是 0..3 级别；
// host_now 忽略 Request/Level。OutCap 是能力函数输出缓冲区大小（0 使用默认值）。
type HostCall struct {
	Function Function `json:"function"`
	Request  string   `json:"request,omitempty"`
	Level    int32    `json:"level,omitempty"`
	OutCap   uint32   `json:"out_cap,omitempty"`
}

// Module 是生成一个 guest WASM 模块的声明式描述。
//
// handle 每次被调用时按 HostCalls 顺序执行宿主调用，然后返回响应：
// 若 ResponseJSON 非空则原样返回（忽略 Effects/Error/ErrorCode），否则由
// Schema/Effects/Error/ErrorCode 编码为响应 JSON。
type Module struct {
	// Name 仅用于错误信息，不写入模块（manifest 决定插件名）。
	Name string
	// HostCalls 按顺序在 handle 中执行的宿主调用。
	HostCalls []HostCall
	// Effects 是响应中返回的效果列表。
	Effects []Effect
	// ResponseJSON 直接覆盖响应 JSON（高级/测试场景）；与 Effects/Error 互斥。
	ResponseJSON string
	// Error 非空时响应返回 guest error（宿主持有 ErrGuest）。
	Error string
	// ErrorCode 可选的宿主错误码（如 capability_denied）。
	ErrorCode string
	// Pages 是线性内存页数；0 使用默认值，过小会自动提升到布局所需页数。
	Pages uint32
}

// LogCall 构造 host_log 调用（level: 0=debug 1=info 2=warn 3=error）。
func LogCall(level int32, message string) HostCall {
	return HostCall{Function: FunctionLog, Request: message, Level: level}
}

// NowCall 构造 host_now 调用；结果由宿主写入 guest 状态并被丢弃。
func NowCall() HostCall {
	return HostCall{Function: FunctionNow}
}

// ConfigCall 构造 host_config 调用（需要 config 能力）。
func ConfigCall() HostCall {
	return HostCall{Function: FunctionConfig, Request: `{}`}
}

// StateCall 构造 host_state 调用（需要 state 能力）。
func StateCall(request string) HostCall {
	return HostCall{Function: FunctionState, Request: request}
}

// StatePut 构造 host_state put 请求；value 原样作为字符串值写入。
func StatePut(namespace, key, value string) HostCall {
	data, _ := jsonx.Marshal(map[string]any{
		"op":        "put",
		"namespace": namespace,
		"key":       key,
		"value":     value,
	})
	return StateCall(string(data))
}

// SchedulerCall 构造 host_scheduler 调用（需要 scheduler 能力）。
func SchedulerCall(request string) HostCall {
	return HostCall{Function: FunctionScheduler, Request: request}
}

// AuditCall 构造 host_audit 调用（需要 audit 能力）。
func AuditCall(request string) HostCall {
	return HostCall{Function: FunctionAudit, Request: request}
}

// HTTPCall 构造 host_http 调用（需要 http 能力）。
func HTTPCall(request string) HostCall {
	return HostCall{Function: FunctionHTTP, Request: request}
}

// MediaCall 构造 host_media 调用（需要 media 能力）。
func MediaCall(request string) HostCall {
	return HostCall{Function: FunctionMedia, Request: request}
}

// I18NCall 构造 host_i18n 调用（需要 i18n 能力）。
func I18NCall(request string) HostCall {
	return HostCall{Function: FunctionI18N, Request: request}
}

// CapabilityFor 返回宿主函数对应的能力名；基础函数返回空串。
func CapabilityFor(fn Function) string {
	switch fn {
	case FunctionState:
		return "state"
	case FunctionConfig:
		return "config"
	case FunctionScheduler:
		return "scheduler"
	case FunctionAudit:
		return "audit"
	case FunctionHTTP:
		return "http"
	case FunctionMedia:
		return "media"
	case FunctionI18N:
		return "i18n"
	default:
		return ""
	}
}

// ResponseJSON 返回 Module 对应的响应 JSON 字节（不生成 WASM）。
func (m Module) ResponseJSONBytes() ([]byte, error) {
	if len(m.HostCalls) > 0 {
		if err := validateHostCalls(m.HostCalls); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(m.ResponseJSON) != "" {
		if len(m.Effects) > 0 || m.Error != "" || m.ErrorCode != "" {
			return nil, fmt.Errorf("%w: ResponseJSON cannot be combined with Effects/Error/ErrorCode", ErrInvalidModule)
		}
		var decoded map[string]any
		if err := jsonx.Unmarshal([]byte(m.ResponseJSON), &decoded); err != nil {
			return nil, fmt.Errorf("%w: ResponseJSON is not a JSON object: %v", ErrInvalidModule, err)
		}
		return []byte(m.ResponseJSON), nil
	}
	resp := struct {
		Schema    uint32   `json:"schema"`
		Effects   []Effect `json:"effects,omitempty"`
		Error     string   `json:"error,omitempty"`
		ErrorCode string   `json:"error_code,omitempty"`
	}{
		Schema:    SchemaVersion,
		Effects:   m.Effects,
		Error:     m.Error,
		ErrorCode: m.ErrorCode,
	}
	data, err := jsonx.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("%w: encode response: %v", ErrInvalidModule, err)
	}
	return data, nil
}

func validateHostCalls(calls []HostCall) error {
	for i, call := range calls {
		switch call.Function {
		case FunctionLog:
			if call.Level < 0 || call.Level > 3 {
				return fmt.Errorf("%w: host call[%d]: log level %d must be 0..3", ErrInvalidModule, i, call.Level)
			}
		case FunctionNow:
			// 无参数。
		case FunctionState, FunctionConfig, FunctionScheduler, FunctionAudit, FunctionHTTP, FunctionMedia, FunctionI18N:
			trimmed := strings.TrimSpace(call.Request)
			if trimmed == "" {
				return fmt.Errorf("%w: host call[%d] %s requires a JSON request", ErrInvalidModule, i, call.Function)
			}
			if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
				return fmt.Errorf("%w: host call[%d] %s request must be a JSON object or array", ErrInvalidModule, i, call.Function)
			}
			var decoded any
			if err := jsonx.Unmarshal([]byte(trimmed), &decoded); err != nil {
				return fmt.Errorf("%w: host call[%d] %s request is not valid JSON: %v", ErrInvalidModule, i, call.Function, err)
			}
		default:
			return fmt.Errorf("%w: host call[%d]: unknown function %q", ErrInvalidModule, i, call.Function)
		}
		if call.OutCap > MaxOutCap {
			return fmt.Errorf("%w: host call[%d]: out_cap %d exceeds %d", ErrInvalidModule, i, call.OutCap, MaxOutCap)
		}
	}
	return nil
}

func hostCallImportType(fn Function) uint32 {
	switch fn {
	case FunctionLog:
		return 2
	case FunctionNow:
		return 3
	default:
		return 4
	}
}

func capabilityFunctions() []Function {
	return []Function{
		FunctionState, FunctionConfig, FunctionScheduler, FunctionAudit,
		FunctionHTTP, FunctionMedia, FunctionI18N,
	}
}

func isKnownFunction(fn Function) bool {
	if fn == FunctionLog || fn == FunctionNow {
		return true
	}
	return slices.Contains(capabilityFunctions(), fn)
}

// WriteModule 生成模块字节并写入 path（自动创建父目录，权限 0644）。
func WriteModule(path string, mod Module) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: output path is required", ErrInvalidModule)
	}
	data, err := BuildModule(mod)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("wasm sdk: create output directory: %w", err)
		}
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("wasm sdk: write %s: %w", path, err)
	}
	return nil
}
