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
//	    Schema: ai.RawMessage(`{"type":"object","properties":{...}}`),
//	}, ai.ToolExecutorFunc(func(ctx context.Context, args ai.RawMessage) (string, error) {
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

// withSessionTarget 沿后继链找到当前生效会话并在其会话锁内执行 fn。
// Setup 会话在 Activate/同实例 Reload 后保持未关闭以复用健康句柄，但 AI 工具
// 与健康变更必须落到当前会话，不能基于旧快照覆盖当前注册（#913）。
func (s *extensionSession) withSessionTarget(fn func(*extensionSession) error) error {
	if s == nil {
		return ErrExtensionClosed
	}
	cur := s
	for hops := 0; cur != nil && hops < 64; hops++ {
		cur.mu.Lock()
		if cur.closed {
			cur.mu.Unlock()
			return ErrExtensionClosed
		}
		if cur.successor != nil {
			next := cur.successor
			cur.mu.Unlock()
			cur = next
			continue
		}
		err := fn(cur)
		cur.mu.Unlock()
		return err
	}
	return ErrExtensionClosed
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
	registration := coreai.ToolRegistration{Tool: normalized, Executor: exec}
	return s.withSessionTarget(func(target *extensionSession) error {
		if target.aiTools == nil {
			target.aiTools = make(map[string]coreai.ToolRegistration)
		}
		if target.aiAddedTools == nil {
			target.aiAddedTools = make(map[string]bool)
		}
		if target.aiAddedTools[exposed] {
			return fmt.Errorf("%w: tool %q: %w", ErrExtensionDuplicate, exposed, coreai.ErrToolConflict)
		}
		prev, hadPrev := target.aiTools[exposed]
		prevAdded := target.aiAddedTools[exposed]
		if !hadPrev && len(target.aiTools) >= coreai.MaxToolsPerOwner {
			return fmt.Errorf("%w: plugin %q exceeds %d AI tools", ErrExtensionInvalid, target.plugin, coreai.MaxToolsPerOwner)
		}
		target.aiTools[exposed] = registration
		target.aiAddedTools[exposed] = true
		if target.committed {
			if err := target.publishAIToolsLocked(); err != nil {
				if hadPrev {
					target.aiTools[exposed] = prev
				} else {
					delete(target.aiTools, exposed)
				}
				if prevAdded {
					target.aiAddedTools[exposed] = true
				} else {
					delete(target.aiAddedTools, exposed)
				}
				return err
			}
		} else {
			if target.aiStaged == nil {
				target.aiStaged = make(map[string]aiToolStage)
			}
			target.aiStaged[exposed] = aiToolStage{reg: registration}
		}
		return nil
	})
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
	return s.withSessionTarget(func(target *extensionSession) error {
		prev, ok := target.aiTools[exposed]
		if !ok {
			return nil
		}
		prevAdded := target.aiAddedTools[exposed]
		delete(target.aiTools, exposed)
		delete(target.aiAddedTools, exposed)
		if target.committed {
			if err := target.publishAIToolsLocked(); err != nil {
				target.aiTools[exposed] = prev
				target.aiAddedTools[exposed] = prevAdded
				return err
			}
		} else {
			if target.aiStaged == nil {
				target.aiStaged = make(map[string]aiToolStage)
			}
			target.aiStaged[exposed] = aiToolStage{remove: true}
		}
		return nil
	})
}

func (s *extensionSession) listAITools() []coreai.Tool {
	if s == nil {
		return nil
	}
	var out []coreai.Tool
	_ = s.withSessionTarget(func(target *extensionSession) error {
		if len(target.aiTools) == 0 {
			return nil
		}
		names := make([]string, 0, len(target.aiTools))
		for name := range target.aiTools {
			names = append(names, name)
		}
		sort.Strings(names)
		out = make([]coreai.Tool, 0, len(names))
		for _, name := range names {
			reg := target.aiTools[name]
			tool := reg.Tool
			if len(tool.Schema) > 0 {
				tool.Schema = append([]byte(nil), tool.Schema...)
			}
			out = append(out, tool)
		}
		return nil
	})
	return out
}

func (s *extensionSession) aiToolSnapshotLocked() []coreai.ToolRegistration {
	return aiToolSnapshotFromMap(s.aiTools)
}

func aiToolSnapshotFromMap(tools map[string]coreai.ToolRegistration) []coreai.ToolRegistration {
	if len(tools) == 0 {
		return nil
	}
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]coreai.ToolRegistration, 0, len(names))
	for _, name := range names {
		reg := tools[name]
		tool := reg.Tool
		if len(tool.Schema) > 0 {
			tool.Schema = append([]byte(nil), tool.Schema...)
		}
		out = append(out, coreai.ToolRegistration{Tool: tool, Executor: reg.Executor})
	}
	return out
}

func (s *extensionSession) publishAIToolsLocked() error {
	return s.publishAIToolsSnapshotLocked(s.aiToolSnapshotLocked())
}

func (s *extensionSession) publishAIToolsSnapshotLocked(snapshot []coreai.ToolRegistration) error {
	if s == nil || s.host == nil || s.host.aiTools == nil {
		return nil
	}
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
