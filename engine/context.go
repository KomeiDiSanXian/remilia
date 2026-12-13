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

	// ext 在单个事件的所有 handler 视图之间共享；身份字段各自独立。
	ext *contextExt

	// interactions 是引擎注入的交互回调服务（builtin/interactions 注册）；
	// 通过 Context.OnInteraction 暴露给插件。
	interactions InteractionService
}

// contextExt 是事件级共享的扩展值容器。
type contextExt struct {
	mu     sync.Mutex
	values map[string]any
}

// NewContext 创建 handler 上下文。
//
// 每个事件创建一个基础 Context；单次 Process 内每个命中的 matcher 会拿到一份
// 按自己身份准备好的副本（HandlerID/Command/Args/Definition 独立），
// Context.Get/Set 通过共享 ext 在整条事件内可见。handler 可以安全保留自己的
// Context 到事件处理结束之后（异步使用请自行复制可变数据）。
func NewContext(ctx context.Context, ev event.Event, emitter effect.Emitter) *Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return &Context{std: ctx, ev: ev, emitter: emitter, ext: &contextExt{}}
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
	if c.ext == nil {
		return nil, false
	}
	c.ext.mu.Lock()
	defer c.ext.mu.Unlock()
	v, ok := c.ext.values[key]
	return v, ok
}

// Set 写入扩展值。
func (c *Context) Set(key string, value any) {
	if c.ext == nil {
		c.ext = &contextExt{}
	}
	c.ext.mu.Lock()
	defer c.ext.mu.Unlock()
	if c.ext.values == nil {
		c.ext.values = make(map[string]any)
	}
	c.ext.values[key] = value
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
	ordinal := c.nextOrdinal()
	return c.emit(chat, target, action, msg,
		effect.MakeDedupKey(c.ev.DedupKey, c.handlerID, ordinal), ordinal)
}

// Stream 向当前会话发送一段流式文本快照（#184）。
//
// 同一 id 的分片按 seq 组成一条流式消息；text 是截至本分片的累计正文，
// 不是增量。final 必须在最后一片设置，否则不支持流式的平台不会发送任何
// 内容（见 transport.StreamFallback）。示例：
//
//	var b strings.Builder
//	for i, delta := range deltas {
//	    b.WriteString(delta)
//	    if err := ctx.Stream("answer", i, i == len(deltas)-1, b.String()); err != nil {
//	        return err
//	    }
//	}
//
// 同一 (id, seq) 重复产出会被 outbox 去重；需要修正内容时请使用新的 seq。
func (c *Context) Stream(id string, seq int, final bool, text string) error {
	return c.StreamTo(c.ev.Chat, id, seq, final, text)
}

// StreamTo 向指定会话发送流式文本快照。
func (c *Context) StreamTo(chat event.Chat, id string, seq int, final bool, text string) error {
	if id == "" {
		return errors.New("engine: stream id is empty")
	}
	if seq < 0 {
		return errors.New("engine: stream seq is negative")
	}
	ordinal := c.nextOrdinal()
	msg := effect.Message{
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
		Stream:   &effect.StreamSpec{ID: id, Seq: seq, Final: final},
	}
	return c.emit(chat, "", effect.ActionSend, msg,
		effect.MakeStreamDedupKey(c.ev.DedupKey, c.handlerID, id, seq), ordinal)
}

// nextOrdinal 返回当前效果的序号并推进。
func (c *Context) nextOrdinal() int {
	ordinal := c.ordinal
	c.ordinal++
	return ordinal
}

// emit 构造并提交效果；dedupKey 已经包含幂等语义。
func (c *Context) emit(chat event.Chat, target string, action effect.Action, msg effect.Message, dedupKey string, ordinal int) error {
	if c.emitter == nil {
		return errors.New("engine: emitter is nil")
	}
	eff := effect.Effect{
		ID:       c.ev.ID + "/" + c.handlerID + "/" + strconv.Itoa(ordinal),
		DedupKey: dedupKey,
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

// forHandler 复制出某个 matcher 专属的执行视图。
//
// 修复 #226：HandlerID/group/inv/def/ordinal 按 handler 隔离，ext 指针共享，
// 既恢复 pre-#189 的“每个 handler 一份 Context”，又保持事件级 Get/Set 语义。
// 这里不复制锁（Context 本身不再内嵌 mutex），go vet 的 copylocks 检查可通过。
func (c *Context) forHandler(id, group string, inv *command.Invocation, def *command.Definition) *Context {
	out := *c
	out.handlerID = id
	out.group = group
	out.inv = inv
	out.def = def
	out.ordinal = 0
	return &out
}
