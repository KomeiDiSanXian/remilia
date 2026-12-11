package engine

import (
	"strconv"
	"strings"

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
	engine   *Engine
	kind     event.Kind
	command  string
	rules    []Rule
	handler  Handler
	priority int
	id       string
	group    string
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

// Handle 设置 handler 并注册到引擎。
func (m *Matcher) Handle(h Handler) *Matcher {
	m.handler = h
	if m.engine != nil {
		m.engine.register(m)
	}
	return m
}

func (m *Matcher) match(c *Context) bool {
	if m.kind != "" && m.kind != c.ev.Kind {
		return false
	}
	if m.command != "" && m.command != event.Command(c.ev) {
		return false
	}
	for _, r := range m.rules {
		if r != nil && !r(c) {
			return false
		}
	}
	return true
}

func (m *Matcher) ensureID(index int) {
	if m.id == "" {
		m.id = string(m.kind) + "/" + m.command + "/" + strconv.Itoa(index)
	}
}

func (m *Matcher) key() string {
	return strings.Join([]string{string(m.kind), m.command, m.id}, "|")
}
