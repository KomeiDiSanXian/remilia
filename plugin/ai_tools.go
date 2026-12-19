package plugin

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
)

// AIToolRegistrar 是绑定当前插件 Setup/Activate/Reload 生命周期会话的 AI
// 工具注册器（#435）。
//
// 用法：
//
//	if err := pctx.AITools.Register(ai.Tool{
//	    Name: "lookup", Description: "...", Permission: "ai.tool.demo.lookup",
//	    Schema: jsonx.RawMessage(`{"type":"object","properties":{...}}`),
//	}, ai.ToolExecutorFunc(func(ctx context.Context, args jsonx.RawMessage) (string, error) {
//	    return "...", nil
//	})); err != nil { return err }
//
// 注册先暂存在生命周期的扩展会话中：Setup/Activate/Reload 成功提交后才原子
// 出现在 Host 的 AI 工具目录；失败/超时/取消不会留下孤儿工具，旧实例的工具
// 与进行中调用在回滚时保留。Disable/Teardown 移除工具并取消进行中的调用；
// 提交后仍可调用 Register/Unregister 原子更新当前插件的工具集合。
//
// 工具名会被确定性地命名空间化为 ai.PluginToolName(插件名, 工具名)，即
// plugin_<sanitized-plugin>_<sanitized-name>；同一生命周期重复注册同名工具
// 返回 ErrExtensionDuplicate（同时匹配 ai.ErrToolConflict），跨插件冲突返回
// ErrExtensionConflict/ai.ErrToolConflict。nil 接收者安全（空操作）。
type AIToolRegistrar struct {
	session *extensionSession
}

// Register 注册或替换（继承自上一生命周期/上一次 Setup 的同名）当前插件的 AI 工具。
func (r *AIToolRegistrar) Register(tool coreai.Tool, exec coreai.ToolExecutor) error {
	if r == nil || r.session == nil {
		return nil
	}
	return r.session.addAITool(tool, exec)
}

// Unregister 按逻辑工具名移除当前插件的 AI 工具；不存在时是幂等的空操作。
func (r *AIToolRegistrar) Unregister(name string) error {
	if r == nil || r.session == nil {
		return nil
	}
	return r.session.removeAITool(name)
}

// List 返回当前生命周期会话暂存/生效的 AI 工具定义快照（按暴露名排序）。
func (r *AIToolRegistrar) List() []coreai.Tool {
	if r == nil || r.session == nil {
		return nil
	}
	return r.session.listAITools()
}

func (s *extensionSession) addAITool(tool coreai.Tool, exec coreai.ToolExecutor) error {
	if s == nil {
		return ErrExtensionClosed
	}
	logical, err := coreai.ValidateTool(tool, exec)
	if err != nil {
		return err
	}
	exposed := coreai.PluginToolName(s.plugin, logical.Name)
	logical.Name = exposed
	normalized, err := coreai.ValidateTool(logical, exec)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrExtensionClosed
	}
	if s.aiTools == nil {
		s.aiTools = make(map[string]coreai.ToolRegistration)
	}
	if s.aiAddedTools == nil {
		s.aiAddedTools = make(map[string]bool)
	}
	if s.aiAddedTools[exposed] {
		return fmt.Errorf("%w: tool %q: %w", ErrExtensionDuplicate, exposed, coreai.ErrToolConflict)
	}
	prev, hadPrev := s.aiTools[exposed]
	prevAdded := s.aiAddedTools[exposed]
	if !hadPrev && len(s.aiTools) >= coreai.MaxToolsPerOwner {
		return fmt.Errorf("%w: plugin %q exceeds %d AI tools", ErrExtensionInvalid, s.plugin, coreai.MaxToolsPerOwner)
	}
	s.aiTools[exposed] = coreai.ToolRegistration{Tool: normalized, Executor: exec}
	s.aiAddedTools[exposed] = true
	if s.committed {
		if err := s.publishAIToolsLocked(); err != nil {
			if hadPrev {
				s.aiTools[exposed] = prev
			} else {
				delete(s.aiTools, exposed)
			}
			if prevAdded {
				s.aiAddedTools[exposed] = true
			} else {
				delete(s.aiAddedTools, exposed)
			}
			return err
		}
	}
	return nil
}

func (s *extensionSession) removeAITool(name string) error {
	if s == nil {
		return ErrExtensionClosed
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	exposed := coreai.PluginToolName(s.plugin, name)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrExtensionClosed
	}
	prev, ok := s.aiTools[exposed]
	if !ok {
		return nil
	}
	prevAdded := s.aiAddedTools[exposed]
	delete(s.aiTools, exposed)
	delete(s.aiAddedTools, exposed)
	if s.committed {
		if err := s.publishAIToolsLocked(); err != nil {
			s.aiTools[exposed] = prev
			s.aiAddedTools[exposed] = prevAdded
			return err
		}
	}
	return nil
}

func (s *extensionSession) listAITools() []coreai.Tool {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.aiTools) == 0 {
		return nil
	}
	names := make([]string, 0, len(s.aiTools))
	for name := range s.aiTools {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]coreai.Tool, 0, len(names))
	for _, name := range names {
		reg := s.aiTools[name]
		tool := reg.Tool
		if len(tool.Schema) > 0 {
			tool.Schema = append([]byte(nil), tool.Schema...)
		}
		out = append(out, tool)
	}
	return out
}

func (s *extensionSession) aiToolSnapshotLocked() []coreai.ToolRegistration {
	if len(s.aiTools) == 0 {
		return nil
	}
	names := make([]string, 0, len(s.aiTools))
	for name := range s.aiTools {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]coreai.ToolRegistration, 0, len(names))
	for _, name := range names {
		reg := s.aiTools[name]
		tool := reg.Tool
		if len(tool.Schema) > 0 {
			tool.Schema = append([]byte(nil), tool.Schema...)
		}
		out = append(out, coreai.ToolRegistration{Tool: tool, Executor: reg.Executor})
	}
	return out
}

func (s *extensionSession) publishAIToolsLocked() error {
	if s == nil || s.host == nil || s.host.aiTools == nil {
		return nil
	}
	snapshot := s.aiToolSnapshotLocked()
	if len(snapshot) == 0 {
		s.host.aiTools.RemoveOwner(s.ownerKey)
		return nil
	}
	if err := s.host.aiTools.ReplaceOwner(s.ownerKey, snapshot); err != nil {
		if errors.Is(err, coreai.ErrToolConflict) {
			return fmt.Errorf("%w: %w", ErrExtensionConflict, err)
		}
		return err
	}
	return nil
}
