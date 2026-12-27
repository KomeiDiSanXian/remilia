package plugin

import (
	"fmt"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// CommandOptions 控制多事件命令注册的通用选项。
//
// 这些字段与 Engine.OnDefinition 链式 API 一一对应：Rules 透传给
// OnDefinition，Block 对应 Matcher.Block，OnDenied 对应 Matcher.OnDenied。
// 复杂 matcher（正则/前缀/Bind/Once/TTL/Priority 等）仍应直接使用完整
// Engine API；本 helper 不限制也不替代它。
type CommandOptions struct {
	// Rules 是在命令匹配后、handler 执行前求值的额外规则。
	Rules []engine.Rule
	// Block 表示命中或权限拒绝执行 OnDenied 后停止继续路由同一事件。
	Block bool
	// OnDenied 是权限不足时的处理器（可选）。
	OnDenied engine.Handler
}

// commandRegistrationState 记录当前 Setup Context 中 helper 已注册的 matcher ID，
// 用于在同一 Setup 内拒绝重复注册。每个 Context 独立，不跨代次共享。
type commandRegistrationState struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

func newCommandRegistrationState() *commandRegistrationState {
	return &commandRegistrationState{ids: make(map[string]struct{})}
}

// RegisterCommand 把同一个 command.Definition 注册到所有给定的 event.Kind 上。
//
// 它等价于对每个 kind 调用 RegisterCommandWith(ctx, def, handler, CommandOptions{}, kind)。
// 注册在 Setup 时立即校验（nil Context/Engine/PluginName、nil handler、非法
// Definition、空 kind、重复 kind、同一 Setup 重复注册），校验失败不会留下部分
// matcher。生成的 matcher ID 为 "<plugin>/<command>/<kind>"，在 Host Reload /
// Disable / Enable 后保持稳定，并随 Host 的插件注册分组一起清理。
func RegisterCommand(ctx *Context, def command.Definition, handler engine.Handler, kinds ...event.Kind) error {
	return RegisterCommandWith(ctx, def, handler, CommandOptions{}, kinds...)
}

// RegisterCommandWith 与 RegisterCommand 相同，但允许指定 Rules/Block/OnDenied。
//
// 所有校验在注册第一个 matcher 之前完成；任一 kind 非法或与本次/本次 Setup 中
// 已注册的 ID 冲突时，整次调用失败且不注册任何 matcher。
func RegisterCommandWith(ctx *Context, def command.Definition, handler engine.Handler, opts CommandOptions, kinds ...event.Kind) error {
	commandLabel := def.Name
	if ctx == nil {
		return fmt.Errorf("plugin: RegisterCommand(%q): context is nil", commandLabel)
	}
	prefix := contextPluginPrefix(ctx)
	if ctx.PluginName == "" {
		return fmt.Errorf("plugin: RegisterCommand(%q): Context.PluginName is empty; use a Host-managed Setup/Activate context", commandLabel)
	}
	if ctx.Engine == nil {
		return fmt.Errorf("%sRegisterCommand(%q): Engine is nil (configure HostConfig.Engine)", prefix, commandLabel)
	}
	if handler == nil {
		return fmt.Errorf("%sRegisterCommand(%q): handler is nil", prefix, commandLabel)
	}
	if err := def.Validate(); err != nil {
		return fmt.Errorf("%sRegisterCommand(%q): invalid command definition: %w", prefix, commandLabel, err)
	}
	if len(kinds) == 0 {
		return fmt.Errorf("%sRegisterCommand(%q): at least one event kind is required", prefix, commandLabel)
	}
	seenKinds := make(map[event.Kind]struct{}, len(kinds))
	for _, kind := range kinds {
		if kind == "" {
			return fmt.Errorf("%sRegisterCommand(%q): event kind must not be empty", prefix, commandLabel)
		}
		if _, dup := seenKinds[kind]; dup {
			return fmt.Errorf("%sRegisterCommand(%q): duplicate event kind %q", prefix, commandLabel, kind)
		}
		seenKinds[kind] = struct{}{}
	}

	state := ctx.commandState
	if state == nil {
		// 手工构造的 Context 没有 Host 初始化的状态。Setup 注册是串行的；
		// 这里懒初始化即可覆盖单元测试/嵌入式调用。
		state = newCommandRegistrationState()
		ctx.commandState = state
	}
	ids := make([]string, len(kinds))
	state.mu.Lock()
	for i, kind := range kinds {
		id := commandMatcherID(ctx.PluginName, def.Name, kind)
		if _, exists := state.ids[id]; exists {
			state.mu.Unlock()
			return fmt.Errorf("%sRegisterCommand(%q): duplicate registration for kind %q (matcher ID %q already registered in this setup)",
				prefix, commandLabel, kind, id)
		}
		ids[i] = id
	}
	for _, id := range ids {
		state.ids[id] = struct{}{}
	}
	state.mu.Unlock()

	for i, kind := range kinds {
		matcher := ctx.Engine.OnDefinition(kind, def, opts.Rules...).ID(ids[i])
		if opts.Block {
			matcher.Block()
		}
		if opts.OnDenied != nil {
			matcher.OnDenied(opts.OnDenied)
		}
		matcher.Handle(handler)
	}
	return nil
}

func commandMatcherID(pluginName, commandName string, kind event.Kind) string {
	return pluginName + "/" + commandName + "/" + string(kind)
}
