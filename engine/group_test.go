package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestDisableEnableGroupAcrossKinds(t *testing.T) {
	e := New()
	var hits []string

	e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "gcmd"}).
		ID("g/cmd").
		Group("g").
		Handle(func(*Context) error {
			hits = append(hits, "command")
			return nil
		})
	e.OnText(event.KindGroupMessage, "keyword").
		ID("g/keyword").
		Group("g").
		Handle(func(*Context) error {
			hits = append(hits, "keyword")
			return nil
		})
	e.On(event.KindGroupMessage,
		func(c *Context) bool { return event.Content(c.Event()) == "event-hit" }).
		ID("g/event").
		Group("g").
		Handle(func(*Context) error {
			hits = append(hits, "event")
			return nil
		})
	e.OnCommand(event.KindGroupMessage, "control").
		ID("control").
		Group("control").
		Handle(func(*Context) error {
			hits = append(hits, "control")
			return nil
		})

	run := func(text string) []string {
		hits = nil
		if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, text)); err != nil {
			t.Fatalf("Process %q: %v", text, err)
		}
		return append([]string(nil), hits...)
	}

	for _, tc := range []struct {
		text string
		want string
	}{
		{"/gcmd", "command"},
		{"keyword", "keyword"},
		{"event-hit", "event"},
		{"/control", "control"},
	} {
		got := run(tc.text)
		if len(got) != 1 || got[0] != tc.want {
			t.Fatalf("%q hits = %v, want %s", tc.text, got, tc.want)
		}
	}

	if err := e.DisableGroup("g"); err != nil {
		t.Fatalf("DisableGroup: %v", err)
	}
	if !e.GroupDisabled("g") {
		t.Fatal("GroupDisabled(g) = false")
	}
	for _, text := range []string{"/gcmd", "keyword", "event-hit"} {
		if got := run(text); len(got) != 0 {
			t.Fatalf("%q ran while group disabled: %v", text, got)
		}
	}
	if got := run("/control"); len(got) != 1 || got[0] != "control" {
		t.Fatalf("other group affected: %v", got)
	}
	for _, info := range e.Commands() {
		if info.Name == "gcmd" {
			t.Fatalf("disabled group command still listed: %+v", info)
		}
	}

	// 重新启用不需要重新注册。
	if err := e.EnableGroup("g"); err != nil {
		t.Fatalf("EnableGroup: %v", err)
	}
	if e.GroupDisabled("g") {
		t.Fatal("GroupDisabled(g) = true after enable")
	}
	for _, tc := range []struct {
		text string
		want string
	}{
		{"/gcmd", "command"},
		{"keyword", "keyword"},
		{"event-hit", "event"},
	} {
		got := run(tc.text)
		if len(got) != 1 || got[0] != tc.want {
			t.Fatalf("%q hits after enable = %v, want %s", tc.text, got, tc.want)
		}
	}
}

func TestDisabledGroupDoesNotBlock(t *testing.T) {
	e := New()
	var hits []string
	e.On(event.KindGroupMessage, func(*Context) bool { return true }).
		ID("blocker").
		Group("g").
		Block().
		Handle(func(*Context) error {
			hits = append(hits, "blocker")
			return nil
		})
	e.OnCommand(event.KindGroupMessage, "ping").
		ID("ping").
		Handle(func(*Context) error {
			hits = append(hits, "ping")
			return nil
		})

	if err := e.DisableGroup("g"); err != nil {
		t.Fatalf("DisableGroup: %v", err)
	}
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(hits) != 1 || hits[0] != "ping" {
		t.Fatalf("hits = %v, want ping only", hits)
	}

	// 重新启用后 Block 立即恢复。
	if err := e.EnableGroup("g"); err != nil {
		t.Fatalf("EnableGroup: %v", err)
	}
	hits = nil
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(hits) != 1 || hits[0] != "blocker" {
		t.Fatalf("hits = %v, want blocker only", hits)
	}
}

func TestRegisterIntoDisabledGroupStaysDisabled(t *testing.T) {
	e := New()
	if err := e.DisableGroup("late"); err != nil {
		t.Fatalf("DisableGroup: %v", err)
	}
	var calls int
	e.OnCommand(event.KindGroupMessage, "late").
		ID("late").
		Group("late").
		Handle(func(*Context) error {
			calls++
			return nil
		})
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/late")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if calls != 0 {
		t.Fatal("matcher registered into disabled group ran")
	}
	if err := e.EnableGroup("late"); err != nil {
		t.Fatalf("EnableGroup: %v", err)
	}
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/late")); err != nil {
		t.Fatalf("Process after enable: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestGroupToggleErrorsAndUnknownGroups(t *testing.T) {
	e := New()
	if err := e.DisableGroup(""); !errors.Is(err, ErrGroupNameEmpty) {
		t.Fatalf("DisableGroup(\"\") = %v", err)
	}
	if err := e.EnableGroup(""); !errors.Is(err, ErrGroupNameEmpty) {
		t.Fatalf("EnableGroup(\"\") = %v", err)
	}
	if e.GroupDisabled("") {
		t.Fatal("empty group reported disabled")
	}

	// 未知分组：停用/启用都是幂等的成功操作。
	if err := e.DisableGroup("missing"); err != nil {
		t.Fatalf("DisableGroup(missing): %v", err)
	}
	if !e.GroupDisabled("missing") {
		t.Fatal("missing group not recorded")
	}
	if err := e.DisableGroup("missing"); err != nil {
		t.Fatalf("DisableGroup(missing) twice: %v", err)
	}
	if err := e.EnableGroup("missing"); err != nil {
		t.Fatalf("EnableGroup(missing): %v", err)
	}
	if e.GroupDisabled("missing") {
		t.Fatal("missing group still disabled")
	}
}

func TestRemoveGroupStillRemovesWhileDisabled(t *testing.T) {
	e := New()
	var calls int
	e.OnCommand(event.KindGroupMessage, "gone").
		ID("gone").
		Group("g").
		Handle(func(*Context) error {
			calls++
			return nil
		})
	if err := e.DisableGroup("g"); err != nil {
		t.Fatalf("DisableGroup: %v", err)
	}
	if removed := e.RemoveGroup("g"); removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if !e.GroupDisabled("g") {
		t.Fatal("RemoveGroup should not clear explicit disable state")
	}
	if err := e.EnableGroup("g"); err != nil {
		t.Fatalf("EnableGroup: %v", err)
	}
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/gone")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if calls != 0 {
		t.Fatal("removed matcher ran")
	}
}
