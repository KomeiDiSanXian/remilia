package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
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

// namedMiddleware 是带名字的全局中间件。
//
// #281：pluginctrl 重载时会重新注册同一中间件，若只追加就会留下闭包旧
// off 表的实例并叠加抑制逻辑；具名注册允许原位替换。
type namedMiddleware struct {
	name string
	fn   Middleware
}

type engineState struct {
	matchers    []*Matcher
	middlewares []namedMiddleware
	authorizer  Authorizer
	errs        []error
	// globalBlock 为 true 时一次事件最多执行首个命中的 matcher（含拒绝路径），
	// 等价于给每个 matcher 临时加上 Block 语义；运行期可通过 SetGlobalBlock 切换。
	globalBlock bool
	// interactions 是插件注册的交互回调服务（#235）。
	interactions InteractionService

	// disabled 是已停用的 matcher 分组快照；reindex 会过滤这些分组，
	// 因此禁用状态在热路径上是零成本（仅切换时分重建索引）。
	disabled map[string]struct{}
	// temps 保存 one-shot/TTL matcher，用于每条事件扫描过期项；
	// 没有临时 matcher 时为空，热路径不会产生额外开销。
	temps []*Matcher
	// clock 是 TTL 判定使用的时钟，默认 time.Now（测试可注入）。
	clock func() time.Time
	// primitives 是可注入的时间/随机/ID 原语，默认真实实现；SetClock 会同步 Clock。
	primitives clock.Source

	// generic 保存无法按命令词索引的 matcher（正则/前缀/规则/自定义前缀定义），
	// defCommands 按 kind + 命令名索引默认前缀 "/" 的 Definition matcher，
	// onCommands 按 kind + 命令名索引 OnCommand matcher；OnCommand 使用
	// CommandFromContent 作为键，Definition 使用 command.Parse 结果作为键，
	// 两者分离后索引命中的 matcher 无需再做冗余命令检查（#192 / #205）。
	// 三者都按 priority/order 有序；candidates 按 kind/键懒合并，避免每条事件重复归并。
	indexOnce       sync.Once
	generic         []*Matcher
	defCommands     map[event.Kind]map[string][]*Matcher
	onCommands      map[event.Kind]map[string][]*Matcher
	hasCommandIndex bool
	hasIndexedDefs  bool
	candidates      sync.Map // candidateKey -> []*Matcher
	hot             atomic.Pointer[candidateHot]
}

// candidateHot 缓存最近一次解析好的候选列表，命中时跳过 sync.Map 与命令表查找。
// 仅保存固定数量的最近项（覆盖重复事件热路径），不会按未知命令无限增长。
type candidateHot struct {
	kind       event.Kind
	onCommand  string
	defCommand string
	generic    bool
	list       []*Matcher
}

type candidateKey struct {
	kind       event.Kind
	onCommand  string
	defCommand string
}

func newEngineState(matchers []*Matcher, middlewares []namedMiddleware, authorizer Authorizer, errs []error) *engineState {
	primitives := clock.Normalize(clock.Source{})
	return &engineState{
		matchers:    matchers,
		middlewares: middlewares,
		authorizer:  authorizer,
		errs:        errs,
		clock:       primitives.Clock.Now,
		primitives:  primitives,
	}
}

// fork 复制配置字段并重建索引状态；索引/候选缓存会按需重新构建。
func (s *engineState) fork() *engineState {
	return &engineState{
		matchers:     s.matchers,
		middlewares:  s.middlewares,
		authorizer:   s.authorizer,
		errs:         s.errs,
		disabled:     s.disabled,
		temps:        s.temps,
		clock:        s.clock,
		primitives:   s.primitives,
		interactions: s.interactions,
		globalBlock:  s.globalBlock,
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
	s.defCommands = make(map[event.Kind]map[string][]*Matcher)
	s.onCommands = make(map[event.Kind]map[string][]*Matcher)
	s.hasIndexedDefs = false
	addDef := func(kind event.Kind, name string, m *Matcher) {
		byName := s.defCommands[kind]
		if byName == nil {
			byName = make(map[string][]*Matcher)
			s.defCommands[kind] = byName
		}
		byName[name] = append(byName[name], m)
	}
	addOn := func(kind event.Kind, name string, m *Matcher) {
		byName := s.onCommands[kind]
		if byName == nil {
			byName = make(map[string][]*Matcher)
			s.onCommands[kind] = byName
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
			s.hasCommandIndex = true
			s.hasIndexedDefs = true
			for _, name := range m.names {
				addDef(m.kind, name, m)
			}
		case m.def == nil && m.command != "":
			s.hasCommandIndex = true
			addOn(m.kind, m.command, m)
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

// lookupCommands 返回 kind + 命令词对应的 matcher；kind == "" 时只查全 kind 表。
func lookupCommands(m map[event.Kind]map[string][]*Matcher, kind event.Kind, name string) (specific, all []*Matcher) {
	if name == "" {
		return nil, nil
	}
	if byName := m[kind]; byName != nil {
		specific = byName[name]
	}
	if kind != "" {
		if byName := m[""]; byName != nil {
			all = byName[name]
		}
	}
	return specific, all
}

// candidateList 返回事件对应的候选 matcher，按 priority/order 排序。
// Definition 使用 "/" 解析出的命令名查询，OnCommand 使用 CommandFromContent
// 查询；只有命中已注册命令的输入才生成独立缓存，未知命令共享 genericCandidates。
func (s *engineState) candidateList(kind event.Kind, cache *matchCache) []*Matcher {
	s.ensureIndex()
	if !s.hasCommandIndex {
		if hot := s.hot.Load(); hot != nil && hot.generic && hot.kind == kind {
			return hot.list
		}
		list := s.genericCandidates(kind)
		s.hot.Store(&candidateHot{kind: kind, generic: true, list: list})
		return list
	}
	var defName string
	if s.hasIndexedDefs {
		if inv, ok := cache.parseSlash(); ok {
			defName = inv.Name
		}
	}
	if hot := s.hot.Load(); hot != nil && !hot.generic && hot.kind == kind &&
		hot.onCommand == cache.command && hot.defCommand == defName {
		return hot.list
	}
	defSpecific, defAll := lookupCommands(s.defCommands, kind, defName)
	onSpecific, onAll := lookupCommands(s.onCommands, kind, cache.command)
	if len(defSpecific) == 0 && len(defAll) == 0 && len(onSpecific) == 0 && len(onAll) == 0 {
		return s.genericCandidates(kind)
	}
	key := candidateKey{kind: kind, onCommand: cache.command, defCommand: defName}
	if cached, ok := s.candidates.Load(key); ok {
		list := cached.([]*Matcher)
		s.hot.Store(&candidateHot{kind: kind, onCommand: cache.command, defCommand: defName, list: list})
		return list
	}
	generic := s.genericCandidates(kind)
	list := make([]*Matcher, 0, len(generic)+len(defSpecific)+len(defAll)+len(onSpecific)+len(onAll))
	list = append(list, generic...)
	list = append(list, defSpecific...)
	list = append(list, defAll...)
	list = append(list, onSpecific...)
	list = append(list, onAll...)
	sort.Slice(list, func(i, j int) bool {
		if list[i].priority == list[j].priority {
			return list[i].order < list[j].order
		}
		return list[i].priority < list[j].priority
	})
	s.candidates.Store(key, list)
	s.hot.Store(&candidateHot{kind: kind, onCommand: cache.command, defCommand: defName, list: list})
	return list
}

type matcherChain struct {
	state   *engineState
	gen     uint64
	handler Handler
}

// registrationState 记录一个插件分组的注册代次。
//
// #281：超时 Setup 可能在 Host 复位分组之后继续注册 matcher。matcher 在创建
// 时记录分组代次，Host 超时后关闭该代次；代次不匹配或已关闭的注册一律丢弃。
type registrationState struct {
	epoch uint64
	// previousEpoch 记录上一个注册代次，供失败的原地 Reload 回滚（#358）。
	previousEpoch uint64
	// validEpochs 记录当前生命周期内仍有效的注册代次。成功原地 Reload 后
	// 旧实例捕获的 Context.Engine 视图仍可注册运行期 matcher；Close/回滚会
	// 移除对应代次，使迟到 goroutine 的注册被拒绝。
	validEpochs map[uint64]struct{}
	closed      bool
	// fenced 表示该插件有一次超时 Setup 仍在运行；期间无分组的迟到注册
	// 全部丢弃，直到超时 goroutine 真正退出或下一次 Setup 开始。
	fenced bool
}

// Engine 是一个纯同步的 matcher 路由/执行器。
//
// 路由、锁与分组状态在各视图共享的 engineCore 中；视图自身携带默认注册分组
// （见 ScopedRegistration），因此多个 Host 共享同一 Engine 时不会互相覆盖
// 全局注册分组。
type Engine struct {
	*engineCore
	group      string // 当前视图默认的 matcher 分组标签（MatcherGroup 可见）
	groupEpoch uint64
	// groupKey 是注册状态表中的隔离键；通常等于 group，Host 可用带命名空间的
	// key 隔离同名插件，同时保持 matcher.group 对外仍是插件名。
	groupKey string
}

// engineCore 保存同一 Engine 所有视图共享的状态。
type engineCore struct {
	state  atomic.Value // *engineState
	write  sync.Mutex
	groups map[string]*registrationState
	// fencedCount 是仍在超时的 Setup 数量；>0 时丢弃无分组 matcher（#281）。
	fencedCount int
	epochSeq    uint64
	nextOrder   int
	// nextAutoID 是自动 matcher ID 的单调计数器，RemoveGroup 后也不回退（修复 #282）。
	nextAutoID uint64
	// resumable 是 Engine 共享的可恢复交互 handler kind 解析工厂（#559）。
	resumableMu sync.RWMutex
	resumable   map[string]ResumableInteractionHandlerFactory
}

// New 创建引擎。
func New() *Engine {
	core := &engineCore{groups: make(map[string]*registrationState)}
	core.state.Store(newEngineState(nil, nil, nil, nil))
	return &Engine{engineCore: core}
}

// ScopedRegistration 返回共享同一路由/状态/分组表的 Engine 视图。
//
// key 用于在 engineCore.groups 中隔离该插件的注册代次；group 是 matcher
// 对 Context.MatcherGroup() 暴露的插件分组标签。两者分开后，多个 Host
// 共享同一 Engine 时可以用唯一 key 隔离同名插件，同时不改变插件可见标签。
func (e *Engine) ScopedRegistration(key, group string) *Engine {
	if e == nil || e.engineCore == nil {
		return nil
	}
	if key == "" {
		key = group
	}
	view := &Engine{engineCore: e.engineCore, groupKey: key, group: group}
	if key == "" {
		return view
	}
	e.write.Lock()
	if st, ok := e.groups[key]; ok && st != nil {
		view.groupEpoch = st.epoch
	}
	e.write.Unlock()
	return view
}

// BeginScopedRegistration 为 key 开启新的注册代次并返回绑定 key/标签的视图。
func (e *Engine) BeginScopedRegistration(key, group string) *Engine {
	view := e.ScopedRegistration(key, group)
	if view == nil {
		return nil
	}
	view.beginRegistrationGroup(key, group)
	return view
}

// bindRegistration 在 matcher 创建时固定当前插件分组与注册代次（#281）。
//
// 不能在 Handle 时才读取分组：超时 Setup 的 goroutine 可能在 Host 复位
// 分组之后才执行注册，那样会得到空分组并永久存活。
func (e *Engine) bindRegistration(m *Matcher) *Matcher {
	e.write.Lock()
	m.group = e.group
	m.groupKey = e.groupKey
	if m.groupKey == "" {
		m.groupKey = e.group
	}
	m.groupBound = m.groupKey != ""
	m.groupEpoch = e.groupEpoch
	e.write.Unlock()
	return m
}

// On 创建 matcher；`.Handle` 才会注册。
func (e *Engine) On(kind event.Kind, rules ...Rule) *Matcher {
	return e.bindRegistration(&Matcher{engine: e, kind: kind, rules: rules})
}

// OnCommand 创建命令 matcher。
func (e *Engine) OnCommand(kind event.Kind, command string, rules ...Rule) *Matcher {
	return e.bindRegistration(&Matcher{engine: e, kind: kind, command: command, rules: rules})
}

// OnDefinition 创建带命令定义的 matcher（名称/别名/前缀/权限）。
func (e *Engine) OnDefinition(kind event.Kind, def command.Definition, rules ...Rule) *Matcher {
	return e.bindRegistration((&Matcher{engine: e, kind: kind, rules: rules}).Definition(def))
}

// OnText 创建精确文本 matcher（不做命令前缀解析）。
func (e *Engine) OnText(kind event.Kind, text string, rules ...Rule) *Matcher {
	return e.bindRegistration(&Matcher{engine: e, kind: kind, exact: text, rules: rules})
}

// OnPrefix 创建文本前缀 matcher。
func (e *Engine) OnPrefix(kind event.Kind, prefix string, rules ...Rule) *Matcher {
	return e.bindRegistration(&Matcher{engine: e, kind: kind, prefixText: prefix, rules: rules})
}

// OnRegex 创建正则 matcher；表达式非法时错误由 Engine.Validate 返回。
func (e *Engine) OnRegex(kind event.Kind, expr string, rules ...Rule) *Matcher {
	m := e.bindRegistration(&Matcher{engine: e, kind: kind, rules: rules})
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
	if len(mw) == 0 {
		return e
	}
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	// #281：全局中间件保留名字维度；这里追加的是无名中间件，始终执行。
	next := cur.fork()
	next.middlewares = make([]namedMiddleware, len(cur.middlewares), len(cur.middlewares)+len(mw))
	copy(next.middlewares, cur.middlewares)
	for _, fn := range mw {
		next.middlewares = append(next.middlewares, namedMiddleware{fn: fn})
	}
	e.state.Store(next)
	return e
}

// UseNamed 追加或替换一组具名全局中间件（#281）。
//
// 同名中间件已存在时原位替换，旧闭包立即失效；pluginctrl 重载因此不会
// 叠加第二个中间件，也不会继续读取旧实例的会话开关表。
func (e *Engine) UseNamed(name string, fn Middleware) *Engine {
	if name == "" {
		return e.Use(fn)
	}
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	// fork 保留 disabled/temps/clock 等 master 新增状态（#166/#296）。
	next := cur.fork()
	next.middlewares = make([]namedMiddleware, len(cur.middlewares), len(cur.middlewares)+1)
	copy(next.middlewares, cur.middlewares)
	for i := range next.middlewares {
		if next.middlewares[i].name == name {
			next.middlewares[i].fn = fn
			e.state.Store(next)
			return e
		}
	}
	next.middlewares = append(next.middlewares, namedMiddleware{name: name, fn: fn})
	e.state.Store(next)
	return e
}

// Authorize 使用注入的 Authorizer 判定权限，供需要分级行为的插件复用
// 统一权限模型（#260：stats 用同一判定区分账号级与当前会话视图）。
func (e *Engine) Authorize(ctx context.Context, ev event.Event, permissions ...string) bool {
	a := e.state.Load().(*engineState).authorizer
	return a != nil && a.Authorize(ctx, ev, permissions...)
}

// SetAuthorizer 注入权限判定器。
//
// 所有权约定：插件实例实现 Authorizer 并在 Setup 中调用
// SetAuthorizer(self) 时，Host 在拆除该实例时会调用 ClearAuthorizer(self)
// 解除所有权；已停用/卸载的插件不能继续作为 Authorizer 生效（fail closed，#359）。
func (e *Engine) SetAuthorizer(a Authorizer) *Engine {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	next := cur.fork()
	next.authorizer = a
	e.state.Store(next)
	return e
}

// ClearAuthorizer 仅在当前 Authorizer 与 expected 是同一实例时清空它。
//
// 用于插件 Host 拆除插件时解除该实例的授权器所有权，避免误清除其它插件
// 后来注入的 Authorizer；清空后 Engine.Authorize 返回 false（fail closed）。
func (e *Engine) ClearAuthorizer(expected Authorizer) bool {
	if expected == nil {
		return false
	}
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	if cur.authorizer == nil || !sameAuthorizer(cur.authorizer, expected) {
		return false
	}
	next := cur.fork()
	next.authorizer = nil
	e.state.Store(next)
	return true
}

// sameAuthorizer 安全比较两个 Authorizer 是否指向同一实例；不可比较的动态
// 类型一律视为不同。
func sameAuthorizer(a, b Authorizer) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() || !va.Comparable() || !vb.Comparable() {
		return false
	}
	return va.Interface() == vb.Interface()
}

// Validate 返回注册阶段记录的定义错误与命令工具暴露名冲突（#435）。
func (e *Engine) Validate() error {
	cur := e.state.Load().(*engineState)
	errs := append([]error(nil), cur.errs...)
	if err := e.validateCommandToolConflicts(cur); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// SetRegistrationGroup 设置后续 matcher 的默认分组（由插件 Host 在 Setup 期间调用）。
//
// 非空分组会开启一个新注册代次；同名分组再次 Setup 时旧代次自动失效。
func (e *Engine) SetRegistrationGroup(group string) {
	e.beginRegistrationGroup(group, group)
}

func (e *Engine) beginRegistrationGroup(key, group string) {
	e.write.Lock()
	defer e.write.Unlock()
	if key == "" {
		key = group
	}
	if group == "" {
		e.group = ""
		e.groupKey = ""
		e.groupEpoch = 0
		return
	}
	if e.groups == nil {
		e.groups = make(map[string]*registrationState)
	}
	st := e.groups[key]
	if st == nil {
		st = &registrationState{}
		e.groups[key] = st
	}
	if st.fenced {
		st.fenced = false
		e.fencedCount--
	}
	if st.epoch != 0 {
		st.previousEpoch = st.epoch
	}
	e.epochSeq++
	st.epoch = e.epochSeq
	st.closed = false
	if st.validEpochs == nil {
		st.validEpochs = make(map[uint64]struct{})
	}
	st.validEpochs[st.epoch] = struct{}{}
	e.group = group
	e.groupKey = key
	e.groupEpoch = st.epoch
}

// RollbackRegistrationGroup 丢弃分组当前注册代次的 matcher 并恢复上一代次（#358）。
//
// 用于原地 Reload 失败：新钩子注册的 matcher 被移除，旧实例在上一代次注册的
// matcher 继续生效；fenced/closed 等生命周期状态保持不变。
func (e *Engine) RollbackRegistrationGroup(group string) int {
	if group == "" {
		return 0
	}
	e.write.Lock()
	defer e.write.Unlock()
	st := e.groups[group]
	if st == nil {
		return 0
	}
	removed := e.removeGroupEpochLocked(group, st.epoch)
	delete(st.validEpochs, st.epoch)
	if st.previousEpoch != 0 {
		st.epoch = st.previousEpoch
		if st.validEpochs == nil {
			st.validEpochs = make(map[uint64]struct{})
		}
		st.validEpochs[st.epoch] = struct{}{}
		if e.groupKey == group {
			e.groupEpoch = st.epoch
		}
	}
	return removed
}

// removeGroupEpochLocked 移除 group 中指定 epoch 的 matcher；调用方持有 e.write。
func (e *Engine) removeGroupEpochLocked(group string, epoch uint64) int {
	cur := e.state.Load().(*engineState)
	kept := make([]*Matcher, 0, len(cur.matchers))
	removed := 0
	for _, m := range cur.matchers {
		if m.groupKey == group && m.groupEpoch == epoch {
			m.removed.Store(true)
			removed++
			continue
		}
		kept = append(kept, m)
	}
	if removed == 0 {
		return 0
	}
	keptTemps := make([]*Matcher, 0, len(cur.temps))
	for _, m := range cur.temps {
		if m.groupKey == group && m.groupEpoch == epoch {
			continue
		}
		keptTemps = append(keptTemps, m)
	}
	next := cur.fork()
	next.matchers = kept
	next.temps = keptTemps
	e.state.Store(next)
	return removed
}

// CloseRegistrationGroup 关闭某个分组的当前注册代次（#281）。
//
// Host 在 Setup 超时后调用：之后无论超时 goroutine 何时创建并注册 matcher，
// 都会因分组已关闭或代次不匹配被 Engine 丢弃。
func (e *Engine) CloseRegistrationGroup(group string) {
	if group == "" {
		return
	}
	e.write.Lock()
	defer e.write.Unlock()
	if st := e.groups[group]; st != nil {
		st.closed = true
		clear(st.validEpochs)
	}
}

// FenceLateRegistrations 标记某个插件存在仍在运行的超时 Setup（#281）。
//
// 在 fence 清除前，创建时已看不到插件分组的迟到 matcher（group 为空）会被
// 丢弃；Host 在超时 goroutine 返回后调用 ClearLateFence。
func (e *Engine) FenceLateRegistrations(group string) {
	if group == "" {
		return
	}
	e.write.Lock()
	defer e.write.Unlock()
	if e.groups == nil {
		e.groups = make(map[string]*registrationState)
	}
	st := e.groups[group]
	if st == nil {
		st = &registrationState{}
		e.groups[group] = st
	}
	if !st.fenced {
		st.fenced = true
		e.fencedCount++
	}
}

// ClearLateFence 在超时 Setup 真正退出后解除迟到注册拦截。
func (e *Engine) ClearLateFence(group string) {
	if group == "" {
		return
	}
	e.write.Lock()
	defer e.write.Unlock()
	if st := e.groups[group]; st != nil && st.fenced {
		st.fenced = false
		e.fencedCount--
	}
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
		if m.groupKey == group {
			m.removed.Store(true)
			removed++
			continue
		}
		kept = append(kept, m)
	}
	keptTemps := make([]*Matcher, 0, len(cur.temps))
	for _, m := range cur.temps {
		if m.groupKey == group {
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

// GlobalBlock 报告全局“单 matcher/Block”模式是否开启。
func (e *Engine) GlobalBlock() bool {
	if e == nil || e.engineCore == nil {
		return false
	}
	return e.state.Load().(*engineState).globalBlock
}

// SetGlobalBlock 开启或关闭全局“单 matcher/Block”模式（#713）。
//
// 开启后每次事件在首个命中 matcher 的允许或拒绝路径执行后停止后续路由，
// 等价于所有 matcher 都带 Block；关闭后恢复各 matcher 自身的 Block 语义。
// 该状态是运行期本地状态，重新创建 Engine/重启账号后恢复为关闭。
func (e *Engine) SetGlobalBlock(block bool) *Engine {
	if e == nil || e.engineCore == nil {
		return e
	}
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	if cur.globalBlock == block {
		return e
	}
	next := cur.fork()
	next.globalBlock = block
	e.state.Store(next)
	return e
}

// MatcherStats 是 Engine 的 matcher 统计快照（#713）。
type MatcherStats struct {
	// Total 是当前已注册且未删除/未过期的全部 matcher 数（含停用分组）。
	Total int `json:"total"`
	// Active 是当前会参与路由的 matcher 数（排除停用分组与已过期项）。
	Active int `json:"active"`
	// Global 是未绑定分组的 matcher 数；Grouped 是绑定非空分组的 matcher 数。
	Global  int `json:"global"`
	Grouped int `json:"grouped"`
	// Groups 是不同非空分组名数量（含仅存在于停用集合中的分组）。
	Groups int `json:"groups"`
	// Temp 是 Once/TTL matcher 数；Once/TTL 为各自数量。
	Temp int `json:"temp"`
	Once int `json:"once"`
	TTL  int `json:"ttl"`
	// Block 是启用 Block 的 matcher 数。
	Block int `json:"block"`
	// DisabledGroups 是当前已停用的分组数量。
	DisabledGroups int  `json:"disabled_groups"`
	GlobalBlock    bool `json:"global_block"`
}

// MatcherGroupInfo 描述一个 matcher 分组的注册与启停状态。
type MatcherGroupInfo struct {
	Name     string `json:"name"`
	Matchers int    `json:"matchers"`
	Temp     int    `json:"temp"`
	Enabled  bool   `json:"enabled"`
}

// MatcherStats 返回当前 matcher 路由状态的确定性快照（#713）。
func (e *Engine) MatcherStats() MatcherStats {
	if e == nil || e.engineCore == nil {
		return MatcherStats{}
	}
	state := e.state.Load().(*engineState)
	now := state.now()
	stats := MatcherStats{
		DisabledGroups: len(state.disabled),
		GlobalBlock:    state.globalBlock,
	}
	groupNames := make(map[string]struct{}, len(state.disabled))
	for name := range state.disabled {
		groupNames[name] = struct{}{}
	}
	for _, m := range state.matchers {
		if !matcherLive(m, state, now) {
			continue
		}
		stats.Total++
		_, disabled := state.disabled[m.group]
		if !disabled {
			stats.Active++
		}
		if m.group == "" {
			stats.Global++
		} else {
			stats.Grouped++
			groupNames[m.group] = struct{}{}
		}
		if m.isTemp() {
			stats.Temp++
		}
		if m.once {
			stats.Once++
		}
		if m.ttl > 0 {
			stats.TTL++
		}
		if m.block {
			stats.Block++
		}
	}
	stats.Groups = len(groupNames)
	return stats
}

// MatcherGroups 返回按名称排序的分组快照（含已停用/空分组，Enabled 反映状态）。
func (e *Engine) MatcherGroups() []MatcherGroupInfo {
	if e == nil || e.engineCore == nil {
		return []MatcherGroupInfo{}
	}
	state := e.state.Load().(*engineState)
	now := state.now()
	byName := make(map[string]*MatcherGroupInfo, len(state.disabled))
	for name := range state.disabled {
		byName[name] = &MatcherGroupInfo{Name: name, Enabled: false}
	}
	for _, m := range state.matchers {
		if m.group == "" || !matcherLive(m, state, now) {
			continue
		}
		entry := byName[m.group]
		if entry == nil {
			entry = &MatcherGroupInfo{Name: m.group, Enabled: true}
			byName[m.group] = entry
		}
		entry.Matchers++
		if m.isTemp() {
			entry.Temp++
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]MatcherGroupInfo, 0, len(names))
	for _, name := range names {
		out = append(out, *byName[name])
	}
	return out
}

func matcherLive(m *Matcher, state *engineState, now time.Time) bool {
	if m == nil || m.handler == nil || m.removed.Load() {
		return false
	}
	return !(m.isTemp() && m.expired(now))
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
	if !m.groupBound && m.groupKey == "" {
		m.group = e.group
		m.groupKey = e.groupKey
		if m.groupKey == "" {
			m.groupKey = m.group
		}
		m.groupEpoch = e.groupEpoch
	} else if m.groupKey == "" {
		m.groupKey = m.group
	}
	// #281：超时 Setup 仍在运行时，分组已被复位；它之后创建的无分组
	// matcher 会落到这里并被丢弃。
	if m.groupKey == "" && e.fencedCount > 0 {
		return
	}
	if st, ok := e.groups[m.groupKey]; ok {
		if st.closed {
			return
		}
		// #281/#531：所有 matcher（含显式 .Group() 公开标签）都必须属于当前
		// 生命周期仍有效的注册代次；失败/超时/回滚/关闭后迟到或旧代次的
		// 注册一律拒绝，不能借助显式分组绕过隔离。
		if _, ok := st.validEpochs[m.groupEpoch]; !ok {
			return
		}
	}
	// 注册阶段保持追加写：排序与索引在首次路由时由 ensureIndex 一次性完成。
	// 旧 state 的切片长度更小，追加只会写到旧 len 之后，不会修改旧元素。
	// 自动 ID 使用单调计数器，避免 RemoveGroup 后复用存活 matcher 的 ID（修复 #282）。
	e.nextAutoID++
	m.ensureID(e.nextAutoID)
	m.indexed = (m.def != nil && m.prefix == "/") || (m.def == nil && m.command != "")
	m.indexedSimple = m.def == nil && m.command != "" && m.exact == "" && m.prefixText == "" && m.regex == nil
	m.plain = m.def == nil && m.command == "" && m.exact == "" && m.prefixText == "" && m.regex == nil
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
	return e.SetClock(now)
}

// SetClock 注入 TTL/one-shot 判定时钟；需在注册 TTL matcher 之前调用。
//
// 离线回放用它把“当前时间”固定为每条记录的事件时间（#231）；生产路径不调用。
func (e *Engine) SetClock(now func() time.Time) *Engine {
	if now == nil {
		return e
	}
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	next := cur.fork()
	next.clock = now
	if next.primitives.Clock == nil || next.primitives.Random == nil || next.primitives.IDGenerator == nil {
		next.primitives = clock.Normalize(next.primitives)
	}
	next.primitives.Clock = clock.Func(now)
	e.state.Store(next)
	return e
}

// SetPrimitives 注入运行时时间/随机/ID 原语（#441）。
//
// 未设置的字段保留当前实现（默认真实实现），因此可以只覆盖随机源或 ID 生成器。
// 与 SetClock 一样应尽量在注册 TTL matcher/handler 之前调用；已注册 handler
// 通过 Context 动态读取共享 engineState 中的原语。
func (e *Engine) SetPrimitives(src clock.Source) *Engine {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	next := cur.fork()
	if next.primitives.Clock == nil || next.primitives.Random == nil || next.primitives.IDGenerator == nil {
		next.primitives = clock.Normalize(next.primitives)
	}
	if src.Clock != nil {
		next.primitives.Clock = src.Clock
		next.clock = src.Clock.Now
	}
	if src.Random != nil {
		next.primitives.Random = src.Random
	}
	if src.IDGenerator != nil {
		next.primitives.IDGenerator = src.IDGenerator
	}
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
//
// #307：Block 在允许与拒绝两条路径上语义一致。权限不足时先执行 OnDenied
// （若已配置且赢得 Once 执行权），随后同样终止候选循环；否则同一命令的
// 后续 matcher 会再发一次拒绝回复，甚至以无需权限的 fallback 绕过 Block。
// 未配置 OnDenied 时拒绝同样终止路由（静默），但仍不消耗 Once 机会。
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
	cache := acquireMatchCache(ev)
	defer releaseMatchCache(cache)
	candidates := state.candidateList(ev.Kind, cache)
	if len(candidates) == 0 {
		return nil
	}
	emitter := emitterFromContext(ctx)
	observer, _ := ctx.Value(matchObserverKey{}).(func(MatchInfo))
	if n := len(candidates); n >= minArenaContextCandidates && n <= maxInlineContextCandidates {
		data, slots := newInlineContextArena(candidates, ctx, ev, emitter, state.interactions, state.primitives)
		if cache.slashState == 1 {
			data.slashInv = cache.slashInv
		}
		return e.dispatchCandidates(ctx, ev, state, cache, candidates, observer, data, slots)
	}
	// 少量候选（常见命令路径）与超大候选集合使用按需视图：先只分配一个
	// scratch Context；未执行 handler 前可跨候选复用，首个真正执行 handler
	// 的候选接管该视图，之后才按需为剩余候选分配连续视图。
	data, scratch := newContextBundle(ctx, ev, emitter, state.interactions, state.primitives)
	data.matchers = candidates
	if cache.slashState == 1 {
		data.slashInv = cache.slashInv
	}
	return e.dispatchLazyCandidates(ctx, ev, state, cache, candidates, observer, data, scratch)
}

// dispatchLazyCandidates 是低分配分发路径：在首个真正执行的 handler 之前只
// 使用一个 scratch Context，之后才为剩余候选按需分配独立视图。
//
// 与 dispatchCandidates 保持相同规则：handler 保留的 *Context 身份不会被
// 后续 matcher 改写（scratch 一旦交给 handler 就不再复用）；规则同步执行时
// 始终看到当前 matcher 的 HandlerID/Command/Args/Definition。
func (e *Engine) dispatchLazyCandidates(ctx context.Context, ev event.Event, state *engineState, cache *matchCache, candidates []*Matcher, observer func(MatchInfo), data *contextData, scratch *Context) error {
	var errs []error
	hasTemps := len(state.temps) > 0
	hasGlobalMW := len(state.middlewares) > 0
	scratchClaimed := false
	var extra []Context
	extraIdx := 0
	for i, m := range candidates {
		var c *Context
		if !scratchClaimed {
			if data.ordCtx == scratch || data.ext.values != nil {
				data.resetOrdinal(scratch)
			}
			scratch.idx = i
			c = scratch
		} else {
			if extra == nil {
				extra = make([]Context, len(candidates)-i)
			}
			c = &extra[extraIdx]
			extraIdx++
			c.reset(data, i)
		}
		if hasTemps && m.isTemp() && m.expired(state.now()) {
			e.detach(m)
			continue
		}
		var inv *command.Invocation
		switch {
		case m.indexedSimple:
		case m.indexed:
			var ok bool
			inv, ok = m.matchIndexed(cache)
			if !ok {
				continue
			}
			if inv != nil {
				bindCustomInvocation(data, m, inv)
			}
		case m.plain:
		default:
			var ok bool
			inv, ok = m.match(cache)
			if !ok {
				continue
			}
			if inv != nil {
				bindCustomInvocation(data, m, inv)
			}
		}
		if len(m.rules) > 0 && !m.matchRules(c) {
			continue
		}
		if len(m.perms) > 0 {
			authorized := state.authorizer != nil && state.authorizer.Authorize(ctx, ev, m.perms...)
			if !authorized {
				if m.denied != nil && m.claim() {
					if c == scratch {
						scratchClaimed = true
					}
					if observer != nil {
						observer(MatchInfo{MatcherID: m.id, Group: m.group, Denied: true})
					}
					if err := invoke(c, m.denied); err != nil {
						errs = append(errs, handlerError(m, ev, err))
					}
					if hasTemps && m.once {
						e.detach(m)
					}
				}
				if m.block || state.globalBlock {
					break
				}
				continue
			}
		}
		if hasTemps && m.once && m.used.Load() {
			continue
		}
		if c == scratch {
			scratchClaimed = true
		}
		handler := m.handler
		if hasTemps && m.once {
			handler = m.entryHandler()
		}
		if hasGlobalMW || m.mws.Load() != nil {
			handler = m.chainFor(state)
		}
		if observer != nil {
			observer(MatchInfo{MatcherID: m.id, Group: m.group})
		}
		if err := invoke(c, handler); err != nil {
			errs = append(errs, handlerError(m, ev, err))
		}
		if hasTemps && m.once && m.used.Load() {
			e.detach(m)
		}
		if m.block || state.globalBlock {
			break
		}
	}
	return errors.Join(errs...)
}

// dispatchCandidates 按候选顺序执行匹配/规则/权限/handler；slots 是由单次
// 连续 arena 分配的一组独立 Context 视图（调用方保证 len(slots)==len(candidates)）。
//
// 修复 #226：每个命中的 matcher 都拿到一份按自己身份准备好的 Context 视图
// （HandlerID/Command/Args/Definition 独立，ext 通过共享 contextData 保持事件级
// 可见），规则也在这份视图上执行，不再看到上一个 matcher 的视图。
//
// #307：Block 在允许与拒绝两条路径上语义一致。权限不足时先执行 OnDenied
// （若已配置且赢得 Once 执行权），随后同样终止候选循环；否则同一命令的
// 后续 matcher 会再发一次拒绝回复，甚至以无需权限的 fallback 绕过 Block。
// 未配置 OnDenied 时拒绝同样终止路由（静默），但仍不消耗 Once 机会。
func (e *Engine) dispatchCandidates(ctx context.Context, ev event.Event, state *engineState, cache *matchCache, candidates []*Matcher, observer func(MatchInfo), data *contextData, slots []Context) error {
	var errs []error
	hasTemps := len(state.temps) > 0
	hasGlobalMW := len(state.middlewares) > 0
	for i, m := range candidates {
		c := &slots[i]
		if hasTemps && m.isTemp() && m.expired(state.now()) {
			e.detach(m)
			continue
		}
		var inv *command.Invocation
		switch {
		case m.indexedSimple:
		case m.indexed:
			var ok bool
			inv, ok = m.matchIndexed(cache)
			if !ok {
				continue
			}
			if inv != nil {
				bindCustomInvocation(data, m, inv)
			}
		case m.plain:
			// 候选列表已过滤 kind，plain matcher 只有规则需要求值。
		default:
			var ok bool
			inv, ok = m.match(cache)
			if !ok {
				continue
			}
			if inv != nil {
				bindCustomInvocation(data, m, inv)
			}
		}
		if len(m.rules) > 0 && !m.matchRules(c) {
			continue
		}
		if len(m.perms) > 0 {
			authorized := state.authorizer != nil && state.authorizer.Authorize(ctx, ev, m.perms...)
			if !authorized {
				if m.denied != nil && m.claim() {
					if observer != nil {
						observer(MatchInfo{MatcherID: m.id, Group: m.group, Denied: true})
					}
					if err := invoke(c, m.denied); err != nil {
						errs = append(errs, handlerError(m, ev, err))
					}
					if hasTemps && m.once {
						e.detach(m)
					}
				}
				// #307：拒绝路径与允许路径保持一致，Block 的 matcher 在拒绝处理
				// 结束后停止路由，避免躲过权限检查的 fallback 或重复拒绝回复。
				if m.block || state.globalBlock {
					break
				}
				continue
			}
		}
		// #363：已被其它事件认领的 one-shot 直接跳过，避免重复执行中间件；
		// 真正的 claim 在中间件链最内层，短路中间件不消耗一次性机会。
		if hasTemps && m.once && m.used.Load() {
			continue
		}
		handler := m.handler
		if hasTemps && m.once {
			handler = m.entryHandler()
		}
		if hasGlobalMW || m.mws.Load() != nil {
			handler = m.chainFor(state)
		}
		if observer != nil {
			observer(MatchInfo{MatcherID: m.id, Group: m.group})
		}
		if err := invoke(c, handler); err != nil {
			errs = append(errs, handlerError(m, ev, err))
		}
		// 只有 handler 真正执行（claim 成功）后才移除 one-shot；中间件短路时
		// matcher 保留，供后续事件再次命中。
		if hasTemps && m.once && m.used.Load() {
			e.detach(m)
		}
		if m.block || state.globalBlock {
			break
		}
	}
	return errors.Join(errs...)
}

func handlerError(m *Matcher, ev event.Event, err error) error {
	if _, ok := errors.AsType[*HandlerError](err); ok {
		return err
	}
	return &HandlerError{
		MatcherID: m.id,
		EventID:   ev.ID,
		Err:       err,
	}
}

func compose(h Handler, mws []Middleware) Handler {
	for _, mw := range slices.Backward(mws) {
		h = mw(h)
	}
	return h
}

func invoke(c *Context, h Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &HandlerError{
				MatcherID: c.HandlerID(),
				EventID:   c.Event().ID,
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
	Group       string               `json:"group,omitempty"`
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
				Group:       m.group,
			})
		case m.command != "":
			out = append(out, CommandInfo{
				Name:        m.command,
				Prefix:      "/",
				Usage:       "/" + m.command,
				Permissions: append([]string(nil), m.perms...),
				MatcherID:   m.id,
				Group:       m.group,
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

// MatchInfo 描述一次通过规则检查、即将执行的 matcher。
type MatchInfo struct {
	MatcherID string
	Group     string
	// Denied 表示权限不足，执行的是 denied 回调而不是主 handler。
	Denied bool
}

type matchObserverKey struct{}

// WithMatchObserver 注入 matcher 命中观察器（回放报告/审计用）。
//
// 观察器在 handler 执行前同步调用，因此可以在一次同步 Process 期间安全地
// 收集命中顺序；不在 Process 中执行时不会调用。生产路径默认没有观察器。
func WithMatchObserver(ctx context.Context, fn func(MatchInfo)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, matchObserverKey{}, fn)
}
