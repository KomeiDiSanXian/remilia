package engine

import (
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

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
	mws        []Middleware
	block      bool
	indexed    bool
	priority   int
	order      int
	id         string
	group      string
	err        error
	chain      atomic.Pointer[matcherChain]
}

// chainFor 返回按当前 engineState 组合好的 handler 链。
// 中间件/状态未变化时复用缓存，避免每个事件重复构造闭包。
func (m *Matcher) chainFor(state *engineState) Handler {
	if cached := m.chain.Load(); cached != nil && cached.state == state {
		return cached.handler
	}
	mws := make([]Middleware, 0, len(m.mws)+len(state.middlewares))
	mws = append(mws, m.mws...)
	mws = append(mws, state.middlewares...)
	h := compose(m.handler, mws)
	m.chain.Store(&matcherChain{state: state, handler: h})
	return h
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

// Group 设置分组。
func (m *Matcher) Group(group string) *Matcher {
	m.group = group
	return m
}

// Permissions 显式设置执行所需权限（满足任一即可）。
func (m *Matcher) Permissions(permissions ...string) *Matcher {
	m.perms = append(m.perms, permissions...)
	return m
}

// Block 表示执行后停止后续 matcher（类似 v1 的 SetBlock）。
func (m *Matcher) Block() *Matcher {
	m.block = true
	return m
}

// Use 追加 per-matcher 中间件（在全局中间件之前执行）。
func (m *Matcher) Use(mw ...Middleware) *Matcher {
	m.mws = append(m.mws, mw...)
	return m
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

func (m *Matcher) match(c *Context, cache *matchCache) (*command.Invocation, bool) {
	if m.indexed {
		return m.matchIndexed(c, cache)
	}
	if m.kind != "" && m.kind != c.ev.Kind {
		return nil, false
	}
	content := cache.content
	if m.exact != "" && content != m.exact {
		return nil, false
	}
	if m.prefixText != "" && !strings.HasPrefix(content, m.prefixText) {
		return nil, false
	}
	if m.regex != nil && !m.regex.MatchString(content) {
		return nil, false
	}
	var inv *command.Invocation
	switch {
	case m.def != nil:
		parsed, ok := cache.parse(m.prefix)
		if !ok || !m.hasName(parsed.Name) {
			return nil, false
		}
		inv = &parsed
	case m.command != "":
		if m.command != cache.command {
			return nil, false
		}
	}
	for _, r := range m.rules {
		if r != nil && !r(c) {
			return nil, false
		}
	}
	return inv, true
}

// matchIndexed 处理已由命令索引确认过 kind/命令词的 matcher。
// 索引在注册阶段建立，候选列表只包含 kind 匹配且命令词命中的 matcher。
func (m *Matcher) matchIndexed(c *Context, cache *matchCache) (*command.Invocation, bool) {
	var inv *command.Invocation
	if m.def != nil {
		parsed, ok := cache.parse(m.prefix)
		if !ok || !m.hasName(parsed.Name) {
			return nil, false
		}
		inv = &parsed
	}
	for _, r := range m.rules {
		if r != nil && !r(c) {
			return nil, false
		}
	}
	return inv, true
}

func (m *Matcher) hasName(name string) bool {
	for _, candidate := range m.names {
		if candidate == name {
			return true
		}
	}
	return false
}

func (m *Matcher) ensureID(index int) {
	if m.id == "" {
		name := m.command
		if m.def != nil {
			name = m.def.Name
		}
		m.id = string(m.kind) + "/" + name + "/" + strconv.Itoa(index)
	}
}

// matchCache 在单次 Process 内缓存正文/命令解析，避免每个 matcher 重复解析。
type matchCache struct {
	content string
	command string
	parsed  map[string]*command.Invocation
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
	if c.parsed != nil {
		clear(c.parsed)
	}
	matchCachePool.Put(c)
}

func (c *matchCache) parse(prefix string) (command.Invocation, bool) {
	if inv, ok := c.parsed[prefix]; ok {
		if inv == nil {
			return command.Invocation{}, false
		}
		return *inv, true
	}
	parsed, ok := command.Parse(c.content, prefix)
	if c.parsed == nil {
		c.parsed = make(map[string]*command.Invocation, 2)
	}
	if !ok {
		c.parsed[prefix] = nil
		return command.Invocation{}, false
	}
	c.parsed[prefix] = &parsed
	return parsed, true
}
