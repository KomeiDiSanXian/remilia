package engine

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/command"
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

// TestExplicitGroupPreservesScopedRegistrationKey 覆盖 #531：显式 .Group()
// 只修改公开 MatcherGroup 标签，不能覆盖 Host 绑定的隔离注册键。
func TestExplicitGroupPreservesScopedRegistrationKey(t *testing.T) {
	e := New()
	view := e.BeginScopedRegistration("host-1/customcommands", "customcommands")
	hits := 0
	labels := make([]string, 0, 2)
	m := view.OnDefinition(event.KindGroupMessage, command.Definition{Name: "greet"}).
		ID("customcommands/group_message/greet").
		Group("customcommands").
		Handle(func(c *Context) error {
			hits++
			labels = append(labels, c.MatcherGroup())
			return nil
		})
	if m.group != "customcommands" || m.groupKey != "host-1/customcommands" ||
		m.groupEpoch == 0 || !m.groupBound {
		t.Fatalf("matcher binding = group:%q key:%q epoch:%d bound:%v",
			m.group, m.groupKey, m.groupEpoch, m.groupBound)
	}
	if err := e.Process(context.Background(), commandEvent("/greet")); err != nil {
		t.Fatalf("process greet: %v", err)
	}
	if hits != 1 || len(labels) != 1 || labels[0] != "customcommands" {
		t.Fatalf("first match = hits:%d labels:%v", hits, labels)
	}
	// 公开标签不是注册键：按标签清理不得移除该 matcher。
	if removed := e.RemoveGroup("customcommands"); removed != 0 {
		t.Fatalf("RemoveGroup(public label) = %d, want 0", removed)
	}
	if err := e.Process(context.Background(), commandEvent("/greet")); err != nil {
		t.Fatalf("process greet after public cleanup: %v", err)
	}
	if hits != 2 {
		t.Fatalf("matcher removed by public label cleanup: hits=%d", hits)
	}
	// 只有 Host 隔离键才能移除它。
	if removed := e.RemoveGroup("host-1/customcommands"); removed != 1 {
		t.Fatalf("RemoveGroup(scoped key) = %d, want 1", removed)
	}
	if err := e.Process(context.Background(), commandEvent("/greet")); err != nil {
		t.Fatalf("process greet after scoped cleanup: %v", err)
	}
	if hits != 2 {
		t.Fatalf("matcher survived scoped cleanup: hits=%d", hits)
	}
}

// TestExplicitGroupScopedEpochIsolation 覆盖 #531/#281：显式分组不能绕过
// 关闭/重开与失败原地重载回滚后的代次校验。
func TestExplicitGroupScopedEpochIsolation(t *testing.T) {
	t.Run("closed_then_reopened", func(t *testing.T) {
		e := New()
		view := e.BeginScopedRegistration("host-1/p", "p")
		stale := view.OnCommand(event.KindGroupMessage, "stale").ID("stale").Group("p")
		lateClosed := view.OnCommand(event.KindGroupMessage, "late").ID("late").Group("p")
		e.CloseRegistrationGroup("host-1/p")
		lateClosed.Handle(func(*Context) error { return nil })
		freshView := e.BeginScopedRegistration("host-1/p", "p")
		stale.Handle(func(*Context) error { return nil })
		freshHits := 0
		freshView.OnCommand(event.KindGroupMessage, "fresh").ID("fresh").Group("p").
			Handle(func(*Context) error { freshHits++; return nil })

		for _, name := range []string{"/stale", "/late", "/fresh"} {
			if err := e.Process(context.Background(), commandEvent(name)); err != nil {
				t.Fatalf("process %s: %v", name, err)
			}
		}
		state := e.state.Load().(*engineState)
		if len(state.matchers) != 1 || state.matchers[0].id != "fresh" || freshHits != 1 {
			t.Fatalf("matchers = %d hits=%d, want only fresh", len(state.matchers), freshHits)
		}
	})

	t.Run("failed_inplace_reload_rollback", func(t *testing.T) {
		e := New()
		view := e.BeginScopedRegistration("host-1/p", "p")
		keepHits := 0
		view.OnCommand(event.KindGroupMessage, "keep").ID("keep").Group("p").
			Handle(func(*Context) error { keepHits++; return nil })

		reloadView := e.BeginScopedRegistration("host-1/p", "p")
		late := reloadView.OnCommand(event.KindGroupMessage, "late").ID("late").Group("p")
		reloadView.OnCommand(event.KindGroupMessage, "leaked").ID("leaked").Group("p").
			Handle(func(*Context) error { return nil })
		if removed := e.RollbackRegistrationGroup("host-1/p"); removed != 1 {
			t.Fatalf("RollbackRegistrationGroup = %d, want 1", removed)
		}
		late.Handle(func(*Context) error { return nil })

		for _, name := range []string{"/keep", "/late", "/leaked"} {
			if err := e.Process(context.Background(), commandEvent(name)); err != nil {
				t.Fatalf("process %s: %v", name, err)
			}
		}
		state := e.state.Load().(*engineState)
		if len(state.matchers) != 1 || state.matchers[0].id != "keep" || keepHits != 1 {
			t.Fatalf("matchers = %d keep hits=%d, want only keep", len(state.matchers), keepHits)
		}
	})
}

// TestPlainEngineExplicitGroupUpdatesRegistrationKey 确认独立 Engine（非 Host
// 绑定）的 .Group() 行为保持兼容：公开标签和注册键都随最终标签变化。
func TestPlainEngineExplicitGroupUpdatesRegistrationKey(t *testing.T) {
	e := New()
	hits := 0
	m := e.OnCommand(event.KindGroupMessage, "plain").
		ID("plain").
		Group("first").
		Group("second").
		Handle(func(*Context) error { hits++; return nil })
	if m.group != "second" || m.groupKey != "second" {
		t.Fatalf("plain matcher group/key = %q/%q, want second/second", m.group, m.groupKey)
	}
	if err := e.Process(context.Background(), commandEvent("/plain")); err != nil {
		t.Fatalf("process plain: %v", err)
	}
	if hits != 1 {
		t.Fatalf("plain hits = %d, want 1", hits)
	}
	if removed := e.RemoveGroup("second"); removed != 1 {
		t.Fatalf("RemoveGroup(second) = %d, want 1", removed)
	}
	if err := e.Process(context.Background(), commandEvent("/plain")); err != nil {
		t.Fatalf("process plain after remove: %v", err)
	}
	if hits != 1 {
		t.Fatalf("plain matcher survived remove: hits=%d", hits)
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
