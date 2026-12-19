package engine

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// Rule 判断事件是否命中。
type Rule func(*Context) bool

// Handler 处理命中事件。
type Handler func(*Context) error

// Middleware 包装 handler。
type Middleware func(Handler) Handler

// Matcher 描述一个路由规则。
type Matcher struct {
	engine     *Engine
	kind       event.Kind
	command    string
	def        *command.Definition
	names      []string
	prefix     string
	exact      string
	prefixText string
	regex      *regexp.Regexp
	perms      []string
	rules      []Rule
	handler    Handler
	denied     Handler
	mws        atomic.Pointer[middlewareSnapshot]
	block      bool
	indexed    bool
	// indexedSimple 表示索引命中的 OnCommand 且没有额外结构约束，候选出现即命中。
	indexedSimple bool
	// plain 表示没有结构约束与命令约束的普通 matcher；候选列表已过滤 kind，
	// 分发时可直接执行规则，不必走 match 的通用分支。
	plain    bool
	priority int
	order    int
	id       string
	group    string
	// groupKey 是注册状态隔离键；Host 可见分组标签仍是 group。
	groupKey string
	// groupBound 表示创建 matcher 时已由 Engine/Host 绑定注册分组键与代次。
	// 绑定后显式 Group() 只能修改公开标签，不能改写隔离键（#531）。
	groupBound bool
	// groupEpoch 是创建 matcher 时的插件注册代次（#281）。
	groupEpoch uint64
	// groupExplicit 表示调用方通过 Group() 显式指定公开分组标签（#280/#531）。
	groupExplicit bool
	err           error
	// once/ttl 在 Handle 之前配置，注册后只读；运行时状态用原子字段。
	once      bool
	ttl       time.Duration
	used      atomic.Bool
	removed   atomic.Bool
	startedAt atomic.Int64
	expiresAt atomic.Int64
	chain     atomic.Pointer[matcherChain]
}

// middlewareSnapshot 是 per-matcher 中间件的不可变快照。
// 修复 #198：Use 通过 CAS 发布新快照并递增代数，chainFor 按代数失效缓存；
// 原子替换同时避免 Process 并发复制 mws 切片时的数据竞争。
type middlewareSnapshot struct {
	gen uint64
	mws []Middleware
}

// chainFor 返回按当前 engineState 与 matcher 中间件版本组合好的 handler 链。
// 中间件/状态未变化时复用缓存，避免每个事件重复构造闭包。
func (m *Matcher) chainFor(state *engineState) Handler {
	snap := m.mws.Load()
	var gen uint64
	if snap != nil {
		gen = snap.gen
	}
	if cached := m.chain.Load(); cached != nil && cached.state == state && cached.gen == gen {
		return cached.handler
	}
	var local []Middleware
	if snap != nil {
		local = snap.mws
	}
	mws := make([]Middleware, 0, len(local)+len(state.middlewares))
	mws = append(mws, local...)
	for _, nm := range state.middlewares {
		mws = append(mws, nm.fn)
	}
	h := compose(m.entryHandler(), mws)
	m.chain.Store(&matcherChain{state: state, gen: gen, handler: h})
	return h
}

// entryHandler 返回中间件链最内层的 handler。
//
// 修复 #363：one-shot 的 claim 必须发生在中间件真正调用 next 到达 handler 时，
// 这样 cooldown/插件禁用等短路中间件不会提前消耗一次性机会；claim 仍使用原子
// CAS，保证并发事件只有一个执行者。
func (m *Matcher) entryHandler() Handler {
	if !m.once {
		return m.handler
	}
	h := m.handler
	return func(c *Context) error {
		if !m.claim() {
			return nil
		}
		return h(c)
	}
}

// ID 设置稳定 handler 标识；必须在 Handle 之前调用。
func (m *Matcher) ID(id string) *Matcher {
	m.id = id
	return m
}

// Priority 设置优先级（升序）。
func (m *Matcher) Priority(p int) *Matcher {
	m.priority = p
	return m
}

// Group 显式设置公开分组标签（Context.MatcherGroup() 可见）。
//
// 显式分组用于运行期动态注册的 matcher（如 customcommands 的 /cmd add，见
// #280）：它们随插件停用/重载一起清理。注册分组键在 matcher 创建时已由
// Engine/Host 绑定（#531），这里只能修改公开标签，不能覆盖 groupKey，
// 否则会逃逸到插件名公共分组并导致共享 Engine 的跨账号劫持/误删。
func (m *Matcher) Group(group string) *Matcher {
	m.group = group
	if !m.groupBound {
		// 独立 Engine（未绑定注册分组）保持原有语义：分组键跟随公开标签。
		m.groupKey = group
	}
	m.groupExplicit = true
	return m
}

// Permissions 显式设置执行所需权限（满足任一即可）。
func (m *Matcher) Permissions(permissions ...string) *Matcher {
	m.perms = append(m.perms, permissions...)
	return m
}

// Block 表示执行后停止后续 matcher（类似 v1 的 SetBlock）。
//
// #307：拒绝路径同样生效——权限不足并执行 OnDenied 后立即停止路由，
// 不会继续尝试同一命令的后续 matcher。
func (m *Matcher) Block() *Matcher {
	m.block = true
	return m
}

// Once 表示一次性 matcher：执行一次后自动从引擎移除（handler 返回错误也算执行）。
//
// 必须与 Block/Use/Priority/Group 一起在 Handle 之前调用。并发 Process 时
// 只有一个执行者会真正运行 handler；规则不匹配、权限拒绝且没有 OnDenied
// 处理器时不会消耗一次性机会。
func (m *Matcher) Once() *Matcher {
	m.once = true
	return m
}

// TTL 设置 matcher 的有效期：超过 d 后停止匹配并自动移除。
//
// 计时从注册（Handle）开始；d <= 0 表示不过期。TTL 到期由事件路由触发
// 回收（含注册后未再命中的 matcher，因为引擎维护了临时 matcher 列表），
// 不依赖后台 goroutine。TTL 与 Once 可以叠加，任一条件先满足都会移除。
// 与 Once 一样，应在 Handle 之前调用；Handle 之后修改存在并发风险。
func (m *Matcher) TTL(d time.Duration) *Matcher {
	m.ttl = d
	if d <= 0 {
		m.expiresAt.Store(0)
		return m
	}
	// 已注册时按注册时间补算，避免 TTL 在 Handle 之后设置时顺延。
	if started := m.startedAt.Load(); started != 0 {
		m.expiresAt.Store(started + int64(d))
	}
	return m
}

// isTemp 报告 matcher 是否需要在路由/回收阶段做生命周期检查。
// 普通 matcher 路径只多一次布尔判断。
func (m *Matcher) isTemp() bool {
	return m.once || m.ttl > 0
}

// expired 报告 TTL matcher 是否已过期。
func (m *Matcher) expired(now time.Time) bool {
	if m.ttl <= 0 {
		return false
	}
	expires := m.expiresAt.Load()
	return expires != 0 && now.UnixNano() >= expires
}

// claim 为一次性 matcher 争取唯一执行权；普通 matcher 始终成功。
func (m *Matcher) claim() bool {
	if !m.once {
		return true
	}
	return m.used.CompareAndSwap(false, true)
}

// Use 追加 per-matcher 中间件（在全局中间件之前执行）。
//
// 修复 #198：Use 发布新的不可变快照并递增代数，首次 Process 之后追加的中间件
// 会让 chainFor 的缓存失效，不再被静默忽略。
func (m *Matcher) Use(mw ...Middleware) *Matcher {
	if len(mw) == 0 {
		return m
	}
	for {
		old := m.mws.Load()
		next := &middlewareSnapshot{gen: 1}
		if old != nil {
			next.gen = old.gen + 1
			next.mws = make([]Middleware, len(old.mws), len(old.mws)+len(mw))
			copy(next.mws, old.mws)
		}
		next.mws = append(next.mws, mw...)
		if m.mws.CompareAndSwap(old, next) {
			return m
		}
	}
}

// OnDenied 设置权限不足时的处理器；未设置时静默跳过。
func (m *Matcher) OnDenied(h Handler) *Matcher {
	m.denied = h
	return m
}

// Definition 使用命令定义（名称/别名/前缀/权限/帮助）。
func (m *Matcher) Definition(def command.Definition) *Matcher {
	if err := def.Validate(); err != nil {
		m.err = err
		return m
	}
	m.def = &def
	m.names = def.Names()
	m.perms = append([]string(nil), def.Permissions...)
	m.prefix = def.Prefix
	switch m.prefix {
	case "":
		m.prefix = "/"
	case "-":
		// 文档约定 "-" 表示无前缀；不能把 "-" 当字面前缀解析。
		m.prefix = ""
	}
	return m
}

// Handle 设置 handler 并注册到引擎。
func (m *Matcher) Handle(h Handler) *Matcher {
	m.handler = h
	if m.engine != nil {
		m.engine.register(m)
	}
	return m
}

func (m *Matcher) match(cache *matchCache) (*command.Invocation, bool) {
	if m.indexed {
		return m.matchIndexed(cache)
	}
	if !m.matchConstraints(cache) {
		return nil, false
	}
	return m.commandInvocation(cache)
}

// matchIndexed 处理已由命令索引确认过 kind/命令词的 matcher。
//
// 命令索引在建立候选列表时已经保证：
//   - matcher 的 kind 与事件匹配（或 matcher 接受所有 kind）；
//   - Definition matcher 的命令名已在 names 中，且默认前缀 "/" 的解析结果
//     已缓存在 matchCache.parseSlash 中；
//   - OnCommand matcher 的 command 等于事件的 CommandFromContent 结果。
//
// 因此这里跳过冗余的 kind/命令名检查，只保留索引无法表达的精确文本、
// 文本前缀与正则约束（#192 / #227）。结构约束仍需完整校验，避免
// OnPrefix+Definition 之类的组合被索引过度匹配。
func (m *Matcher) matchIndexed(cache *matchCache) (*command.Invocation, bool) {
	if m.exact != "" && cache.content != m.exact {
		return nil, false
	}
	if m.prefixText != "" && !strings.HasPrefix(cache.content, m.prefixText) {
		return nil, false
	}
	if m.regex != nil && !m.regex.MatchString(cache.content) {
		return nil, false
	}
	if m.def != nil {
		inv, ok := cache.parseSlash()
		if !ok {
			return nil, false
		}
		return inv, true
	}
	return nil, true
}

// matchConstraints 校验与命令解析无关的结构约束。
//
// kind 已由 candidateList（genericCandidates 过滤与按 kind 建索引）保证，
// 因此这里不再重复检查。
func (m *Matcher) matchConstraints(cache *matchCache) bool {
	content := cache.content
	if m.exact != "" && content != m.exact {
		return false
	}
	if m.prefixText != "" && !strings.HasPrefix(content, m.prefixText) {
		return false
	}
	if m.regex != nil && !m.regex.MatchString(content) {
		return false
	}
	return true
}

// commandInvocation 校验命令/定义约束并返回解析结果。
func (m *Matcher) commandInvocation(cache *matchCache) (*command.Invocation, bool) {
	switch {
	case m.def != nil:
		parsed, ok := cache.parseInvocation(m.prefix)
		if !ok || !m.hasName(parsed.Name) {
			return nil, false
		}
		return parsed, true
	case m.command != "":
		// OnCommand 语义保持不变：仍以 CommandFromContent 的结果为准（修复 #205）。
		if m.command != cache.command {
			return nil, false
		}
	}
	return nil, true
}

// matchRules 在已按 matcher 准备好的 handler 视图上执行规则。
// 修复 #226：规则只能看到自己的 HandlerID/Command/Args/Definition，不能看到上一个 matcher。
func (m *Matcher) matchRules(c *Context) bool {
	for _, r := range m.rules {
		if r != nil && !r(c) {
			return false
		}
	}
	return true
}

func (m *Matcher) hasName(name string) bool {
	return slices.Contains(m.names, name)
}

// ensureID 为未显式设置 ID 的 matcher 生成引擎生命周期内唯一的标识。
//
// 修复 #282：旧实现用当前 matcher 数量作为序号，RemoveGroup 缩短切片后重新
// 注册同名命令会复用存活 matcher 的 ID（effect.ID/DedupKey 冲突）。这里改用
// Engine 的单调计数器，序号在引擎整个生命周期内只增不减。
func (m *Matcher) ensureID(seq uint64) {
	if m.id == "" {
		name := m.command
		if m.def != nil {
			name = m.def.Name
		}
		m.id = string(m.kind) + "/" + name + "/" + strconv.FormatUint(seq, 10)
	}
}

// matchCache 在单次 Process 内缓存正文/命令解析，避免每个 matcher 重复解析。
type matchCache struct {
	content string
	// command 是 CommandFromContent 的结果，保持 OnCommand 的既有匹配语义，
	// 同时作为 OnCommand 索引键（修复 #205 后与 Definition 索引键分离）。
	command string
	// slashState 0=未解析, 1=成功, 2=失败；默认前缀 "/" 的解析结果单独保存，
	// 避免为每条事件创建 map 或重复解析。
	slashState uint8
	slashInv   *command.Invocation
	// parsed 只缓存非默认前缀（自定义/无前缀 Definition）的解析结果。
	parsed map[string]*command.Invocation
}

var matchCachePool = sync.Pool{
	New: func() any {
		return &matchCache{}
	},
}

func acquireMatchCache(ev event.Event) *matchCache {
	content := event.Content(ev)
	c := matchCachePool.Get().(*matchCache)
	c.content = content
	c.command = event.CommandFromContent(content)
	return c
}

func releaseMatchCache(c *matchCache) {
	if c == nil {
		return
	}
	c.content = ""
	c.command = ""
	c.slashState = 0
	c.slashInv = nil
	if c.parsed != nil {
		clear(c.parsed)
	}
	matchCachePool.Put(c)
}

// parseSlash 解析并缓存默认前缀 "/" 的命令；返回的指针在事件结束后仍稳定，
// 可被 handler 保留的 Context 安全引用。
func (c *matchCache) parseSlash() (*command.Invocation, bool) {
	switch c.slashState {
	case 1:
		return c.slashInv, true
	case 2:
		return nil, false
	}
	parsed, ok := command.Parse(c.content, "/")
	if !ok {
		c.slashState = 2
		return nil, false
	}
	inv := &parsed
	c.slashState = 1
	c.slashInv = inv
	return inv, true
}

// parseInvocation 返回指定前缀的解析结果（指针稳定，供 Context 保留）。
func (c *matchCache) parseInvocation(prefix string) (*command.Invocation, bool) {
	if prefix == "/" {
		return c.parseSlash()
	}
	if c.parsed != nil {
		if inv, ok := c.parsed[prefix]; ok {
			return inv, inv != nil
		}
	}
	parsed, ok := command.Parse(c.content, prefix)
	if c.parsed == nil {
		c.parsed = make(map[string]*command.Invocation, 2)
	}
	if !ok {
		c.parsed[prefix] = nil
		return nil, false
	}
	inv := &parsed
	c.parsed[prefix] = inv
	return inv, true
}
