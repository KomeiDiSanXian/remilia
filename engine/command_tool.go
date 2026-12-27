package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

var (
	// ErrCommandToolNotFound 表示命令工具未注册、未 opt-in 或已随插件停用/重载移除（#435）。
	ErrCommandToolNotFound = errors.New("engine: command tool not found or not exposed")
	// ErrCommandDenied 表示调用者缺少命令自身声明的权限（#435）。
	ErrCommandDenied = errors.New("engine: command permission denied")
)

// CommandToolInfo 是显式 opt-in 为 AI 工具的命令元数据快照（#435）。
type CommandToolInfo struct {
	// Name 是暴露给模型的工具名（Definition.ToolName）。
	Name string
	// Tool 是命令工具声明副本。
	Tool command.ToolSpec
	// Definition 是用于参数 schema/绑定/权限检查的命令定义副本。
	Definition command.Definition
	// Permissions 是命令 matcher 生效的权限列表（满足任一）。
	Permissions []string
	// MatcherID 是提供该命令的 matcher 标识。
	MatcherID string
	// Kind 是 matcher 限定的消息种类；空表示通配。
	Kind event.Kind
}

type commandToolCandidate struct {
	info    CommandToolInfo
	matcher *Matcher
	order   int
}

// CommandTools 返回指定事件种类可用的显式 opt-in 命令工具（按暴露名排序）。
//
// 未设置 Definition.Tool 的命令永不出现；停用分组与过期临时 matcher 不出现；
// 同一暴露名跨定义冲突时按确定顺序选择并可通过 Engine.Validate 检测。
func (e *Engine) CommandTools(kind event.Kind) []CommandToolInfo {
	if e == nil {
		return nil
	}
	state := e.state.Load().(*engineState)
	candidates := commandToolCandidates(state, kind)
	out := make([]CommandToolInfo, 0, len(candidates))
	for _, cand := range candidates {
		out = append(out, cand.info)
	}
	return out
}

// CommandTool 按事件种类与暴露名查找命令工具。
func (e *Engine) CommandTool(kind event.Kind, name string) (CommandToolInfo, bool) {
	if e == nil {
		return CommandToolInfo{}, false
	}
	state := e.state.Load().(*engineState)
	cand, ok := findCommandToolCandidate(state, kind, name)
	if !ok {
		return CommandToolInfo{}, false
	}
	return cand.info, true
}

func commandToolCandidates(state *engineState, kind event.Kind) []commandToolCandidate {
	if state == nil {
		return nil
	}
	now := state.now()
	byName := make(map[string]commandToolCandidate)
	for order, m := range state.matchers {
		if m == nil || m.handler == nil || m.removed.Load() {
			continue
		}
		if m.def == nil || m.def.Tool == nil || m.err != nil {
			continue
		}
		if _, off := state.disabled[m.group]; off {
			continue
		}
		if m.isTemp() && m.expired(now) {
			continue
		}
		if kind != "" && m.kind != "" && m.kind != kind {
			continue
		}
		name := m.def.ToolName()
		if name == "" {
			continue
		}
		info := CommandToolInfo{
			Name:        name,
			Tool:        *m.def.Tool,
			Definition:  cloneCommandDefinition(*m.def),
			Permissions: append([]string(nil), m.perms...),
			MatcherID:   m.id,
			Kind:        m.kind,
		}
		cand := commandToolCandidate{info: info, matcher: m, order: order}
		if prev, exists := byName[name]; exists {
			if commandToolCandidateLess(cand, prev, kind) {
				byName[name] = cand
			}
			continue
		}
		byName[name] = cand
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]commandToolCandidate, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out
}

// commandToolCandidateLess 定义同名候选的确定性选择顺序：优先精确匹配种类，
// 再按命令定义名、matcher ID 与注册顺序。
func commandToolCandidateLess(a, b commandToolCandidate, kind event.Kind) bool {
	if kind != "" {
		as := a.matcher.kind == kind
		bs := b.matcher.kind == kind
		if as != bs {
			return as
		}
	}
	if a.info.Definition.Name != b.info.Definition.Name {
		return a.info.Definition.Name < b.info.Definition.Name
	}
	if a.info.MatcherID != b.info.MatcherID {
		return a.info.MatcherID < b.info.MatcherID
	}
	return a.order < b.order
}

func findCommandToolCandidate(state *engineState, kind event.Kind, name string) (commandToolCandidate, bool) {
	for _, cand := range commandToolCandidates(state, kind) {
		if cand.info.Name == name {
			return cand, true
		}
	}
	return commandToolCandidate{}, false
}

// validateCommandToolConflicts 检测不同命令定义声明相同暴露工具名的冲突。
func (e *Engine) validateCommandToolConflicts(state *engineState) error {
	if state == nil {
		return nil
	}
	now := state.now()
	seen := make(map[string]string)
	for _, m := range state.matchers {
		if m == nil || m.handler == nil || m.removed.Load() || m.def == nil || m.def.Tool == nil || m.err != nil {
			continue
		}
		if _, off := state.disabled[m.group]; off {
			continue
		}
		if m.isTemp() && m.expired(now) {
			continue
		}
		name := m.def.ToolName()
		if name == "" {
			continue
		}
		if owner, exists := seen[name]; exists && owner != m.def.Name {
			return fmt.Errorf("engine: command tool name %q conflict between commands %q and %q", name, owner, m.def.Name)
		}
		seen[name] = m.def.Name
	}
	return nil
}

func cloneCommandDefinition(in command.Definition) command.Definition {
	out := in
	out.Aliases = append([]string(nil), in.Aliases...)
	out.Permissions = append([]string(nil), in.Permissions...)
	out.Examples = append([]string(nil), in.Examples...)
	out.Subcommands = append([]command.Subcommand(nil), in.Subcommands...)
	for i := range out.Subcommands {
		out.Subcommands[i].Permissions = append([]string(nil), in.Subcommands[i].Permissions...)
	}
	out.Arguments = cloneArguments(in.Arguments)
	out.Flags = cloneArguments(in.Flags)
	if in.Tool != nil {
		tool := *in.Tool
		out.Tool = &tool
	}
	return out
}

// InvokeCommandTool 在命令权限检查、参数/flag 绑定校验通过后执行命令 handler（#435）。
//
// 仅接受 Definition.Tool 非 nil 的已注册命令；权限检查使用引擎注入的
// Authorizer 且满足任一权限即通过（无 Authorizer 时带权限命令 fail closed）。
// handler 在由 inv 构造的独立 Context 上运行：c.Definition()/c.Invocation()/
// c.Args()/c.Flags() 均为本次结构化参数；效果写入传入 emitter（不会触达真实
// 平台）。panic 转成不含内部堆栈的错误；调用方仍应做超时、panic 与审计包装。
func (e *Engine) InvokeCommandTool(ctx context.Context, kind event.Kind, ev event.Event, name string, inv command.Invocation, emitter effect.Emitter) error {
	if e == nil {
		return ErrCommandToolNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	state := e.state.Load().(*engineState)
	cand, ok := findCommandToolCandidate(state, kind, name)
	if !ok || cand.matcher == nil || cand.matcher.handler == nil {
		return fmt.Errorf("%w: %s", ErrCommandToolNotFound, name)
	}
	if len(cand.info.Permissions) > 0 {
		authorizer := state.authorizer
		if authorizer == nil || !authorizer.Authorize(ctx, ev, cand.info.Permissions...) {
			return fmt.Errorf("%w: command %s requires %v", ErrCommandDenied, cand.info.Definition.Name, cand.info.Permissions)
		}
	}
	def := cand.info.Definition
	if inv.Name == "" {
		inv.Name = def.Name
	}
	matchedName := slices.Contains(def.Names(), inv.Name)
	if !matchedName {
		return fmt.Errorf("engine: command tool %s invocation name %q does not match command %q", name, inv.Name, def.Name)
	}
	if _, err := def.Bind(inv); err != nil {
		return fmt.Errorf("engine: command tool %s bind arguments: %w", name, err)
	}
	if _, err := def.BindFlags(inv); err != nil {
		return fmt.Errorf("engine: command tool %s bind flags: %w", name, err)
	}
	invCopy := inv
	invCopy.Args = append([]string(nil), inv.Args...)
	if inv.Flags != nil {
		invCopy.Flags = make(map[string]string, len(inv.Flags))
		maps.Copy(invCopy.Flags, inv.Flags)
	}
	if inv.BoolFlags != nil {
		invCopy.BoolFlags = make(map[string]bool, len(inv.BoolFlags))
		maps.Copy(invCopy.BoolFlags, inv.BoolFlags)
	}
	matcher := cand.matcher
	bundle := &contextBundle{
		data: contextData{
			ev:           ev,
			emitter:      emitter,
			interactions: state.interactions,
			primitives:   state.primitives,
			matchers:     []*Matcher{matcher},
			slashInv:     &invCopy,
		},
	}
	bundle.data.setContext(ctx)
	if matcher.prefix != "/" {
		bundle.data.customInv = &customInvStore{byPrefix: map[string]*command.Invocation{matcher.prefix: &invCopy}}
	}
	bundle.ctx.data = &bundle.data
	c := &bundle.ctx
	if err := invoke(c, matcher.handler); err != nil {
		if he, ok := errors.AsType[*HandlerError](err); ok {
			if he.Stack != nil {
				return fmt.Errorf("engine: command tool %s handler panic: %w", name, he.Err)
			}
			return fmt.Errorf("engine: command tool %s handler failed: %w", name, he.Err)
		}
		return err
	}
	return nil
}
