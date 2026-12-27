// Package engine 提供 v2 的同步 COW 路由/执行引擎。
//
// Engine.Process 在调用方 goroutine 内同步执行所有命中 handler；
// 并发、生命周期和出站由 runtime/effect 层负责。
package engine

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// Context 是 handler 的执行上下文。
//
// 每个事件的所有 handler 共享一份 contextData（标准 context、事件、emitter、
// 交互服务、解析结果与扩展值），而每个命中的 matcher 拥有独立的轻量 Context
// 视图（共享数据指针与 matcher 下标）。Process 可以把同一次事件内
// 可能用到的视图放进一次连续分配，既保持保留引用的身份语义，又避免每命中
// 一次就做一次堆分配。
type Context struct {
	data *contextData
	// idx 是当前事件候选列表中的 matcher 下标；16B 视图只保存共享数据指针与
	// 下标，避免每个视图再写一个指针字段（写屏障/GC 扫描）。
	idx int
}

// stdContextHolder 包装标准 context 供 atomic.Pointer 发布；独立 holder 类型
// 避免 atomic.Value 对具体动态类型的限制，并让 SetStdContext 并发安全。
type stdContextHolder struct {
	ctx context.Context
}

// contextData 是单个事件共享的数据；handler 保留 Context 后仍可安全读取。
type contextData struct {
	// std 指向当前标准 context；初始值指向内嵌 stdHolder，避免每事件额外分配。
	std atomic.Pointer[stdContextHolder]
	// stdHolder 是初始标准 context 的存储；仅在首次发布前写入。
	stdHolder    stdContextHolder
	ev           event.Event
	emitter      effect.Emitter
	interactions InteractionService
	// primitives 是注入的时钟/随机/ID 原语；缺省真实实现。
	primitives clock.Source
	// matchers 是本次事件解析出的候选列表，Context.idx 通过它取得 matcher 身份。
	matchers []*Matcher
	// slashInv 是默认前缀 "/" 的解析结果（事件内共享、指针稳定，分发前写入）。
	slashInv *command.Invocation
	// customInv 保存自定义/无前缀 Definition 的解析结果（仅在需要时分配）。
	customInv *customInvStore
	// 每次 effect 的 ordinal 按 Context 分开记录；ext.mu 保护这些字段。
	// 多个 handler 都产出时才把额外映射放进 ext.values 的私有键。
	ordCtx *Context
	ordVal int
	ext    contextExt
	// cancel/cancelMu 供 Clone 的独立 Cancel 使用；原事件 contextData 为 nil。
	cancelMu sync.Mutex
	cancel   context.CancelFunc
}

func (d *contextData) setContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d.std.Load() == nil {
		// 初始化阶段（尚未发布给其它 goroutine）：复用内嵌 holder，零额外分配。
		d.stdHolder.ctx = ctx
		d.std.Store(&d.stdHolder)
		return
	}
	d.std.Store(&stdContextHolder{ctx: ctx})
}

func (d *contextData) context() context.Context {
	if d == nil {
		return nil
	}
	holder := d.std.Load()
	if holder == nil {
		return nil
	}
	return holder.ctx
}

func (d *contextData) setCancel(cancel context.CancelFunc) {
	d.cancelMu.Lock()
	d.cancel = cancel
	d.cancelMu.Unlock()
}

func (d *contextData) cancelContext() {
	if d == nil {
		return
	}
	d.cancelMu.Lock()
	cancel := d.cancel
	d.cancel = nil
	d.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// ordinalMapKey 是 ext.values 中保存多 Context 序号的私有键。
const ordinalMapKey = "\x00engine.ordinals"

// customInvStore 保存自定义/无前缀 Definition 的解析结果（按前缀索引）。
type customInvStore struct {
	mu       sync.Mutex
	byPrefix map[string]*command.Invocation
}

// contextExt 是事件级共享的扩展值容器。
type contextExt struct {
	mu     sync.Mutex
	values map[string]any
	// typed 是类型键扩展存储（#708）；在首次 Ext() 时惰性分配，纯字符串键
	// handler 不承担额外分配。
	typed *Extensions
}

// contextBundle 将事件共享数据与首个 Context 视图放在同一次分配中。
type contextBundle struct {
	data contextData
	ctx  Context
}

// NewContext 创建 handler 上下文。
//
// 每个事件创建一个基础 Context；单次 Process 内每个命中的 matcher 会拿到一份
// 按自己身份准备好的视图（HandlerID/Command/Args/Definition 独立），
// Context.Get/Set 通过共享 contextData 在整条事件内可见。handler 可以安全保留
// 自己的 Context 到事件处理结束之后（异步使用请自行复制可变数据）。
func NewContext(ctx context.Context, ev event.Event, emitter effect.Emitter) *Context {
	if ctx == nil {
		ctx = context.Background()
	}
	b := &contextBundle{data: contextData{
		ev:         ev,
		emitter:    emitter,
		primitives: clock.Normalize(clock.Source{}),
	}}
	b.data.setContext(ctx)
	b.ctx.data = &b.data
	return &b.ctx
}

// Clock 返回注入的时钟（默认真实时钟）。
func (c *Context) Clock() clock.Clock {
	if c == nil || c.data == nil {
		return clock.System{}
	}
	if c.data.primitives.Clock == nil {
		return clock.System{}
	}
	return c.data.primitives.Clock
}

// Random 返回注入的随机源（默认真实随机源）。
func (c *Context) Random() clock.Random {
	if c == nil || c.data == nil {
		return clock.NewRandom()
	}
	if c.data.primitives.Random == nil {
		return clock.NewRandom()
	}
	return c.data.primitives.Random
}

// IDGenerator 返回注入的 ID 生成器（默认真实生成器）。
func (c *Context) IDGenerator() clock.IDGenerator {
	if c == nil || c.data == nil {
		return clock.NewIDGenerator()
	}
	if c.data.primitives.IDGenerator == nil {
		return clock.NewIDGenerator()
	}
	return c.data.primitives.IDGenerator
}

// Now 返回当前时间（来自注入时钟）。
func (c *Context) Now() time.Time { return c.Clock().Now() }

// NewID 使用注入的 ID 生成器生成带前缀 ID。
func (c *Context) NewID(prefix string) string { return c.IDGenerator().NewID(prefix) }

// RandIntN 从注入随机源返回 [0,n) 随机数。
func (c *Context) RandIntN(n int) int { return c.Random().IntN(n) }

// RandFloat64 从注入随机源返回 [0,1) 随机数。
func (c *Context) RandFloat64() float64 { return c.Random().Float64() }

// Context 返回标准 context。
func (c *Context) Context() context.Context {
	if c == nil || c.data == nil {
		return nil
	}
	return c.data.context()
}

// SetStdContext 替换当前 Context 视图使用的标准 context（#708）。
//
// 主要供中间件注入派生 context（例如 OTel trace context 或 handler deadline），
// 调用方应在返回前用 defer 恢复原值：orig := c.Context(); c.SetStdContext(derived);
// defer c.SetStdContext(orig)。nil 会归一化为 context.Background()；并发安全。
func (c *Context) SetStdContext(ctx context.Context) {
	if c == nil || c.data == nil {
		return
	}
	c.data.setContext(ctx)
}

// Event 返回当前事件。
func (c *Context) Event() event.Event {
	if c == nil || c.data == nil {
		return event.Event{}
	}
	return c.data.ev
}

// matcher 返回当前视图对应的 matcher；NewContext 等无 matcher 视图返回 nil。
func (c *Context) matcher() *Matcher {
	if c == nil || c.data == nil || c.idx < 0 || c.idx >= len(c.data.matchers) {
		return nil
	}
	return c.data.matchers[c.idx]
}

// HandlerID 返回引擎注入的稳定 handler 标识。
func (c *Context) HandlerID() string {
	if m := c.matcher(); m != nil {
		return m.id
	}
	return ""
}

// MatcherGroup 返回当前 matcher 所属插件分组（由 Host 注册时设置）。
func (c *Context) MatcherGroup() string {
	if m := c.matcher(); m != nil {
		return m.group
	}
	return ""
}

// invocation 返回当前 matcher 的命令解析结果；非 Definition matcher 返回 nil。
func (c *Context) invocation() *command.Invocation {
	if c == nil || c.data == nil || c.idx < 0 || c.idx >= len(c.data.matchers) {
		return nil
	}
	m := c.data.matchers[c.idx]
	if m == nil || m.def == nil {
		return nil
	}
	if m.prefix == "/" {
		return c.data.slashInv
	}
	store := c.data.customInv
	if store == nil {
		return nil
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.byPrefix == nil {
		return nil
	}
	return store.byPrefix[m.prefix]
}

// Command 返回命中的命令名；非命令 matcher 返回空。
func (c *Context) Command() string {
	inv := c.invocation()
	if inv == nil {
		return ""
	}
	return inv.Name
}

// Args 返回位置参数。
func (c *Context) Args() []string {
	inv := c.invocation()
	if inv == nil {
		return nil
	}
	return append([]string(nil), inv.Args...)
}

// Flag 返回 flag 值。
func (c *Context) Flag(name string) (string, bool) {
	inv := c.invocation()
	if inv == nil {
		return "", false
	}
	return inv.Flag(name)
}

// BoolFlag 返回无值 flag 是否出现。
func (c *Context) BoolFlag(name string) bool {
	inv := c.invocation()
	if inv == nil {
		return false
	}
	return inv.BoolFlag(name)
}

// Invocation 返回完整命令解析结果。
func (c *Context) Invocation() (command.Invocation, bool) {
	inv := c.invocation()
	if inv == nil {
		return command.Invocation{}, false
	}
	return *inv, true
}

// Definition 返回命中的命令定义。
func (c *Context) Definition() (command.Definition, bool) {
	m := c.matcher()
	if m == nil || m.def == nil {
		return command.Definition{}, false
	}
	return *m.def, true
}

// Get 读取扩展值。
func (c *Context) Get(key string) (any, bool) {
	if c == nil || c.data == nil || key == ordinalMapKey {
		return nil, false
	}
	c.data.ext.mu.Lock()
	defer c.data.ext.mu.Unlock()
	v, ok := c.data.ext.values[key]
	return v, ok
}

// Set 写入扩展值。
func (c *Context) Set(key string, value any) {
	if c == nil || c.data == nil || key == ordinalMapKey {
		return
	}
	c.data.ext.mu.Lock()
	defer c.data.ext.mu.Unlock()
	if c.data.ext.values == nil {
		c.data.ext.values = make(map[string]any)
	}
	c.data.ext.values[key] = value
}

// Delete 删除字符串键扩展值；不存在或 nil 上下文时为空操作（#708）。
func (c *Context) Delete(key string) {
	if c == nil || c.data == nil || key == ordinalMapKey {
		return
	}
	c.data.ext.mu.Lock()
	delete(c.data.ext.values, key)
	c.data.ext.mu.Unlock()
}

// All 返回字符串键扩展值的浅拷贝（不含内部序号记录）；nil 上下文返回 nil。
func (c *Context) All() map[string]any {
	if c == nil || c.data == nil {
		return nil
	}
	c.data.ext.mu.Lock()
	defer c.data.ext.mu.Unlock()
	out := make(map[string]any, len(c.data.ext.values))
	for key, value := range c.data.ext.values {
		if key == ordinalMapKey {
			continue
		}
		out[key] = value
	}
	return out
}

// GetAs 按请求类型读取字符串键扩展值；键不存在或类型不匹配返回 (zero, false)。
// nil Context 安全。
func (c *Context) GetAs[T any](key string) (T, bool) {
	var zero T
	v, ok := c.Get(key)
	if !ok {
		return zero, false
	}
	typed, ok := v.(T)
	if !ok {
		return zero, false
	}
	return typed, true
}

// MustGetAs 读取指定类型的扩展值；键不存在或类型不匹配返回零值。nil Context 安全。
func (c *Context) MustGetAs[T any](key string) T {
	typed, _ := c.GetAs[T](key)
	return typed
}

// GetString 读取字符串值；键不存在或类型不匹配返回 "", false。
func (c *Context) GetString(key string) (string, bool) {
	return c.GetAs[string](key)
}

// MustGetString 读取字符串值；键不存在或类型不匹配返回空字符串。
func (c *Context) MustGetString(key string) string {
	return c.MustGetAs[string](key)
}

// GetInt 读取 int 值；键不存在或类型不匹配返回 0, false。
func (c *Context) GetInt(key string) (int, bool) {
	return c.GetAs[int](key)
}

// GetInt64 读取 int64 值；键不存在或类型不匹配返回 0, false。
func (c *Context) GetInt64(key string) (int64, bool) {
	return c.GetAs[int64](key)
}

// GetBool 读取 bool 值；键不存在或类型不匹配返回 false, false。
func (c *Context) GetBool(key string) (bool, bool) {
	return c.GetAs[bool](key)
}

// GetFloat64 读取 float64 值；键不存在或类型不匹配返回 0, false。
func (c *Context) GetFloat64(key string) (float64, bool) {
	return c.GetAs[float64](key)
}

// Ext 返回类型键扩展存储（#708）；未使用前不分配，nil 上下文返回 nil。
// 与字符串键 Get/Set 完全隔离；返回的容器在事件内共享，Clone 后副本独立。
func (c *Context) Ext() *Extensions {
	if c == nil || c.data == nil {
		return nil
	}
	c.data.ext.mu.Lock()
	if c.data.ext.typed == nil {
		c.data.ext.typed = newExtensions()
	}
	ext := c.data.ext.typed
	c.data.ext.mu.Unlock()
	return ext
}

// Clone 创建可脱离原事件生命周期使用的 Context 副本（#708）。
//
// 副本保留事件、emitter、交互服务、注入原语、当前 matcher 身份（HandlerID/
// Command/Args/Definition）以及字符串键与类型键扩展的快照；扩展写入互不影响
// （字符串和类型扩展 map 复制，值本身浅共享）。标准 context 保留原 deadline
// 但与原始取消链路隔离，并通过独立 cancel 支持 Cancel；原 std context 被取消
// 不会取消副本，副本 Cancel 也不影响原语境。
//
// emitter/outbox 约定不变：Clone 不会把 emit 变成同步发送，也不承诺 exactly-once；
// 副本与原始 Context 共享事件与 HandlerID，重复 emit 仍按 effect DedupKey 去重、
// 重试/故障窗口保持 at-least-once。nil 上下文返回 nil。
func (c *Context) Clone() *Context {
	if c == nil || c.data == nil {
		return nil
	}
	src := c.data
	base := src.context()
	if base == nil {
		base = context.Background()
	}
	// WithoutCancel 保留 values（含 OTel span），但会移除 deadline/cancel；
	// 用原 deadline 重新派生，保持“保留 deadline、独立取消”的契约。
	detached := context.WithoutCancel(base)
	var std context.Context
	var cancel context.CancelFunc
	if deadline, ok := base.Deadline(); ok {
		std, cancel = context.WithDeadline(detached, deadline)
	} else {
		std, cancel = context.WithCancel(detached)
	}
	dst := &contextData{
		ev:           src.ev,
		emitter:      src.emitter,
		interactions: src.interactions,
		primitives:   src.primitives,
		slashInv:     src.slashInv,
	}
	dst.setContext(std)
	dst.setCancel(cancel)
	if len(src.matchers) > 0 {
		dst.matchers = append([]*Matcher(nil), src.matchers...)
	}
	if src.customInv != nil {
		src.customInv.mu.Lock()
		if src.customInv.byPrefix != nil {
			dst.customInv = &customInvStore{byPrefix: make(map[string]*command.Invocation, len(src.customInv.byPrefix))}
			maps.Copy(dst.customInv.byPrefix, src.customInv.byPrefix)
		}
		src.customInv.mu.Unlock()
	}
	src.ext.mu.Lock()
	if src.ext.values != nil {
		dst.ext.values = make(map[string]any, len(src.ext.values))
		for key, value := range src.ext.values {
			if key == ordinalMapKey {
				continue
			}
			dst.ext.values[key] = value
		}
	}
	typed := src.ext.typed
	src.ext.mu.Unlock()
	if typed != nil {
		dst.ext.typed = typed.clone()
	}
	return &Context{data: dst, idx: c.idx}
}

// Cancel 取消 Clone 创建的独立标准 context；对普通 Context 为空操作，可并发/重复调用。
func (c *Context) Cancel() {
	if c == nil || c.data == nil {
		return
	}
	c.data.cancelContext()
}

// Reply 发送一条文本/段消息。
func (c *Context) Reply(segments ...event.Segment) error {
	return c.Emit(effect.ActionSend, effect.Message{Segments: segments})
}

// Emit 产出效果；effect 的 DedupKey 由事件 + handlerID + ordinal 稳定生成。
func (c *Context) Emit(action effect.Action, msg effect.Message) error {
	return c.EmitTo(c.eventData().ev.Chat, action, msg)
}

// EmitTo 向指定会话产出效果（广播/跨会话通知）。
func (c *Context) EmitTo(chat event.Chat, action effect.Action, msg effect.Message) error {
	return c.EmitToTarget(chat, "", action, msg)
}

// EmitToTarget 向指定会话产出带目标用户的效果（禁言/踢人）。
func (c *Context) EmitToTarget(chat event.Chat, target string, action effect.Action, msg effect.Message) error {
	ordinal := c.nextOrdinal()
	ev := c.eventData().ev
	return c.emit(chat, target, action, msg,
		effect.MakeDedupKey(ev.DedupKey, c.HandlerID(), ordinal), ordinal)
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
	return c.StreamTo(c.eventData().ev.Chat, id, seq, final, text)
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
	ev := c.eventData().ev
	msg := effect.Message{
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
		Stream:   &effect.StreamSpec{ID: id, Seq: seq, Final: final},
	}
	return c.emit(chat, "", effect.ActionSend, msg,
		effect.MakeStreamDedupKey(ev.DedupKey, c.HandlerID(), id, seq), ordinal)
}

// nextOrdinal 返回当前效果的序号并推进。
func (c *Context) nextOrdinal() int {
	data := c.eventData()
	data.ext.mu.Lock()
	defer data.ext.mu.Unlock()
	if data.ordCtx == c {
		ordinal := data.ordVal
		data.ordVal++
		return ordinal
	}
	if data.ordCtx == nil {
		data.ordCtx = c
		data.ordVal = 1
		return 0
	}
	var ordinals map[*Context]int
	if v, ok := data.ext.values[ordinalMapKey]; ok {
		ordinals, _ = v.(map[*Context]int)
	}
	if ordinals == nil {
		if data.ext.values == nil {
			data.ext.values = make(map[string]any, 1)
		}
		ordinals = make(map[*Context]int, 2)
		data.ext.values[ordinalMapKey] = ordinals
	}
	ordinal := ordinals[c]
	ordinals[c] = ordinal + 1
	return ordinal
}

// resetOrdinal 在两轮候选复用同一 scratch Context 前清空它的序号。
func (data *contextData) resetOrdinal(c *Context) {
	data.ext.mu.Lock()
	if data.ordCtx == c {
		data.ordVal = 0
	}
	if data.ext.values != nil {
		if ordinals, ok := data.ext.values[ordinalMapKey].(map[*Context]int); ok {
			delete(ordinals, c)
			if len(ordinals) == 0 {
				delete(data.ext.values, ordinalMapKey)
			}
		}
	}
	data.ext.mu.Unlock()
}

// eventData 返回共享事件数据；nil 安全。
func (c *Context) eventData() *contextData {
	if c == nil || c.data == nil {
		return &contextData{}
	}
	return c.data
}

// emit 构造并提交效果；dedupKey 已经包含幂等语义。
func (c *Context) emit(chat event.Chat, target string, action effect.Action, msg effect.Message, dedupKey string, ordinal int) error {
	data := c.eventData()
	if data.emitter == nil {
		return errors.New("engine: emitter is nil")
	}
	ev := data.ev
	eff := effect.Effect{
		ID:       buildEffectID(ev.ID, c.HandlerID(), ordinal),
		DedupKey: dedupKey,
		Seq:      ev.Seq,
		ShardKey: effect.MakeShardKey(ev.AccountRef(), chat.ID),
		ReplyTo:  ev.DedupKey,
		Target:   target,
		Action:   action,
		Chat:     chat,
		Message:  msg,
	}
	return data.emitter.Emit(data.context(), eff)
}

// buildEffectID 在栈上拼出 eventID/handlerID/ordinal，避免多次字符串拼接。
func buildEffectID(eventID, handlerID string, ordinal int) string {
	var stack [128]byte
	buf := stack[:0]
	buf = append(buf, eventID...)
	buf = append(buf, '/')
	buf = append(buf, handlerID...)
	buf = append(buf, '/')
	buf = strconv.AppendInt(buf, int64(ordinal), 10)
	if len(buf) > len(stack) {
		heap := make([]byte, len(buf))
		copy(heap, buf)
		buf = heap
	}
	return string(buf)
}

// reset 把当前视图指向候选列表中的第 idx 个 matcher。
func (c *Context) reset(data *contextData, idx int) {
	c.data = data
	c.idx = idx
}

// bindCustomInvocation 登记非默认前缀 Definition 的解析结果，供对应 handler
// 视图读取；默认前缀 "/" 的解析结果在分发前由 cache 一次性写入。
func bindCustomInvocation(data *contextData, m *Matcher, inv *command.Invocation) {
	if inv == nil || m == nil || m.def == nil || m.prefix == "/" {
		return
	}
	if data.customInv == nil {
		data.customInv = &customInvStore{byPrefix: make(map[string]*command.Invocation, 1)}
	}
	store := data.customInv
	store.mu.Lock()
	if store.byPrefix == nil {
		store.byPrefix = make(map[string]*command.Invocation, 1)
	}
	store.byPrefix[m.prefix] = inv
	store.mu.Unlock()
}
