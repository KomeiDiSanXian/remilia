package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// Context 是外部可见的有状态对象：插件可能把它保存到事件结束之后。
// 每个事件必须是独立对象，不能跨事件池化复用。
func TestContextIsNotReusedAcrossEvents(t *testing.T) {
	e := New()
	var seen []*Context
	e.On(event.KindGroupMessage, func(*Context) bool { return true }).
		ID("capture").
		Handle(func(c *Context) error {
			seen = append(seen, c)
			return nil
		})

	first := testEvent(event.KindGroupMessage, "first")
	first.ID = "event-1"
	second := testEvent(event.KindGroupMessage, "second")
	second.ID = "event-2"
	if err := e.Process(context.Background(), first); err != nil {
		t.Fatalf("Process first: %v", err)
	}
	if err := e.Process(context.Background(), second); err != nil {
		t.Fatalf("Process second: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("contexts = %d, want 2", len(seen))
	}
	if seen[0] == seen[1] {
		t.Fatal("engine reused the same *Context across events")
	}
	if seen[0].Event().ID != "event-1" || seen[1].Event().ID != "event-2" {
		t.Fatalf("context event mutated: first=%q second=%q", seen[0].Event().ID, seen[1].Event().ID)
	}
}

// 修复 #226：规则必须看到自己的 matcher 身份，而不是上一个 matcher 的视图。
func TestRuleSeesOwnHandlerIdentity(t *testing.T) {
	e := New()
	var seen []string
	rule := func(c *Context) bool {
		seen = append(seen, c.HandlerID()+"|"+c.Command()+"|"+strings.Join(c.Args(), ","))
		return true
	}
	e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "ping"}, rule).
		ID("first").
		Priority(0).
		Handle(func(*Context) error { return nil })
	e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "ping"}, rule).
		ID("second").
		Priority(1).
		Handle(func(*Context) error { return nil })

	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping a b")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	want := []string{"first|ping|a,b", "second|ping|a,b"}
	if len(seen) != len(want) {
		t.Fatalf("rule views = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("rule views = %v, want %v", seen, want)
		}
	}
}

// 修复 #226：handler 保留自己的 Context 时，身份字段不能被后续 matcher 改写；
// 同时 Get/Set 仍通过共享 ext 在整条事件内可见。
func TestRetainedContextKeepsHandlerIdentity(t *testing.T) {
	e := New()
	var kept []*Context
	e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "ping"}).
		ID("one").
		Priority(0).
		Handle(func(c *Context) error {
			kept = append(kept, c)
			c.Set("from", "one")
			return nil
		})
	e.On(event.KindGroupMessage, func(*Context) bool { return true }).
		ID("two").
		Priority(1).
		Handle(func(c *Context) error {
			kept = append(kept, c)
			if v, ok := c.Get("from"); !ok || v != "one" {
				t.Errorf("shared ext not visible to second handler: %v %v", v, ok)
			}
			return nil
		})

	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(kept) != 2 {
		t.Fatalf("kept = %d, want 2", len(kept))
	}
	if kept[0].HandlerID() != "one" || kept[0].Command() != "ping" {
		t.Fatalf("first retained context = %q/%q, want one/ping", kept[0].HandlerID(), kept[0].Command())
	}
	if kept[1].HandlerID() != "two" || kept[1].Command() != "" {
		t.Fatalf("second retained context = %q/%q, want two/empty", kept[1].HandlerID(), kept[1].Command())
	}
}
