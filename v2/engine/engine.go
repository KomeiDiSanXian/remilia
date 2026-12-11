package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"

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

type engineState struct {
	matchers    []*Matcher
	middlewares []Middleware
}

// Engine 是一个纯同步的 matcher 路由/执行器。
type Engine struct {
	state atomic.Value // *engineState
	write sync.Mutex
}

// New 创建引擎。
func New() *Engine {
	e := &Engine{}
	e.state.Store(&engineState{})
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

// Use 追加全局中间件。
func (e *Engine) Use(mw ...Middleware) *Engine {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	next := &engineState{
		matchers:    cur.matchers,
		middlewares: append(append([]Middleware(nil), cur.middlewares...), mw...),
	}
	e.state.Store(next)
	return e
}

func (e *Engine) register(m *Matcher) {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	matchers := append([]*Matcher(nil), cur.matchers...)
	m.ensureID(len(matchers))
	matchers = append(matchers, m)
	sort.SliceStable(matchers, func(i, j int) bool {
		return matchers[i].priority < matchers[j].priority
	})
	e.state.Store(&engineState{matchers: matchers, middlewares: cur.middlewares})
}

// Process 同步执行所有命中的 matcher。
func (e *Engine) Process(ctx context.Context, ev event.Event) error {
	state := e.state.Load().(*engineState)
	base := NewContext(ctx, ev, emitterFromContext(ctx))
	var errs []error
	for _, m := range state.matchers {
		if m.handler == nil || !m.match(base) {
			continue
		}
		c := base.forHandler(m.id)
		chain := compose(m.handler, state.middlewares)
		if err := invoke(c, chain); err != nil {
			var he *HandlerError
			if errors.As(err, &he) {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, &HandlerError{
				MatcherID: m.id,
				EventID:   ev.ID,
				Err:       err,
			})
		}
	}
	return errors.Join(errs...)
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
