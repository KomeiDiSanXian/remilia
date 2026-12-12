package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/observability"
)

// ErrGroupNameEmpty 表示传入的 matcher 分组名为空。
var ErrGroupNameEmpty = errors.New("engine: group name is empty")

// HandlerError 是单个 matcher/handler 的错误。
type HandlerError struct {
	MatcherID string
	EventID   string
	Err       error
	Stack     []byte
}

func (e *HandlerError) Error() string {
	if e.Stack != nil {
		return fmt.Sprintf("engine: matcher %s event %s: %v\n%s", e.MatcherID, e.EventID, e.Err, e.Stack)
	}
	return fmt.Sprintf("engine: matcher %s event %s: %v", e.MatcherID, e.EventID, e.Err)
}

func (e *HandlerError) Unwrap() error { return e.Err }

// Authorizer 判断事件发送者是否具备所需权限（满足任一）。
//
// engine 本身不实现权限模型；插件通过 Engine.SetAuthorizer 注入。
// 未注入 authorizer 时，带权限要求的 matcher 一律拒绝执行。
type Authorizer interface {
	Authorize(ctx context.Context, ev event.Event, permissions ...string) bool
}

type engineState struct {
	matchers    []*Matcher
	middlewares []Middleware
	authorizer  Authorizer
	errs        []error

	// disabled 是已停用的 matcher 分组快照；reindex 会过滤这些分组，
	// 因此禁用状态在热路径上是零成本（仅切换时分重建索引）。
	disabled map[string]struct{}
	// temps 保存 one-shot/TTL matcher，用于每条事件扫描过期项；
	// 没有临时 matcher 时为空，热路径不会产生额外开销。
	temps []*Matcher
	// clock 是 TTL 判定使用的时钟，默认 time.Now（测试可注入）。
	clock func() time.Time

	// generic 保存无法按命令词索引的 matcher（正则/前缀/规则/自定义前缀定义），
	// commands 按 kind + 命令名索引精确命令 matcher。两者都按 priority/order
	// 有序；candidates 按 kind/命令懒合并，避免每条事件重复归并。
	indexOnce  sync.Once
	generic    []*Matcher
	commands   map[event.Kind]map[string][]*Matcher
	candidates sync.Map // candidateKey -> []*Matcher
}

type candidateKey struct {
	kind    event.Kind
	command string
}

func newEngineState(matchers []*Matcher, middlewares []Middleware, authorizer Authorizer, errs []error) *engineState {
	return &engineState{
		matchers:    matchers,
		middlewares: middlewares,
		authorizer:  authorizer,
		errs:        errs,
		clock:       time.Now,
	}
}

// fork 复制配置字段并重建索引状态；索引/候选缓存会按需重新构建。
func (s *engineState) fork() *engineState {
	return &engineState{
		matchers:    s.matchers,
		middlewares: s.middlewares,
		authorizer:  s.authorizer,
		errs:        s.errs,
		disabled:    s.disabled,
		temps:       s.temps,
		clock:       s.clock,
	}
}

// now 返回当前时间；零值状态回退到 time.Now。
func (s *engineState) now() time.Time {
	if s.clock == nil {
		return time.Now()
	}
	return s.clock()
}

// ensureIndex 在首次路由前构建命令/普通 matcher 索引。
// 注册阶段只维护有序 matchers，避免每注册一条命令就全量重建索引（O(N²)）。
func (s *engineState) ensureIndex() {
	s.indexOnce.Do(s.reindex)
}

func (s *engineState) reindex() {
	ordered := append([]*Matcher(nil), s.matchers...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].priority == ordered[j].priority {
			return ordered[i].order < ordered[j].order
		}
		return ordered[i].priority < ordered[j].priority
	})
	s.generic = make([]*Matcher, 0, len(ordered))
	s.commands = make(map[event.Kind]map[string][]*Matcher)
	addCommand := func(kind event.Kind, name string, m *Matcher) {
		byName := s.commands[kind]
		if byName == nil {
			byName = make(map[string][]*Matcher)
			s.commands[kind] = byName
		}
		byName[name] = append(byName[name], m)
	}
	for _, m := range ordered {
		if m.handler == nil || m.removed.Load() {
			continue
		}
		// 停用分组整体跳过索引：命令、正则、关键字与事件 matcher 一律不再匹配，
		// 重新启用时由新 state 重建索引恢复，不需要重新注册。
		if _, off := s.disabled[m.group]; off {
			continue
		}
		switch {
		case m.def != nil && m.prefix == "/":
			for _, name := range m.names {
				addCommand(m.kind, name, m)
			}
		case m.def == nil && m.command != "":
			addCommand(m.kind, m.command, m)
		default:
			s.generic = append(s.generic, m)
		}
	}
}

// genericCandidates 返回某个 kind 的普通 matcher 列表（按 priority/order）。
// 未知命令也走这里，避免为任意输入缓存候选列表。
func (s *engineState) genericCandidates(kind event.Kind) []*Matcher {
	s.ensureIndex()
	key := candidateKey{kind: kind}
	if cached, ok := s.candidates.Load(key); ok {
		return cached.([]*Matcher)
	}
	list := make([]*Matcher, 0, len(s.generic))
	for _, m := range s.generic {
		if m.kind == "" || m.kind == kind {
			list = append(list, m)
		}
	}
	s.candidates.Store(key, list)
	return list
}

// candidateList 返回 kind + 命令词对应的候选 matcher，按 priority/order 排序。
// 只有已注册命令才会生成独立缓存，未知命令共享 genericCandidates。
func (s *engineState) candidateList(kind event.Kind, command string) []*Matcher {
	s.ensureIndex()
	if command == "" {
		return s.genericCandidates(kind)
	}
	specific := s.commands[kind][command]
	allKinds := s.commands[""][command]
	if len(specific) == 0 && len(allKinds) == 0 {
		return s.genericCandidates(kind)
	}
	key := candidateKey{kind: kind, command: command}
	if cached, ok := s.candidates.Load(key); ok {
		return cached.([]*Matcher)
	}
	generic := s.genericCandidates(kind)
	list := make([]*Matcher, 0, len(generic)+len(specific)+len(allKinds))
	list = append(list, generic...)
	list = append(list, specific...)
	if kind != "" {
		list = append(list, allKinds...)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].priority == list[j].priority {
			return list[i].order < list[j].order
		}
		return list[i].priority < list[j].priority
	})
	s.candidates.Store(key, list)
	return list
}

type matcherChain struct {
	state   *engineState
	gen     uint64
	handler Handler
}

// Engine 是一个纯同步的 matcher 路由/执行器。
type Engine struct {
	state     atomic.Value // *engineState
	write     sync.Mutex
	group     string // 当前插件注册分组（Host 在 Setup 期间设置）
	nextOrder int
}

// New 创建引擎。
func New() *Engine {
	e := &Engine{}
	e.state.Store(newEngineState(nil, nil, nil, nil))
	return e
}

// On 创建 matcher；`.Handle` 才会注册。
func (e *Engine) On(kind event.Kind, rules ...Rule) *Matcher {
	return &Matcher{engine: e, kind: kind, rules: rules}
}

// OnCommand 创建命令 matcher。
func (e *Engine) OnCommand(kind event.Kind, command string, rules ...Rule) *Matcher {
	return &Matcher{engine: e, kind: kind, command: command, rules: rules}
}

// OnDefinition 创建带命令定义的 matcher（名称/别名/前缀/权限）。
func (e *Engine) OnDefinition(kind event.Kind, def command.Definition, rules ...Rule) *Matcher {
	return (&Matcher{engine: e, kind: kind, rules: rules}).Definition(def)
}

// OnText 创建精确文本 matcher（不做命令前缀解析）。
func (e *Engine) OnText(kind event.Kind, text string, rules ...Rule) *Matcher {
	return &Matcher{engine: e, kind: kind, exact: text, rules: rules}
}

// OnPrefix 创建文本前缀 matcher。
func (e *Engine) OnPrefix(kind event.Kind, prefix string, rules ...Rule) *Matcher {
	return &Matcher{engine: e, kind: kind, prefixText: prefix, rules: rules}
}

// OnRegex 创建正则 matcher；表达式非法时错误由 Engine.Validate 返回。
func (e *Engine) OnRegex(kind event.Kind, expr string, rules ...Rule) *Matcher {
	m := &Matcher{engine: e, kind: kind, rules: rules}
	re, err := regexp.Compile(expr)
	if err != nil {
		m.err = fmt.Errorf("engine: invalid regex %q: %w", expr, err)
		return m
	}
	m.regex = re
	return m
}

// Use 追加全局中间件。
func (e *Engine) Use(mw ...Middleware) *Engine {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	next := cur.fork()
	next.middlewares = append(append([]Middleware(nil), cur.middlewares...), mw...)
	e.state.Store(next)
	return e
}

// SetAuthorizer 注入权限判定器。
func (e *Engine) SetAuthorizer(a Authorizer) *Engine {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	next := cur.fork()
	next.authorizer = a
	e.state.Store(next)
	return e
}

// Validate 返回注册阶段记录的定义错误。
func (e *Engine) Validate() error {
	cur := e.state.Load().(*engineState)
	return errors.Join(cur.errs...)
}

// SetRegistrationGroup 设置后续 matcher 的默认分组（由插件 Host 在 Setup 期间调用）。
func (e *Engine) SetRegistrationGroup(group string) {
	e.write.Lock()
	e.group = group
	e.write.Unlock()
}

// RemoveGroup 移除某个分组注册的所有 matcher（含 one-shot/TTL matcher）。
func (e *Engine) RemoveGroup(group string) int {
	if group == "" {
		return 0
	}
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	kept := make([]*Matcher, 0, len(cur.matchers))
	removed := 0
	for _, m := range cur.matchers {
		if m.group == group {
			m.removed.Store(true)
			removed++
			continue
		}
		kept = append(kept, m)
	}
	keptTemps := make([]*Matcher, 0, len(cur.temps))
	for _, m := range cur.temps {
		if m.group == group {
			m.removed.Store(true)
			continue
		}
		keptTemps = append(keptTemps, m)
	}
	if removed > 0 {
		next := cur.fork()
		next.matchers = kept
		next.temps = keptTemps
		e.state.Store(next)
	}
	return removed
}

// DisableGroup 停用某个分组的所有 matcher（命令、关键字、事件 matcher 一并停用）。
//
// 与 RemoveGroup 不同，停用只影响路由：matcher 仍保留在引擎里，调用
// EnableGroup 即可恢复，无需重新注册。停用期间新注册到该分组的 matcher
// 同样不会匹配。Block 语义不受影响：被停用的 matcher 不参与匹配，也不会
// 阻断后续 matcher。
//
// 空分组名返回 ErrGroupNameEmpty；未知分组视为成功（便于插件加载前先停用）。
func (e *Engine) DisableGroup(group string) error {
	return e.setGroupDisabled(group, true)
}

// EnableGroup 恢复某个分组的 matcher。
func (e *Engine) EnableGroup(group string) error {
	return e.setGroupDisabled(group, false)
}

// GroupDisabled 报告分组当前是否已停用。
func (e *Engine) GroupDisabled(group string) bool {
	if group == "" {
		return false
	}
	_, off := e.state.Load().(*engineState).disabled[group]
	return off
}

func (e *Engine) setGroupDisabled(group string, disabled bool) error {
	if group == "" {
		return ErrGroupNameEmpty
	}
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	_, already := cur.disabled[group]
	if already == disabled {
		return nil
	}
	next := cur.fork()
	if disabled {
		groups := make(map[string]struct{}, len(cur.disabled)+1)
		for name := range cur.disabled {
			groups[name] = struct{}{}
		}
		groups[group] = struct{}{}
		next.disabled = groups
	} else {
		groups := make(map[string]struct{}, len(cur.disabled))
		for name := range cur.disabled {
			if name != group {
				groups[name] = struct{}{}
			}
		}
		next.disabled = groups
	}
	e.state.Store(next)
	return nil
}

func (e *Engine) register(m *Matcher) {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	next := cur.fork()
	if m.err != nil {
		next.errs = append(append([]error(nil), cur.errs...), m.err)
		e.state.Store(next)
		return
	}
	if m.group == "" {
		m.group = e.group
	}
	// 注册阶段保持追加写：排序与索引在首次路由时由 ensureIndex 一次性完成。
	// 旧 state 的切片长度更小，追加只会写到旧 len 之后，不会修改旧元素。
	m.ensureID(len(cur.matchers))
	m.indexed = (m.def != nil && m.prefix == "/") || (m.def == nil && m.command != "")
	m.order = e.nextOrder
	e.nextOrder++
	if m.ttl > 0 {
		start := cur.now()
		m.startedAt.Store(start.UnixNano())
		m.expiresAt.Store(start.Add(m.ttl).UnixNano())
	}
	next.matchers = append(cur.matchers, m)
	if m.isTemp() {
		next.temps = append(cur.temps, m)
	}
	e.state.Store(next)
}

// setClock 注入 TTL 判定时钟；需在注册 one-shot/TTL matcher 之前调用。
func (e *Engine) setClock(now func() time.Time) *Engine {
	if now == nil {
		return e
	}
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	next := cur.fork()
	next.clock = now
	e.state.Store(next)
	return e
}

// detach 从引擎状态中移除 matcher，使后续事件不再命中。
//
// 通过 removed 做幂等保护：one-shot 命中、TTL 过期、RemoveGroup 可能并发
// 触发同一次移除，只有第一个调用者会做 COW 重建。新 state 的索引和候选
// 缓存都是空的，不会残留指向该 matcher 的索引/缓存，因此可以从 GC 回收。
func (e *Engine) detach(m *Matcher) {
	if m == nil || !m.removed.CompareAndSwap(false, true) {
		return
	}
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	idx := -1
	for i, candidate := range cur.matchers {
		if candidate == m {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	kept := make([]*Matcher, 0, len(cur.matchers)-1)
	kept = append(kept, cur.matchers[:idx]...)
	kept = append(kept, cur.matchers[idx+1:]...)
	keptTemps := make([]*Matcher, 0, len(cur.temps))
	for _, candidate := range cur.temps {
		if candidate != m {
			keptTemps = append(keptTemps, candidate)
		}
	}
	next := cur.fork()
	next.matchers = kept
	next.temps = keptTemps
	e.state.Store(next)
}

// pruneExpired 移除所有已过期的 TTL matcher，并返回当前最新的 state。
// 仅当存在临时 matcher 时才会执行扫描，普通注册不受影响。
func (e *Engine) pruneExpired(state *engineState) *engineState {
	if len(state.temps) == 0 {
		return state
	}
	now := state.now()
	var expired []*Matcher
	for _, m := range state.temps {
		if m.expired(now) {
			expired = append(expired, m)
		}
	}
	for _, m := range expired {
		e.detach(m)
	}
	if len(expired) > 0 {
		return e.state.Load().(*engineState)
	}
	return state
}

// Process 同步执行所有命中的 matcher；Block 的 matcher 执行后停止后续匹配。
//
// 修复 #226：每个命中的 matcher 都拿到一份按自己身份准备过的 Context 副本
// （HandlerID/Command/Args/Definition 独立，ext 通过共享指针保持事件级可见），
// 规则也在这份副本上执行，不再看到上一个 matcher 的视图。
func (e *Engine) Process(ctx context.Context, ev event.Event) (err error) {
	state := e.state.Load().(*engineState)
	if len(state.matchers) == 0 {
		return nil
	}
	// engine.process 是事件分发阶段的 span；emitter/插件沿用同一个 ctx，
	// 因此 effect.emit 与 outbox.send 能继续挂在这条 trace 下。
	ctx, span := observability.StartEventOp(ctx, "engine.process", ev)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "handler error")
		}
		span.End()
	}()
	// 有临时 matcher 时才做一次过期扫描；没有时 pruneExpired 直接返回原 state。
	state = e.pruneExpired(state)
	if len(state.matchers) == 0 {
		return nil
	}
	base := NewContext(ctx, ev, emitterFromContext(ctx))
	cache := acquireMatchCache(ev)
	defer releaseMatchCache(cache)
	candidates := state.candidateList(ev.Kind, cache.indexCommand)
	var errs []error
	for _, m := range candidates {
		if m.isTemp() && m.expired(state.now()) {
			e.detach(m)
			continue
		}
		inv, ok := m.match(base, cache)
		if !ok {
			continue
		}
		c := base.forHandler(m.id, m.group, inv, m.def)
		if !m.matchRules(c) {
			continue
		}
		if len(m.perms) > 0 {
			authorized := state.authorizer != nil && state.authorizer.Authorize(ctx, ev, m.perms...)
			if !authorized {
				if m.denied != nil && m.claim() {
					if err := invoke(c, m.denied); err != nil {
						errs = append(errs, handlerError(m, ev, err))
					}
					if m.once {
						e.detach(m)
					}
				}
				continue
			}
		}
		// one-shot matcher 在并发 Process 下由 claim 保证只有一个执行者。
		if !m.claim() {
			continue
		}
		handler := m.handler
		if m.hasMiddleware() || len(state.middlewares) > 0 {
			handler = m.chainFor(state)
		}
		if err := invoke(c, handler); err != nil {
			errs = append(errs, handlerError(m, ev, err))
		}
		if m.once {
			e.detach(m)
		}
		if m.block {
			break
		}
	}
	return errors.Join(errs...)
}

func handlerError(m *Matcher, ev event.Event, err error) error {
	var he *HandlerError
	if errors.As(err, &he) {
		return err
	}
	return &HandlerError{
		MatcherID: m.id,
		EventID:   ev.ID,
		Err:       err,
	}
}

func compose(h Handler, mws []Middleware) Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

func invoke(c *Context, h Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &HandlerError{
				MatcherID: c.handlerID,
				EventID:   c.ev.ID,
				Err:       fmt.Errorf("panic: %v", r),
				Stack:     debug.Stack(),
			}
		}
	}()
	return h(c)
}

type emitterKey struct{}

// CommandInfo 是 Engine 暴露的命令元数据，供 /help 与 admin 使用。
type CommandInfo struct {
	Name        string               `json:"name"`
	Aliases     []string             `json:"aliases,omitempty"`
	Prefix      string               `json:"prefix,omitempty"`
	Usage       string               `json:"usage,omitempty"`
	Summary     string               `json:"summary,omitempty"`
	Description string               `json:"description,omitempty"`
	Category    string               `json:"category,omitempty"`
	Permissions []string             `json:"permissions,omitempty"`
	Hidden      bool                 `json:"hidden,omitempty"`
	Subcommands []command.Subcommand `json:"subcommands,omitempty"`
	Arguments   []command.Argument   `json:"arguments,omitempty"`
	Examples    []string             `json:"examples,omitempty"`
	MatcherID   string               `json:"matcher_id"`
}

// Commands 返回已注册命令的元数据快照（按 category/name 排序）。
//
// 已停用分组的命令与已过期但尚未被路由回收到 TTL matcher 不会出现在
// 结果里，/help 因此不会展示当前不可用的命令。
func (e *Engine) Commands() []CommandInfo {
	state := e.state.Load().(*engineState)
	out := make([]CommandInfo, 0, len(state.matchers))
	for _, m := range state.matchers {
		if m.handler == nil {
			continue
		}
		if _, off := state.disabled[m.group]; off {
			continue
		}
		if m.isTemp() && m.expired(state.now()) {
			continue
		}
		switch {
		case m.def != nil:
			out = append(out, CommandInfo{
				Name:        m.def.Name,
				Aliases:     append([]string(nil), m.def.Aliases...),
				Prefix:      m.prefix,
				Usage:       m.def.Usage,
				Summary:     m.def.Summary,
				Description: m.def.Description,
				Category:    m.def.Category,
				Permissions: append([]string(nil), m.def.Permissions...),
				Hidden:      m.def.Hidden,
				Subcommands: append([]command.Subcommand(nil), m.def.Subcommands...),
				Arguments:   cloneArguments(m.def.Arguments),
				Examples:    append([]string(nil), m.def.Examples...),
				MatcherID:   m.id,
			})
		case m.command != "":
			out = append(out, CommandInfo{
				Name:        m.command,
				Prefix:      "/",
				Usage:       "/" + m.command,
				Permissions: append([]string(nil), m.perms...),
				MatcherID:   m.id,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Category == out[j].Category {
			return out[i].Name < out[j].Name
		}
		return out[i].Category < out[j].Category
	})
	return out
}

// cloneArguments 深拷贝参数元数据，避免 CommandInfo 调用方修改 Choices
// 或 Min/Max 时反向影响命令定义。
func cloneArguments(in []command.Argument) []command.Argument {
	if len(in) == 0 {
		return nil
	}
	out := make([]command.Argument, len(in))
	copy(out, in)
	for i := range out {
		if len(out[i].Choices) > 0 {
			out[i].Choices = append([]string(nil), out[i].Choices...)
		}
		if out[i].Min != nil {
			v := *out[i].Min
			out[i].Min = &v
		}
		if out[i].Max != nil {
			v := *out[i].Max
			out[i].Max = &v
		}
	}
	return out
}

// WithEmitter 把 effect.Emitter 注入 context，供 Engine.Process 使用。
func WithEmitter(ctx context.Context, emitter effect.Emitter) context.Context {
	return context.WithValue(ctx, emitterKey{}, emitter)
}

func emitterFromContext(ctx context.Context) effect.Emitter {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(emitterKey{}).(effect.Emitter)
	return v
}
