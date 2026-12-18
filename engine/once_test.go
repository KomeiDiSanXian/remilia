package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestOnceMatcherRunsExactlyOnce(t *testing.T) {
	e := New()
	calls := 0
	e.OnCommand(event.KindGroupMessage, "once").
		ID("once").
		Once().
		Handle(func(*Context) error {
			calls++
			return nil
		})

	for i := range 3 {
		if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/once")); err != nil {
			t.Fatalf("Process %d: %v", i, err)
		}
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if got := len(e.Commands()); got != 0 {
		t.Fatalf("one-shot matcher still listed: %d commands", got)
	}
}

func TestOnceMatcherPriorityBlockAndMiddleware(t *testing.T) {
	e := New()
	var (
		order []string
		mwHit int
	)
	e.Use(func(next Handler) Handler {
		return func(c *Context) error {
			mwHit++
			return next(c)
		}
	})
	e.On(event.KindGroupMessage, func(*Context) bool { return true }).
		ID("before").
		Priority(0).
		Handle(func(*Context) error {
			order = append(order, "before")
			return nil
		})
	e.OnCommand(event.KindGroupMessage, "go").
		ID("once").
		Priority(1).
		Block().
		Once().
		Handle(func(*Context) error {
			order = append(order, "once")
			return nil
		})
	e.OnCommand(event.KindGroupMessage, "go").
		ID("after").
		Priority(2).
		Handle(func(*Context) error {
			order = append(order, "after")
			return nil
		})

	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/go")); err != nil {
		t.Fatalf("Process first: %v", err)
	}
	want := []string{"before", "once"}
	if len(order) != len(want) || order[0] != want[0] || order[1] != want[1] {
		t.Fatalf("first order = %v, want %v", order, want)
	}
	if mwHit != 2 {
		t.Fatalf("middleware hits = %d, want 2", mwHit)
	}

	order = nil
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/go")); err != nil {
		t.Fatalf("Process second: %v", err)
	}
	if len(order) != 2 || order[0] != "before" || order[1] != "after" {
		t.Fatalf("second order = %v, want before,after", order)
	}
}

// 修复 #363：一次性 matcher 只能在中间件链真正调用 next 到达 handler 时消费；
// 全局或 per-matcher 短路中间件返回 nil 时不得消耗 Once。
func TestOnceMatcherNotConsumedByShortCircuitMiddleware(t *testing.T) {
	for _, tc := range []struct {
		name       string
		perMatcher bool
	}{
		{name: "global"},
		{name: "per-matcher", perMatcher: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			var blocked atomic.Bool
			blocked.Store(true)
			mw := func(next Handler) Handler {
				return func(c *Context) error {
					if blocked.Load() {
						return nil
					}
					return next(c)
				}
			}
			var calls atomic.Int32
			m := e.OnCommand(event.KindGroupMessage, "confirm").
				ID("confirm").
				Once()
			if tc.perMatcher {
				m.Use(mw)
			} else {
				e.Use(mw)
			}
			m.Handle(func(*Context) error {
				calls.Add(1)
				return nil
			})

			if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/confirm")); err != nil {
				t.Fatalf("Process short-circuited: %v", err)
			}
			if got := calls.Load(); got != 0 {
				t.Fatalf("handler ran despite short-circuit: %d", got)
			}
			if got := len(e.Commands()); got != 1 {
				t.Fatalf("one-shot consumed by short-circuit middleware: commands=%d", got)
			}

			blocked.Store(false)
			if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/confirm")); err != nil {
				t.Fatalf("Process handler: %v", err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("handler calls = %d, want 1", got)
			}
			if got := len(e.Commands()); got != 0 {
				t.Fatalf("one-shot matcher still listed after invocation: %d", got)
			}

			if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/confirm")); err != nil {
				t.Fatalf("Process after consumed: %v", err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("one-shot handler ran again: %d", got)
			}
		})
	}
}

// 修复 #363：claim 移到中间件链最内层后仍必须是原子的：并发事件中只有一个
// 能进入 handler，其余事件不能重复执行。
func TestOnceMatcherConcurrentProcessWithMiddlewareRunsOnce(t *testing.T) {
	e := New()
	e.Use(func(next Handler) Handler {
		return func(c *Context) error { return next(c) }
	})
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	e.OnCommand(event.KindGroupMessage, "race").
		ID("race").
		Once().
		Handle(func(*Context) error {
			calls.Add(1)
			close(started)
			<-release
			return nil
		})

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- e.Process(context.Background(), testEvent(event.KindGroupMessage, "/race"))
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- e.Process(context.Background(), testEvent(event.KindGroupMessage, "/race"))
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second Process: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second Process did not finish while first handler blocked")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls while first handler running = %d, want 1", got)
	}

	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first Process: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}
	if got := len(e.Commands()); got != 0 {
		t.Fatalf("one-shot matcher still listed: %d", got)
	}
}

func TestOnceMatcherNotConsumedByFailedRulesOrDenied(t *testing.T) {
	e := New()
	var calls int
	e.On(event.KindGroupMessage,
		func(c *Context) bool { return event.Content(c.Event()) == "!confirm yes" }).
		ID("confirm").
		Once().
		Handle(func(*Context) error {
			calls++
			return nil
		})

	for _, text := range []string{"!confirm no", "!confirm later"} {
		if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, text)); err != nil {
			t.Fatalf("Process %q: %v", text, err)
		}
	}
	if calls != 0 {
		t.Fatalf("handler ran before rules matched: %d", calls)
	}
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "!confirm yes")); err != nil {
		t.Fatalf("Process yes: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}

	// 权限不足且没有 OnDenied 时不消耗一次性机会。
	denied := New()
	var deniedCalls int
	denied.OnCommand(event.KindGroupMessage, "secret").
		ID("secret").
		Once().
		Permissions("admin").
		Handle(func(*Context) error {
			deniedCalls++
			return nil
		})
	if err := denied.Process(context.Background(), testEvent(event.KindGroupMessage, "/secret")); err != nil {
		t.Fatalf("Process denied: %v", err)
	}
	if deniedCalls != 0 {
		t.Fatal("denied handler ran")
	}
	denied.SetAuthorizer(stubAuthorizer{allow: map[string]bool{"admin": true}})
	if err := denied.Process(context.Background(), testEvent(event.KindGroupMessage, "/secret")); err != nil {
		t.Fatalf("Process authorized: %v", err)
	}
	if deniedCalls != 1 {
		t.Fatalf("deniedCalls = %d, want 1", deniedCalls)
	}
}

func TestOnceMatcherConcurrentProcessRunsOnce(t *testing.T) {
	e := New()
	var calls atomic.Int32
	e.OnCommand(event.KindGroupMessage, "race").
		ID("race").
		Once().
		Handle(func(*Context) error {
			calls.Add(1)
			return nil
		})

	const goroutines = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for range goroutines {
		go func() {
			defer wg.Done()
			<-start
			if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/race")); err != nil {
				t.Errorf("Process: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}
	if got := len(e.Commands()); got != 0 {
		t.Fatalf("one-shot matcher still listed after concurrent run: %d", got)
	}
}

func TestOnceMatcherRespectsGroupDisable(t *testing.T) {
	e := New()
	var calls int
	e.OnCommand(event.KindGroupMessage, "wizard").
		ID("wizard").
		Group("wizard").
		Once().
		Handle(func(*Context) error {
			calls++
			return nil
		})
	if err := e.DisableGroup("wizard"); err != nil {
		t.Fatalf("DisableGroup: %v", err)
	}
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/wizard")); err != nil {
		t.Fatalf("Process disabled: %v", err)
	}
	if calls != 0 {
		t.Fatalf("disabled one-shot ran: %d", calls)
	}
	if err := e.EnableGroup("wizard"); err != nil {
		t.Fatalf("EnableGroup: %v", err)
	}
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/wizard")); err != nil {
		t.Fatalf("Process enabled: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/wizard")); err != nil {
		t.Fatalf("Process again: %v", err)
	}
	if calls != 1 {
		t.Fatalf("one-shot ran again after disable/enable: %d", calls)
	}
}

func TestTTLMatcherExpiresWithInjectedClock(t *testing.T) {
	e := New()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	e.setClock(func() time.Time { return now })

	var calls int
	e.OnCommand(event.KindGroupMessage, "temporary").
		ID("ttl").
		TTL(time.Minute).
		Handle(func(*Context) error {
			calls++
			return nil
		})

	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/temporary")); err != nil {
		t.Fatalf("Process before expiry: %v", err)
	}
	now = now.Add(30 * time.Second)
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/temporary")); err != nil {
		t.Fatalf("Process before deadline: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls before deadline = %d, want 2", calls)
	}

	now = now.Add(31 * time.Second)
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/temporary")); err != nil {
		t.Fatalf("Process after expiry: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expired TTL matcher ran: %d", calls)
	}
	if got := len(e.Commands()); got != 0 {
		t.Fatalf("expired matcher still listed: %d", got)
	}
	if got := len(e.state.Load().(*engineState).temps); got != 0 {
		t.Fatalf("expired matcher still tracked: %d", got)
	}
}

// TTL matcher 必须在没有再次命中自身的情况下也被回收，否则长期运行会泄漏。
func TestTTLMatcherPrunedWithoutMatchingEvent(t *testing.T) {
	e := New()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	e.setClock(func() time.Time { return now })

	e.OnCommand(event.KindGroupMessage, "soon").
		ID("soon").
		TTL(time.Second).
		Handle(func(*Context) error { return nil })

	now = now.Add(2 * time.Second)
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/other")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	state := e.state.Load().(*engineState)
	if len(state.matchers) != 0 {
		t.Fatalf("matchers = %d, want 0", len(state.matchers))
	}
	if len(state.temps) != 0 {
		t.Fatalf("temps = %d, want 0", len(state.temps))
	}
	if got := len(e.Commands()); got != 0 {
		t.Fatalf("commands = %d, want 0", got)
	}
}

func TestTTLAndOnceCompose(t *testing.T) {
	e := New()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	e.setClock(func() time.Time { return now })

	var calls int
	e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "both"}).
		ID("both").
		TTL(time.Hour).
		Once().
		Handle(func(*Context) error {
			calls++
			return nil
		})

	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/both")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if got := len(e.state.Load().(*engineState).temps); got != 0 {
		t.Fatalf("already-fired once matcher still tracked: %d", got)
	}
}
