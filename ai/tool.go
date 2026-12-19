package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

var (
	// ErrToolNotFound 表示工具未注册。
	ErrToolNotFound = errors.New("ai: tool not found")
	// ErrToolDenied 表示调用者缺少工具声明的权限；执行器不会被调用。
	ErrToolDenied = errors.New("ai: tool permission denied")
	// ErrInvalidTool 表示工具定义非法。
	ErrInvalidTool = errors.New("ai: invalid tool")
	// ErrInvalidArguments 表示工具参数不是合法的 JSON 对象。
	ErrInvalidArguments = errors.New("ai: invalid tool arguments")
	// ErrToolConflict 表示工具名冲突（同一提供方重复或跨提供方重名，#435）。
	ErrToolConflict = errors.New("ai: tool name conflict")
)

// MaxToolsPerOwner 是单个提供方最多可同时暴露的插件 AI 工具数量（#435）。
const MaxToolsPerOwner = 128

// Tool 是暴露给模型并受权限约束的工具定义。
type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Schema 是工具参数的 JSON Schema；空值按 {"type":"object"} 处理。
	Schema jsonx.RawMessage `json:"schema,omitempty"`
	// Permission 是执行前必须通过的权限串；空表示不额外检查。
	// MCP 工具固定为 ai.tool.<server>.<name>。
	Permission string `json:"permission,omitempty"`
	// RequiresApproval 表示调用前需要当前用户通过交互 token 明确批准（#435）。
	RequiresApproval bool `json:"requires_approval,omitempty"`
	// Timeout 是单次执行超时；0 使用插件配置的默认工具超时（#435）。
	Timeout time.Duration `json:"timeout,omitempty"`
}

// ToolResult 是一次工具执行结果：Content 是文本正文，Parts 可携带多模态
// 内容引用（仅引用/摘要，不包含持久化的原始媒体字节）。
type ToolResult struct {
	Content string        `json:"content,omitempty"`
	Parts   []ContentPart `json:"parts,omitempty"`
}

// ToolExecutor 执行一次工具调用。
type ToolExecutor interface {
	Execute(ctx context.Context, args jsonx.RawMessage) (string, error)
}

// ToolResultExecutor 是可选接口：支持返回文本+多模态内容片段的工具执行器。
type ToolResultExecutor interface {
	ExecuteResult(ctx context.Context, args jsonx.RawMessage) (ToolResult, error)
}

// ToolExecutorFunc 让普通函数实现 ToolExecutor。
type ToolExecutorFunc func(ctx context.Context, args jsonx.RawMessage) (string, error)

// Execute 实现 ToolExecutor。
func (f ToolExecutorFunc) Execute(ctx context.Context, args jsonx.RawMessage) (string, error) {
	if f == nil {
		return "", errors.New("ai: tool executor is nil")
	}
	return f(ctx, args)
}

// Authorizer 判断当前调用者是否具备某条权限。
//
// 插件把 engine.Authorizer + 事件适配成这个窄接口；框架层不依赖 event
// 或权限插件，因此可以独立测试。
type Authorizer interface {
	Authorize(ctx context.Context, permission string) bool
}

// AuthorizerFunc 让普通函数实现 Authorizer。
type AuthorizerFunc func(ctx context.Context, permission string) bool

// Authorize 实现 Authorizer。
func (f AuthorizerFunc) Authorize(ctx context.Context, permission string) bool {
	if f == nil {
		return false
	}
	return f(ctx, permission)
}

type toolEntry struct {
	tool Tool
	exec ToolExecutor
}

// Registry 是线程安全的工具注册表。
type Registry struct {
	mu      sync.RWMutex
	entries map[string]toolEntry
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]toolEntry)}
}

// ValidateTool 校验并规范化工具定义与执行器（#435）。
//
// 返回的 Tool 复制了 Schema 并去除权限串两端空白；Executor 为空或工具名/
// Schema 非法返回包装 [ErrInvalidTool] 的错误。插件工具注册与 Hub 使用同一规则。
func ValidateTool(tool Tool, exec ToolExecutor) (Tool, error) {
	tool.Name = strings.TrimSpace(tool.Name)
	if !validToolName(tool.Name) {
		return Tool{}, fmt.Errorf("%w: invalid name %q", ErrInvalidTool, tool.Name)
	}
	if exec == nil {
		return Tool{}, fmt.Errorf("%w: %s has no executor", ErrInvalidTool, tool.Name)
	}
	if tool.Timeout < 0 {
		return Tool{}, fmt.Errorf("%w: %s timeout is negative", ErrInvalidTool, tool.Name)
	}
	if len(tool.Schema) > 0 {
		if !tool.Schema.IsValid() {
			return Tool{}, fmt.Errorf("%w: %s schema is not valid JSON", ErrInvalidTool, tool.Name)
		}
		tool.Schema = jsonx.RawMessage(append([]byte(nil), tool.Schema...))
	}
	tool.Permission = strings.TrimSpace(tool.Permission)
	return tool, nil
}

// Register 注册一个工具；同名工具重复注册返回错误。
func (r *Registry) Register(tool Tool, exec ToolExecutor) error {
	if r == nil {
		return errors.New("ai: registry is nil")
	}
	tool, err := ValidateTool(tool, exec)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[string]toolEntry)
	}
	if _, exists := r.entries[tool.Name]; exists {
		return fmt.Errorf("%w: %s already registered", ErrInvalidTool, tool.Name)
	}
	r.entries[tool.Name] = toolEntry{tool: tool, exec: exec}
	return nil
}

// ToolRegistration 是一次原子工具替换中的新增项。
type ToolRegistration struct {
	Tool     Tool
	Executor ToolExecutor
}

// Replace 原子替换一组工具：先整体校验 remove/add（名称、schema、执行器、
// 与保留工具的冲突），全部通过后在同一临界区删除旧条目并写入新条目；任何
// 校验失败都不会改变现有注册表。
func (r *Registry) Replace(remove []string, add []ToolRegistration) error {
	if r == nil {
		return errors.New("ai: registry is nil")
	}
	removeSet := make(map[string]bool, len(remove))
	for _, name := range remove {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		removeSet[name] = true
	}
	validated := make([]toolEntry, 0, len(add))
	addedNames := make(map[string]bool, len(add))
	for _, reg := range add {
		tool, err := ValidateTool(reg.Tool, reg.Executor)
		if err != nil {
			return err
		}
		if addedNames[tool.Name] {
			return fmt.Errorf("%w: duplicate replacement tool %s", ErrInvalidTool, tool.Name)
		}
		addedNames[tool.Name] = true
		validated = append(validated, toolEntry{tool: tool, exec: reg.Executor})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[string]toolEntry)
	}
	for name := range addedNames {
		if _, exists := r.entries[name]; exists && !removeSet[name] {
			return fmt.Errorf("%w: %s already registered", ErrInvalidTool, name)
		}
	}
	for name := range removeSet {
		delete(r.entries, name)
	}
	for _, entry := range validated {
		r.entries[entry.tool.Name] = entry
	}
	return nil
}

// List 返回按名称排序的工具定义快照。
func (r *Registry) List() []Tool {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]Tool, 0, len(r.entries))
	for _, entry := range r.entries {
		tool := entry.tool
		if len(tool.Schema) > 0 {
			tool.Schema = jsonx.RawMessage(append([]byte(nil), tool.Schema...))
		}
		out = append(out, tool)
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Has 报告工具是否已注册。
func (r *Registry) Has(name string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.entries[name]
	return ok
}

// Get 返回工具定义的只读快照副本（Schema 独立复制，#435）。
func (r *Registry) Get(name string) (Tool, bool) {
	if r == nil {
		return Tool{}, false
	}
	r.mu.RLock()
	entry, ok := r.entries[name]
	r.mu.RUnlock()
	if !ok {
		return Tool{}, false
	}
	tool := entry.tool
	if len(tool.Schema) > 0 {
		tool.Schema = jsonx.RawMessage(append([]byte(nil), tool.Schema...))
	}
	return tool, true
}

// Execute 在权限检查通过后执行工具。
//
// 权限检查发生在执行器之前：未通过时返回包装了 [ErrToolDenied] 的错误，
// 执行器绝不会被调用。授权器为 nil 且工具声明了权限时一律拒绝。
func (r *Registry) Execute(ctx context.Context, name string, args jsonx.RawMessage, authorizer Authorizer) (string, error) {
	result, err := r.ExecuteResult(ctx, name, args, authorizer)
	if err != nil {
		return "", err
	}
	return result.Content, nil
}

// ExecuteResult 在权限检查通过后执行工具并返回完整结果（含可选多模态 Parts）。
//
// 权限检查、参数规范化与 panic 恢复语义与 Execute 一致；普通 ToolExecutor
// 返回的文本被包装为 ToolResult{Content: text}。
func (r *Registry) ExecuteResult(ctx context.Context, name string, args jsonx.RawMessage, authorizer Authorizer) (ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	if r == nil {
		return ToolResult{}, fmt.Errorf("%w: %s", ErrToolNotFound, name)
	}
	r.mu.RLock()
	entry, ok := r.entries[name]
	r.mu.RUnlock()
	if !ok {
		return ToolResult{}, fmt.Errorf("%w: %s", ErrToolNotFound, name)
	}
	if entry.tool.Permission != "" {
		if authorizer == nil || !authorizer.Authorize(ctx, entry.tool.Permission) {
			return ToolResult{}, fmt.Errorf("%w: tool %s requires %s", ErrToolDenied, name, entry.tool.Permission)
		}
	}
	normalized, err := normalizeToolArguments(args)
	if err != nil {
		return ToolResult{}, err
	}
	return executeToolResult(ctx, entry.exec, normalized)
}

// executeToolResult 把 executor 的 panic 转成普通错误，避免单个工具故障逃逸到
// 引擎事件循环并中断整轮 AI 对话/审计；实现 ToolResultExecutor 的工具保留多模态
// 结果分片，普通文本工具包装为 ToolResult{Content: text}。
func executeToolResult(ctx context.Context, exec ToolExecutor, args jsonx.RawMessage) (out ToolResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			out = ToolResult{}
			err = fmt.Errorf("ai: tool executor panic: %v", recovered)
		}
	}()
	if rich, ok := exec.(ToolResultExecutor); ok {
		result, execErr := rich.ExecuteResult(ctx, args)
		if execErr != nil {
			return ToolResult{}, execErr
		}
		return ToolResult{Content: result.Content, Parts: append([]ContentPart(nil), result.Parts...)}, nil
	}
	text, execErr := exec.Execute(ctx, args)
	if execErr != nil {
		return ToolResult{}, execErr
	}
	return ToolResult{Content: text}, nil
}

func normalizeToolArguments(raw jsonx.RawMessage) (jsonx.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return jsonx.RawMessage(`{}`), nil
	}
	if !jsonx.RawMessage(trimmed).IsValid() || trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: arguments must be a JSON object", ErrInvalidArguments)
	}
	return jsonx.RawMessage(append([]byte(nil), trimmed...)), nil
}

// validToolName 允许模型函数名常见字符，避免 MCP/工具名把权限串或协议打乱。
func validToolName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' || r == ':' {
			continue
		}
		return false
	}
	return true
}
