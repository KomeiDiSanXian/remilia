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

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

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

	// generic 保存无法按命令词索引的 matcher（正则/前缀/规则/自定义前缀定义），
	// commands 按 kind + 命令名索引精确命令 matcher。两者都按 priority/order
	// 有序，Process 时做一次无分配归并。
	generic  []*Matcher
	commands map[string][]*Matcher
}

func commandIndexKey(kind event.Kind, name string) string {
	return string(kind) + "\x00" + name
}

func newEngineState(matchers []*Matcher, middlewares []Middleware, authorizer Authorizer, errs []error) *engineState {
	st := &engineState{
		matchers:    matchers,
		middlewares: middlewares,
		authorizer:  authorizer,
		errs:        errs,
	}
	st.reindex()
	return st
}

func (s *engineState) reindex() {
	s.generic = make([]*Matcher, 0, len(s.matchers))
	s.commands = make(map[string][]*Matcher, len(s.matchers))
	for _, m := range s.matchers {
		if m.handler == nil {
			continue
		}
		switch {
		case m.def != nil && m.prefix == "/":
			for _, name := range m.names {
				key := commandIndexKey(m.kind, name)
				s.commands[key] = append(s.commands[key], m)
			}
		case m.def == nil && m.command != "":
			key := commandIndexKey(m.kind, m.command)
			s.commands[key] = append(s.commands[key], m)
		default:
			s.generic = append(s.generic, m)
		}
	}
}

type matcherChain struct {
	state   *engineState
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
	next := newEngineState(
		cur.matchers,
		append(append([]Middleware(nil), cur.middlewares...), mw...),
		cur.authorizer,
		cur.errs,
	)
	e.state.Store(next)
	return e
}

// SetAuthorizer 注入权限判定器。
func (e *Engine) SetAuthorizer(a Authorizer) *Engine {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	e.state.Store(newEngineState(cur.matchers, cur.middlewares, a, cur.errs))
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

// RemoveGroup 移除某个分组注册的所有 matcher。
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
			removed++
			continue
		}
		kept = append(kept, m)
	}
	if removed > 0 {
		e.state.Store(newEngineState(kept, cur.middlewares, cur.authorizer, cur.errs))
	}
	return removed
}

func (e *Engine) register(m *Matcher) {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	if m.err != nil {
		errs := append(append([]error(nil), cur.errs...), m.err)
		e.state.Store(newEngineState(cur.matchers, cur.middlewares, cur.authorizer, errs))
		return
	}
	if m.group == "" {
		m.group = e.group
	}
	matchers := append([]*Matcher(nil), cur.matchers...)
	m.ensureID(len(matchers))
	m.order = e.nextOrder
	e.nextOrder++
	matchers = append(matchers, m)
	sort.Slice(matchers, func(i, j int) bool {
		if matchers[i].priority == matchers[j].priority {
			return matchers[i].order < matchers[j].order
		}
		return matchers[i].priority < matchers[j].priority
	})
	e.state.Store(newEngineState(matchers, cur.middlewares, cur.authorizer, cur.errs))
}

// Process 同步执行所有命中的 matcher；Block 的 matcher 执行后停止后续匹配。
func (e *Engine) Process(ctx context.Context, ev event.Event) error {
	state := e.state.Load().(*engineState)
	base := NewContext(ctx, ev, emitterFromContext(ctx))
	cache := newMatchCache(ev)
	var it matcherIter
	it.init(state, ev.Kind, cache.command)
	var errs []error
	for m := it.next(); m != nil; m = it.next() {
		inv, ok := m.match(base, cache)
		if !ok {
			continue
		}
		if len(m.perms) > 0 {
			authorized := state.authorizer != nil && state.authorizer.Authorize(ctx, ev, m.perms...)
			if !authorized {
				if m.denied != nil {
					base.prepare(m.id, m.group, inv, m.def)
					if err := invoke(base, m.denied); err != nil {
						errs = append(errs, handlerError(m, ev, err))
					}
				}
				continue
			}
		}
		base.prepare(m.id, m.group, inv, m.def)
		if err := invoke(base, m.chainFor(state)); err != nil {
			errs = append(errs, handlerError(m, ev, err))
		}
		if m.block {
			break
		}
	}
	return errors.Join(errs...)
}

// matcherIter 归并 generic、当前 kind 的命令候选与全 kind 命令候选。
// 三个列表都按 priority/order 有序，归并过程不分配。
type matcherIter struct {
	lists [3][]*Matcher
	idx   [3]int
	n     int
	kind  event.Kind
}

func (it *matcherIter) init(state *engineState, kind event.Kind, command string) {
	it.kind = kind
	if len(state.generic) > 0 {
		it.lists[it.n] = state.generic
		it.n++
	}
	if command != "" {
		if list := state.commands[commandIndexKey(kind, command)]; len(list) > 0 {
			it.lists[it.n] = list
			it.n++
		}
		if kind != "" {
			if list := state.commands[commandIndexKey("", command)]; len(list) > 0 {
				it.lists[it.n] = list
				it.n++
			}
		}
	}
}

func (it *matcherIter) next() *Matcher {
	if it.n == 0 {
		return nil
	}
	if it.n == 1 {
		// 非命令事件只有 generic 一路，直接线性推进。
		list := it.lists[0]
		for it.idx[0] < len(list) {
			m := list[it.idx[0]]
			it.idx[0]++
			if m.kind == "" || m.kind == it.kind {
				return m
			}
		}
		return nil
	}
	return it.nextMerge()
}

func (it *matcherIter) nextMerge() *Matcher {
	best := -1
	var bestMatcher *Matcher
	for i := 0; i < it.n; i++ {
		list := it.lists[i]
		j := it.idx[i]
		if i == 0 {
			for j < len(list) {
				m := list[j]
				if m.kind != "" && m.kind != it.kind {
					j++
					continue
				}
				break
			}
			it.idx[i] = j
		}
		if j >= len(list) {
			continue
		}
		m := list[j]
		if best < 0 || m.priority < bestMatcher.priority ||
			(m.priority == bestMatcher.priority && m.order < bestMatcher.order) {
			best = i
			bestMatcher = m
		}
	}
	if best < 0 {
		return nil
	}
	it.idx[best]++
	return bestMatcher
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
	MatcherID   string               `json:"matcher_id"`
}

// Commands 返回已注册命令的元数据快照（按 category/name 排序）。
func (e *Engine) Commands() []CommandInfo {
	state := e.state.Load().(*engineState)
	out := make([]CommandInfo, 0, len(state.matchers))
	for _, m := range state.matchers {
		if m.handler == nil {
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
