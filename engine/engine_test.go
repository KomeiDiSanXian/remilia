package engine

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type captureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (c *captureEmitter) Emit(_ context.Context, e effect.Effect) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.effects = append(c.effects, e)
	return nil
}

func (c *captureEmitter) snapshot() []effect.Effect {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]effect.Effect(nil), c.effects...)
}

func testEvent(kind event.Kind, text string) event.Event {
	return event.Event{
		ID:       "event-1",
		DedupKey: "dedup-1",
		Kind:     kind,
		Seq:      1,
		Chat:     event.Chat{ID: "chat-1"},
		Tenant:   "t",
		Platform: "p",
		Account:  "a",
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func TestProcessCommandMiddlewareAndReply(t *testing.T) {
	e := New()
	em := &captureEmitter{}
	var order []string
	e.Use(func(next Handler) Handler {
		return func(c *Context) error {
			order = append(order, "mw1")
			return next(c)
		}
	})
	e.Use(func(next Handler) Handler {
		return func(c *Context) error {
			order = append(order, "mw2")
			return next(c)
		}
	})
	e.OnCommand(event.KindGroupMessage, "ping").
		ID("test/ping").
		Handle(func(c *Context) error {
			order = append(order, "handler")
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
		})

	ctx := WithEmitter(context.Background(), em)
	if err := e.Process(ctx, testEvent(event.KindGroupMessage, "ping hello")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(order) != 3 || order[0] != "mw1" || order[1] != "mw2" || order[2] != "handler" {
		t.Fatalf("order = %v", order)
	}
	effects := em.snapshot()
	if len(effects) != 1 {
		t.Fatalf("effects = %d, want 1", len(effects))
	}
	if effects[0].ReplyTo != "dedup-1" || effects[0].Seq != 1 {
		t.Fatalf("unexpected effect: %+v", effects[0])
	}
	if effects[0].DedupKey == "" || effects[0].ShardKey == "" {
		t.Fatalf("effect missing identity: %+v", effects[0])
	}
}

func TestProcessIgnoresNonMatchingCommand(t *testing.T) {
	e := New()
	em := &captureEmitter{}
	e.OnCommand(event.KindGroupMessage, "ping").ID("ping").Handle(func(c *Context) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
	})
	if err := e.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "pong")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got := len(em.snapshot()); got != 0 {
		t.Fatalf("effects = %d, want 0", got)
	}
}

func TestRuleFailureSkipsHandler(t *testing.T) {
	e := New()
	em := &captureEmitter{}
	called := false
	e.On(event.KindGroupMessage, func(*Context) bool { return false }).ID("never").Handle(func(*Context) error {
		called = true
		return nil
	})
	if err := e.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if called {
		t.Fatal("handler should not run when rule fails")
	}
}

func TestPanicReturnsHandlerError(t *testing.T) {
	e := New()
	e.On(event.KindGroupMessage).ID("panic").Handle(func(*Context) error { panic("boom") })
	err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "ping"))
	var he *HandlerError
	if !errors.As(err, &he) {
		t.Fatalf("expected HandlerError, got %v", err)
	}
	if he.MatcherID != "panic" || he.Stack == nil {
		t.Fatalf("unexpected HandlerError: %+v", he)
	}
}

func TestEnginesAreIsolated(t *testing.T) {
	e1, e2 := New(), New()
	em := &captureEmitter{}
	e1.On(event.KindGroupMessage).ID("one").Handle(func(c *Context) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "one"})
	})
	if err := e2.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "x")); err != nil {
		t.Fatalf("Process e2: %v", err)
	}
	if got := len(em.snapshot()); got != 0 {
		t.Fatalf("e2 effects = %d, want 0", got)
	}
	if err := e1.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "x")); err != nil {
		t.Fatalf("Process e1: %v", err)
	}
	if got := len(em.snapshot()); got != 1 {
		t.Fatalf("e1 effects = %d, want 1", got)
	}
}

func TestEffectDedupStableAcrossReplay(t *testing.T) {
	run := func() []effect.Effect {
		e := New()
		em := &captureEmitter{}
		e.On(event.KindGroupMessage).ID("same-id").Handle(func(c *Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "x"})
		})
		if err := e.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "x")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		return em.snapshot()
	}
	a, b := run(), run()
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("unexpected effects: %d %d", len(a), len(b))
	}
	if a[0].DedupKey != b[0].DedupKey {
		t.Fatalf("replay dedup key changed: %q != %q", a[0].DedupKey, b[0].DedupKey)
	}
}

// 修复 #282：自动 matcher ID 必须使用引擎生命周期内单调递增的序号。
// RemoveGroup 后重新注册同名命令不能复用存活 matcher 的 ID，否则 effect.ID /
// DedupKey 会冲突，导致回复被去重或归因错误。
func TestAutoMatcherIDUniqueAfterGroupReload(t *testing.T) {
	e := New()
	reply := func(text string) Handler {
		return func(c *Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
		}
	}
	e.SetRegistrationGroup("p")
	e.OnCommand(event.KindGroupMessage, "x").Handle(reply("p1"))
	e.SetRegistrationGroup("q")
	e.OnCommand(event.KindGroupMessage, "x").Handle(reply("q1"))

	if removed := e.RemoveGroup("p"); removed != 1 {
		t.Fatalf("RemoveGroup = %d, want 1", removed)
	}
	e.SetRegistrationGroup("p")
	e.OnCommand(event.KindGroupMessage, "x").Handle(reply("p2"))

	em := &captureEmitter{}
	if err := e.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "/x")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	effects := em.snapshot()
	if len(effects) != 2 {
		t.Fatalf("effects = %d, want 2", len(effects))
	}
	if effects[0].ID == effects[1].ID {
		t.Fatalf("auto matcher IDs collide: %q", effects[0].ID)
	}
	if effects[0].DedupKey == effects[1].DedupKey {
		t.Fatalf("effect dedup keys collide: %q", effects[0].DedupKey)
	}

	seen := make(map[string]bool)
	for _, info := range e.Commands() {
		if seen[info.MatcherID] {
			t.Fatalf("duplicate matcher ID %q in Commands()", info.MatcherID)
		}
		seen[info.MatcherID] = true
	}
}

// #231：回放报告依赖 matcher 命中观察器；denied 回调也算一次执行。
func TestProcessMatchObserver(t *testing.T) {
	e := New()
	em := &captureEmitter{}
	e.OnCommand(event.KindGroupMessage, "ping").ID("ping/group").Handle(func(c *Context) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
	})
	e.OnCommand(event.KindGroupMessage, "secret").ID("secret/group").Permissions("admin").
		OnDenied(func(*Context) error { return nil }).
		Handle(func(*Context) error { return nil })

	var got []MatchInfo
	ctx := WithMatchObserver(WithEmitter(context.Background(), em), func(info MatchInfo) {
		got = append(got, info)
	})
	if err := e.Process(ctx, testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process ping: %v", err)
	}
	if err := e.Process(ctx, testEvent(event.KindGroupMessage, "/secret")); err != nil {
		t.Fatalf("Process secret: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("matched = %d, want 2 (%+v)", len(got), got)
	}
	if got[0].MatcherID != "ping/group" || got[0].Denied {
		t.Fatalf("ping match = %+v", got[0])
	}
	if got[1].MatcherID != "secret/group" || !got[1].Denied {
		t.Fatalf("secret match = %+v", got[1])
	}
}
