package engine

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestMatcherStatsAndGroups713(t *testing.T) {
	e := New()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	e.SetClock(func() time.Time { return now })

	e.OnCommand(event.KindGroupMessage, "alpha").ID("alpha").Group("g1").Handle(func(*Context) error { return nil })
	e.OnCommand(event.KindGroupMessage, "beta").ID("beta").Group("g1").Once().Handle(func(*Context) error { return nil })
	e.OnCommand(event.KindGroupMessage, "timed").ID("timed").Group("g2").TTL(time.Minute).Handle(func(*Context) error { return nil })
	e.OnCommand(event.KindGroupMessage, "global").ID("global").Handle(func(*Context) error { return nil })
	e.OnCommand(event.KindGroupMessage, "stop").ID("stop").Group("g3").Block().Handle(func(*Context) error { return nil })
	e.OnCommand(event.KindGroupMessage, "offcmd").ID("offcmd").Group("off").Handle(func(*Context) error { return nil })
	if err := e.DisableGroup("off"); err != nil {
		t.Fatalf("DisableGroup(off): %v", err)
	}
	if err := e.DisableGroup("empty"); err != nil {
		t.Fatalf("DisableGroup(empty): %v", err)
	}

	stats := e.MatcherStats()
	want := MatcherStats{
		Total: 6, Active: 5, Global: 1, Grouped: 5, Groups: 5,
		Temp: 2, Once: 1, TTL: 1, Block: 1, DisabledGroups: 2, GlobalBlock: false,
	}
	if stats != want {
		t.Fatalf("MatcherStats() = %+v, want %+v", stats, want)
	}

	groups := e.MatcherGroups()
	wantGroups := []MatcherGroupInfo{
		{Name: "empty", Matchers: 0, Temp: 0, Enabled: false},
		{Name: "g1", Matchers: 2, Temp: 1, Enabled: true},
		{Name: "g2", Matchers: 1, Temp: 1, Enabled: true},
		{Name: "g3", Matchers: 1, Temp: 0, Enabled: true},
		{Name: "off", Matchers: 1, Temp: 0, Enabled: false},
	}
	if !slices.Equal(groups, wantGroups) {
		t.Fatalf("MatcherGroups() = %+v, want %+v", groups, wantGroups)
	}

	commands := e.Commands()
	names := make([]string, 0, len(commands))
	for _, cmd := range commands {
		names = append(names, cmd.Name)
		if cmd.Name == "alpha" && cmd.Group != "g1" {
			t.Fatalf("alpha group = %q, want g1", cmd.Group)
		}
		if cmd.Name == "global" && cmd.Group != "" {
			t.Fatalf("global group = %q, want empty", cmd.Group)
		}
	}
	if !slices.Equal(names, []string{"alpha", "beta", "global", "stop", "timed"}) {
		t.Fatalf("Commands() names = %v", names)
	}

	// 过期 TTL matcher 不再计入统计/分组/命令列表。
	now = now.Add(2 * time.Minute)
	stats = e.MatcherStats()
	want = MatcherStats{
		Total: 5, Active: 4, Global: 1, Grouped: 4, Groups: 4,
		Temp: 1, Once: 1, TTL: 0, Block: 1, DisabledGroups: 2, GlobalBlock: false,
	}
	if stats != want {
		t.Fatalf("MatcherStats() after expiry = %+v, want %+v", stats, want)
	}
	for _, group := range e.MatcherGroups() {
		if group.Name == "g2" {
			t.Fatalf("expired group g2 still listed: %+v", group)
		}
	}
	for _, cmd := range e.Commands() {
		if cmd.Name == "timed" {
			t.Fatalf("expired command still listed: %+v", cmd)
		}
	}
}

type denyAllAuthorizer713 struct{}

func (denyAllAuthorizer713) Authorize(context.Context, event.Event, ...string) bool { return false }

func TestGlobalBlockDispatch713(t *testing.T) {
	e := New()
	var hits []string
	e.OnCommand(event.KindGroupMessage, "ping").ID("first").Priority(0).Handle(func(*Context) error {
		hits = append(hits, "first")
		return nil
	})
	e.OnCommand(event.KindGroupMessage, "ping").ID("second").Priority(1).Handle(func(*Context) error {
		hits = append(hits, "second")
		return nil
	})
	run := func() []string {
		hits = nil
		if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		return append([]string(nil), hits...)
	}

	if got := run(); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("default hits = %v, want both", got)
	}
	e.SetGlobalBlock(true)
	if !e.GlobalBlock() || !e.MatcherStats().GlobalBlock {
		t.Fatal("GlobalBlock state not enabled")
	}
	if got := run(); !slices.Equal(got, []string{"first"}) {
		t.Fatalf("global block hits = %v, want first only", got)
	}
	e.SetGlobalBlock(false)
	if e.GlobalBlock() || e.MatcherStats().GlobalBlock {
		t.Fatal("GlobalBlock state not disabled")
	}
	if got := run(); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("after disable hits = %v, want both", got)
	}
}

func TestGlobalBlockStopsOnDeniedPath713(t *testing.T) {
	e := New()
	e.SetAuthorizer(denyAllAuthorizer713{})
	var hits []string
	e.OnCommand(event.KindGroupMessage, "ping").ID("secured").Priority(0).Permissions("admin").
		OnDenied(func(*Context) error {
			hits = append(hits, "denied")
			return nil
		}).
		Handle(func(*Context) error {
			hits = append(hits, "secured")
			return nil
		})
	e.OnCommand(event.KindGroupMessage, "ping").ID("fallback").Priority(1).Handle(func(*Context) error {
		hits = append(hits, "fallback")
		return nil
	})
	e.SetGlobalBlock(true)
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !slices.Equal(hits, []string{"denied"}) {
		t.Fatalf("global block denied hits = %v, want denied only", hits)
	}
}
