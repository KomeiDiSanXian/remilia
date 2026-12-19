package ai

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// ToolHub 是账号 Host 生命周期管理的插件 AI 工具目录（#435）。
//
// 每个提供方（插件）拥有一组工具；Host 在某次 Setup/Activate/Reload 成功后
// 整体替换该提供方的工具集合（原子可见），失败/超时则保留旧集合；Disable/
// Teardown 移除并取消该提供方进行中的工具调用。插件工具名在 Host 注入时由
// [PluginToolName] 命名空间化为 plugin_<plugin>_<name>，因此不同插件的同名
// 逻辑工具互不冲突；同一提供方重复名称或不同提供方暴露名碰撞返回 [ErrToolConflict]。
//
// 零值不可直接使用，生产通过 [NewToolHub] 或 Host.AITools 获取。
type ToolHub struct {
	mu     sync.RWMutex
	owners map[string]*toolHubOwner
	seq    uint64
	// parents 是只读的共享目录（例如 node/cluster 工具目录）。子目录（账号
	// Host）自动聚合并只读访问父目录，同时保持账号本地工具隔离。#631
	parents []*ToolHub
}

type toolHubOwner struct {
	key    string
	gen    uint64
	ctx    context.Context
	cancel context.CancelFunc
	tools  map[string]toolEntry
}

// NewToolHub 创建空的插件工具目录。
func NewToolHub() *ToolHub {
	return &ToolHub{owners: make(map[string]*toolHubOwner)}
}

// NewToolHubWithParents 创建聚合目录：本地注册的工具优先，同时只读聚合
// parents 中可见的工具（用于账号 Host 发现 node/cluster 插件工具，#631）。
//
// parents 在构造时固定去重并忽略 nil；不同账号使用各自的本地目录但可共享
// 同一个父目录，因此账号本地工具不会跨账号泄漏，node/cluster 工具可被
// 所有账号的 builtin/ai 发现和执行。
func NewToolHubWithParents(parents ...*ToolHub) *ToolHub {
	h := NewToolHub()
	seen := make(map[*ToolHub]bool, len(parents))
	for _, parent := range parents {
		if parent == nil || parent == h || seen[parent] {
			continue
		}
		seen[parent] = true
		h.parents = append(h.parents, parent)
	}
	return h
}

// PluginToolName 返回插件工具在模型/工具目录中的确定性暴露名：
// plugin_<sanitized-plugin>_<sanitized-tool>。
//
// 非 [A-Za-z0-9_-] 字符替换为 '_'；暴露名仍需满足工具名校验（长度 <=128）。
func PluginToolName(pluginName, toolName string) string {
	return "plugin_" + sanitizeToolName(pluginName) + "_" + sanitizeToolName(toolName)
}

// ReplaceOwner 原子替换某个提供方的全部工具；校验失败（非法定义、同一批重复、
// 与其它提供方重名）时不改变现有目录。
func (h *ToolHub) ReplaceOwner(owner string, tools []ToolRegistration) error {
	if h == nil {
		return errors.New("ai: tool hub is nil")
	}
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return errors.New("ai: tool hub owner is required")
	}
	if len(tools) == 0 {
		h.RemoveOwner(owner)
		return nil
	}
	if len(tools) > MaxToolsPerOwner {
		return fmt.Errorf("%w: owner %q exposes %d tools (max %d)", ErrInvalidTool, owner, len(tools), MaxToolsPerOwner)
	}
	entries := make(map[string]toolEntry, len(tools))
	names := make([]string, 0, len(tools))
	for _, reg := range tools {
		tool, err := ValidateTool(reg.Tool, reg.Executor)
		if err != nil {
			return err
		}
		if _, exists := entries[tool.Name]; exists {
			return fmt.Errorf("%w: duplicate tool %q from owner %q", ErrToolConflict, tool.Name, owner)
		}
		entries[tool.Name] = toolEntry{tool: tool, exec: reg.Executor}
		names = append(names, tool.Name)
	}
	sort.Strings(names)

	h.mu.Lock()
	if h.owners == nil {
		h.owners = make(map[string]*toolHubOwner)
	}
	otherKeys := make([]string, 0, len(h.owners))
	for key := range h.owners {
		if key != owner {
			otherKeys = append(otherKeys, key)
		}
	}
	sort.Strings(otherKeys)
	for _, key := range otherKeys {
		other := h.owners[key]
		if other == nil {
			continue
		}
		for _, name := range names {
			if _, exists := other.tools[name]; exists {
				h.mu.Unlock()
				return fmt.Errorf("%w: tool %q already registered by %q", ErrToolConflict, name, key)
			}
		}
	}
	// 与父目录（node/cluster 共享目录）同名冲突必须确定性拒绝，避免本地与
	// 跨 scope 工具在不同解析路径下产生不同赢家。
	for _, name := range names {
		if h.hasParentToolLocked(name) {
			h.mu.Unlock()
			return fmt.Errorf("%w: tool %q already registered in parent catalog", ErrToolConflict, name)
		}
	}
	h.seq++
	gen := h.seq
	ctx, cancel := context.WithCancel(context.Background())
	old := h.owners[owner]
	h.owners[owner] = &toolHubOwner{
		key:    owner,
		gen:    gen,
		ctx:    ctx,
		cancel: cancel,
		tools:  entries,
	}
	h.mu.Unlock()
	if old != nil && old.cancel != nil {
		// 旧代次的进行中调用随替换被取消，但旧调用不会命中新工具。
		old.cancel()
	}
	return nil
}

// RemoveOwner 移除提供方全部工具并取消其进行中的工具调用。
func (h *ToolHub) RemoveOwner(owner string) {
	if h == nil {
		return
	}
	owner = strings.TrimSpace(owner)
	h.mu.Lock()
	if h.owners == nil {
		h.mu.Unlock()
		return
	}
	old := h.owners[owner]
	delete(h.owners, owner)
	h.mu.Unlock()
	if old != nil && old.cancel != nil {
		old.cancel()
	}
}

// OwnerTools 返回某个提供方当前工具集合的快照（按名称排序）；用于 Host
// 事务回滚与测试断言。
func (h *ToolHub) OwnerTools(owner string) []ToolRegistration {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	entry := h.owners[strings.TrimSpace(owner)]
	if entry == nil {
		h.mu.RUnlock()
		return nil
	}
	names := make([]string, 0, len(entry.tools))
	for name := range entry.tools {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ToolRegistration, 0, len(names))
	for _, name := range names {
		e := entry.tools[name]
		tool := e.tool
		if len(tool.Schema) > 0 {
			tool.Schema = append([]byte(nil), tool.Schema...)
		}
		out = append(out, ToolRegistration{Tool: tool, Executor: e.exec})
	}
	h.mu.RUnlock()
	return out
}

// Get 返回工具定义快照（本地优先，然后按父目录顺序聚合）。
func (h *ToolHub) Get(name string) (Tool, bool) {
	if h == nil {
		return Tool{}, false
	}
	h.mu.RLock()
	for _, owner := range h.owners {
		if owner == nil {
			continue
		}
		entry, ok := owner.tools[name]
		if !ok {
			continue
		}
		tool := entry.tool
		if len(tool.Schema) > 0 {
			tool.Schema = append([]byte(nil), tool.Schema...)
		}
		h.mu.RUnlock()
		return tool, true
	}
	parents := append([]*ToolHub(nil), h.parents...)
	h.mu.RUnlock()
	for _, parent := range parents {
		if tool, ok := parent.Get(name); ok {
			return tool, true
		}
	}
	return Tool{}, false
}

// Has 报告工具是否在当前目录中。
func (h *ToolHub) Has(name string) bool {
	_, ok := h.Get(name)
	return ok
}

// List 返回全部提供方工具的合并快照（按暴露名排序）。
func (h *ToolHub) List() []Tool {
	if h == nil {
		return nil
	}
	byName := make(map[string]Tool)
	h.mu.RLock()
	parents := append([]*ToolHub(nil), h.parents...)
	for _, owner := range h.owners {
		if owner == nil {
			continue
		}
		for _, entry := range owner.tools {
			tool := entry.tool
			if len(tool.Schema) > 0 {
				tool.Schema = append([]byte(nil), tool.Schema...)
			}
			byName[tool.Name] = tool
		}
	}
	h.mu.RUnlock()
	for _, parent := range parents {
		for _, tool := range parent.List() {
			if _, exists := byName[tool.Name]; exists {
				continue
			}
			byName[tool.Name] = tool
		}
	}
	out := make([]Tool, 0, len(byName))
	for _, tool := range byName {
		out = append(out, tool)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ExecuteResult 在权限检查通过后执行插件工具。
//
// 行为与 [Registry.ExecuteResult] 一致（参数规范化、权限前置、panic 恢复），
// 并合并提供方生命周期 context：提供方被替换/移除时取消执行；如果执行期间
// 提供方被移除或替换，即使执行器忽略取消返回成功也返回 [ErrToolNotFound]，
// 避免已移除工具继续暴露结果（#435）。
func (h *ToolHub) ExecuteResult(ctx context.Context, name string, args jsonx.RawMessage, authorizer Authorizer) (ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	if h == nil {
		return ToolResult{}, fmt.Errorf("%w: %s", ErrToolNotFound, name)
	}
	h.mu.RLock()
	var (
		ownerKey string
		ownerGen uint64
		ownerCtx context.Context
		entry    toolEntry
		found    bool
	)
	for key, owner := range h.owners {
		if owner == nil {
			continue
		}
		if candidate, ok := owner.tools[name]; ok {
			ownerKey = key
			ownerGen = owner.gen
			ownerCtx = owner.ctx
			entry = candidate
			found = true
			break
		}
	}
	parents := append([]*ToolHub(nil), h.parents...)
	h.mu.RUnlock()
	if !found {
		for _, parent := range parents {
			result, err := parent.ExecuteResult(ctx, name, args, authorizer)
			if err == nil || !errors.Is(err, ErrToolNotFound) {
				return result, err
			}
		}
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
	execCtx, cancel := mergeToolContext(ctx, ownerCtx)
	defer cancel()
	result, execErr := executeToolResult(execCtx, entry.exec, normalized)
	if execErr != nil {
		if !h.toolCurrent(ownerKey, ownerGen, name) {
			return ToolResult{}, fmt.Errorf("%w: %s removed", ErrToolNotFound, name)
		}
		return ToolResult{}, execErr
	}
	if !h.toolCurrent(ownerKey, ownerGen, name) {
		return ToolResult{}, fmt.Errorf("%w: %s removed", ErrToolNotFound, name)
	}
	return result, nil
}

// hasParentToolLocked 检查父目录链中是否已存在同名工具；调用方持有 h.mu。
// 父目录按构造顺序形成无环 DAG，因此锁顺序固定为子 -> 父。
func (h *ToolHub) hasParentToolLocked(name string) bool {
	for _, parent := range h.parents {
		if parent != nil && parent.visibleTool(name) {
			return true
		}
	}
	return false
}

func (h *ToolHub) visibleTool(name string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, owner := range h.owners {
		if owner == nil {
			continue
		}
		if _, ok := owner.tools[name]; ok {
			return true
		}
	}
	for _, parent := range h.parents {
		if parent != nil && parent.visibleTool(name) {
			return true
		}
	}
	return false
}

func (h *ToolHub) toolCurrent(ownerKey string, gen uint64, name string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	owner := h.owners[ownerKey]
	if owner == nil || owner.gen != gen {
		return false
	}
	_, ok := owner.tools[name]
	return ok
}

// mergeToolContext 在父 context 被取消或提供方生命周期 context 被取消时都能
// 及时取消工具执行；stop 在调用返回时释放 AfterFunc 注册，不遗留 goroutine。
func mergeToolContext(parent, owner context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if owner == nil {
		return parent, func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	stopOwner := context.AfterFunc(owner, cancel)
	return ctx, func() {
		stopOwner()
		cancel()
	}
}
