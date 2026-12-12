package engine

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func commandEvent(text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

// TestClosedRegistrationGroupDropsLateMatchers 覆盖 #281：分组关闭后，
// 即使 matcher 在 Setup 期间创建、超时后才 Handle，也不能注册成功。
func TestClosedRegistrationGroupDropsLateMatchers(t *testing.T) {
	e := New()
	e.SetRegistrationGroup("slow")
	late := e.OnCommand(event.KindGroupMessage, "late").ID("late")
	e.CloseRegistrationGroup("slow")
	late.Handle(func(*Context) error { return nil })

	// 分组复位后创建的迟到 matcher 没有分组；fence 生效期间同样丢弃。
	e.FenceLateRegistrations("slow")
	e.SetRegistrationGroup("")
	e.OnCommand(event.KindGroupMessage, "ungrouped").ID("ungrouped").Handle(func(*Context) error { return nil })

	if err := e.Process(context.Background(), commandEvent("/late")); err != nil {
		t.Fatalf("process late: %v", err)
	}
	if err := e.Process(context.Background(), commandEvent("/ungrouped")); err != nil {
		t.Fatalf("process ungrouped: %v", err)
	}
	if got := len(e.state.Load().(*engineState).matchers); got != 0 {
		t.Fatalf("late registrations survived: %d matchers", got)
	}

	// fence 解除后，普通的运行期无分组注册仍然允许。
	e.ClearLateFence("slow")
	e.OnCommand(event.KindGroupMessage, "runtime").ID("runtime").Handle(func(*Context) error { return nil })
	if err := e.Process(context.Background(), commandEvent("/runtime")); err != nil {
		t.Fatalf("process runtime: %v", err)
	}
	if got := len(e.state.Load().(*engineState).matchers); got != 1 {
		t.Fatalf("runtime matcher not registered after fence cleared: %d", got)
	}
}

// TestReopenedGroupRejectsOldEpoch 覆盖 #281：同名插件重新 Setup 后，
// 上一次超时 Setup 的 matcher 仍必须被拒绝，不能借用新代次复活。
func TestReopenedGroupRejectsOldEpoch(t *testing.T) {
	e := New()
	e.SetRegistrationGroup("plugin")
	stale := e.OnCommand(event.KindGroupMessage, "stale").ID("stale")
	e.CloseRegistrationGroup("plugin")
	e.SetRegistrationGroup("plugin")
	stale.Handle(func(*Context) error { return nil })

	e.OnCommand(event.KindGroupMessage, "fresh").ID("fresh").Handle(func(*Context) error { return nil })
	if err := e.Process(context.Background(), commandEvent("/stale")); err != nil {
		t.Fatalf("process stale: %v", err)
	}
	if err := e.Process(context.Background(), commandEvent("/fresh")); err != nil {
		t.Fatalf("process fresh: %v", err)
	}
	state := e.state.Load().(*engineState)
	if len(state.matchers) != 1 || state.matchers[0].id != "fresh" {
		t.Fatalf("matchers = %d, want only fresh", len(state.matchers))
	}
}

// TestUseNamedReplacesMiddleware 覆盖 #281：同名全局中间件必须原位替换，
// pluginctrl reload 不能叠加读取旧状态的闭包。
func TestUseNamedReplacesMiddleware(t *testing.T) {
	e := New()
	steps := make([]string, 0, 2)
	e.UseNamed("ctrl", func(next Handler) Handler {
		return func(c *Context) error {
			steps = append(steps, "old")
			return next(c)
		}
	})
	e.UseNamed("ctrl", func(next Handler) Handler {
		return func(c *Context) error {
			steps = append(steps, "new")
			return next(c)
		}
	})
	e.OnCommand(event.KindGroupMessage, "x").ID("x").Handle(func(*Context) error { return nil })
	if err := e.Process(context.Background(), commandEvent("/x")); err != nil {
		t.Fatalf("process: %v", err)
	}
	if len(steps) != 1 || steps[0] != "new" {
		t.Fatalf("middleware steps = %v, want only new", steps)
	}
}
