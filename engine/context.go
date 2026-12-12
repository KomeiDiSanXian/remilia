// Package engine 提供 v2 的同步 COW 路由/执行引擎。
//
// Engine.Process 在调用方 goroutine 内同步执行所有命中 handler；
// 并发、生命周期和出站由 runtime/effect 层负责。
package engine

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// Context 是 handler 的执行上下文。
type Context struct {
	std     context.Context
	ev      event.Event
	emitter effect.Emitter

	handlerID string
	ordinal   int
	group     string
	inv       *command.Invocation
	def       *command.Definition

	mu  sync.Mutex
	ext map[string]any
}

// NewContext 创建 handler 上下文。
//
// Engine.Process 使用内部池复用 Context；handler 只能在本次 Process 调用期间
// 持有 *Context，异步使用必须复制所需数据（与 v1 的 Context 生命周期一致）。
func NewContext(ctx context.Context, ev event.Event, emitter effect.Emitter) *Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return &Context{std: ctx, ev: ev, emitter: emitter}
}

var contextPool = sync.Pool{
	New: func() any {
		return &Context{}
	},
}

func acquireContext(ctx context.Context, ev event.Event, emitter effect.Emitter) *Context {
	if ctx == nil {
		ctx = context.Background()
	}
	c := contextPool.Get().(*Context)
	c.std = ctx
	c.ev = ev
	c.emitter = emitter
	return c
}

func releaseContext(c *Context) {
	if c == nil {
		return
	}
	c.std = nil
	c.ev = event.Event{}
	c.emitter = nil
	c.handlerID = ""
	c.ordinal = 0
	c.group = ""
	c.inv = nil
	c.def = nil
	if c.ext != nil {
		clear(c.ext)
	}
	contextPool.Put(c)
}

// Context 返回标准 context。
func (c *Context) Context() context.Context { return c.std }

// Event 返回当前事件。
func (c *Context) Event() event.Event { return c.ev }

// HandlerID 返回引擎注入的稳定 handler 标识。
func (c *Context) HandlerID() string { return c.handlerID }

// MatcherGroup 返回当前 matcher 所属插件分组（由 Host 注册时设置）。
func (c *Context) MatcherGroup() string { return c.group }

// Command 返回命中的命令名；非命令 matcher 返回空。
func (c *Context) Command() string {
	if c.inv == nil {
		return ""
	}
	return c.inv.Name
}

// Args 返回位置参数。
func (c *Context) Args() []string {
	if c.inv == nil {
		return nil
	}
	return append([]string(nil), c.inv.Args...)
}

// Flag 返回 flag 值。
func (c *Context) Flag(name string) (string, bool) {
	if c.inv == nil {
		return "", false
	}
	return c.inv.Flag(name)
}

// BoolFlag 返回无值 flag 是否出现。
func (c *Context) BoolFlag(name string) bool {
	if c.inv == nil {
		return false
	}
	return c.inv.BoolFlag(name)
}

// Invocation 返回完整命令解析结果。
func (c *Context) Invocation() (command.Invocation, bool) {
	if c.inv == nil {
		return command.Invocation{}, false
	}
	return *c.inv, true
}

// Definition 返回命中的命令定义。
func (c *Context) Definition() (command.Definition, bool) {
	if c.def == nil {
		return command.Definition{}, false
	}
	return *c.def, true
}

// Get 读取扩展值。
func (c *Context) Get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.ext[key]
	return v, ok
}

// Set 写入扩展值。
func (c *Context) Set(key string, value any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ext == nil {
		c.ext = make(map[string]any)
	}
	c.ext[key] = value
}

// Reply 发送一条文本/段消息。
func (c *Context) Reply(segments ...event.Segment) error {
	return c.Emit(effect.ActionSend, effect.Message{Segments: segments})
}

// Emit 产出效果；effect 的 DedupKey 由事件 + handlerID + ordinal 稳定生成。
func (c *Context) Emit(action effect.Action, msg effect.Message) error {
	return c.EmitTo(c.ev.Chat, action, msg)
}

// EmitTo 向指定会话产出效果（广播/跨会话通知）。
func (c *Context) EmitTo(chat event.Chat, action effect.Action, msg effect.Message) error {
	return c.EmitToTarget(chat, "", action, msg)
}

// EmitToTarget 向指定会话产出带目标用户的效果（禁言/踢人）。
func (c *Context) EmitToTarget(chat event.Chat, target string, action effect.Action, msg effect.Message) error {
	if c.emitter == nil {
		return errors.New("engine: emitter is nil")
	}
	ordinal := c.ordinal
	c.ordinal++
	eff := effect.Effect{
		ID:       c.ev.ID + "/" + c.handlerID + "/" + strconv.Itoa(ordinal),
		DedupKey: effect.MakeDedupKey(c.ev.DedupKey, c.handlerID, ordinal),
		Seq:      c.ev.Seq,
		ShardKey: effect.MakeShardKey(c.ev.AccountRef(), chat.ID),
		ReplyTo:  c.ev.DedupKey,
		Target:   target,
		Action:   action,
		Chat:     chat,
		Message:  msg,
	}
	return c.emitter.Emit(c.std, eff)
}

// prepare 重置当前 matcher 的执行视图。
//
// Process 在单次事件内复用同一个 Context（与 v1 语义一致）：handler 不得在
// 返回后继续持有 *Context；需要异步使用时必须自行复制所需数据。
func (c *Context) prepare(id, group string, inv *command.Invocation, def *command.Definition) {
	c.handlerID = id
	c.group = group
	c.inv = inv
	c.def = def
	c.ordinal = 0
}
