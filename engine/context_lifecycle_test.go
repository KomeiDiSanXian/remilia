package engine

import (
	"context"
	"testing"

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
