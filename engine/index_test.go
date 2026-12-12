package engine

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// 命令索引必须与全量扫描保持完全一致的执行顺序：priority 优先，
// 同 priority 按注册顺序，generic 与 command 交错时也一样。
func TestCommandIndexPreservesPriorityAndOrder(t *testing.T) {
	e := New()
	var got []string
	add := func(id string, priority int, commandName string) {
		m := e.On(event.KindGroupMessage, func(*Context) bool { return true })
		if commandName != "" {
			m = e.OnCommand(event.KindGroupMessage, commandName)
		}
		m.ID(id).Priority(priority).Handle(func(*Context) error {
			got = append(got, id)
			return nil
		})
	}
	add("generic-p0", 0, "")
	add("cmd-p0", 0, "ping")
	add("generic-p5", 5, "")
	add("cmd-p10", 10, "ping")

	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	want := []string{"generic-p0", "cmd-p0", "generic-p5", "cmd-p10"}
	if len(got) != len(want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

func TestCommandIndexDefinitionAliasesAndAllKinds(t *testing.T) {
	e := New()
	var got []string
	e.OnDefinition(event.KindGroupMessage, command.Definition{
		Name:    "help",
		Aliases: []string{"h", "?"},
	}).ID("help").Handle(func(*Context) error {
		got = append(got, "help")
		return nil
	})
	e.OnDefinition("", command.Definition{Name: "about"}).ID("about").Handle(func(c *Context) error {
		got = append(got, "about:"+c.Command())
		return nil
	})

	for _, text := range []string{"/help", "/h", "/?", "/about"} {
		got = nil
		if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, text)); err != nil {
			t.Fatalf("Process %q: %v", text, err)
		}
		if len(got) != 1 {
			t.Fatalf("%q ran %v, want exactly one handler", text, got)
		}
	}
}

func TestCommandDefinitionNoPrefix(t *testing.T) {
	e := New()
	called := false
	e.OnDefinition(event.KindGroupMessage, command.Definition{
		Name:   "hello",
		Prefix: "-",
	}).ID("hello-noprefix").Handle(func(*Context) error {
		called = true
		return nil
	})
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "hello world")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !called {
		t.Fatal("no-prefix definition did not match")
	}
}

func TestCommandIndexCustomPrefixUsesGenericPath(t *testing.T) {
	e := New()
	called := false
	e.OnDefinition(event.KindGroupMessage, command.Definition{
		Name:   "hello",
		Prefix: "!",
	}).ID("hello").Handle(func(*Context) error {
		called = true
		return nil
	})
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "!hello world")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !called {
		t.Fatal("custom-prefix definition did not match")
	}
}

func TestCommandIndexMissAndBlock(t *testing.T) {
	e := New()
	blocked := false
	e.OnCommand(event.KindGroupMessage, "ping").ID("ping").Priority(0).Block().Handle(func(*Context) error { return nil })
	e.On(event.KindGroupMessage, func(*Context) bool { return true }).ID("after").Handle(func(*Context) error {
		blocked = true
		return nil
	})
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/other")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !blocked {
		t.Fatal("non-matching command unexpectedly blocked generic matchers")
	}
	blocked = false
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if blocked {
		t.Fatal("blocking command did not stop later generic matchers")
	}
}

func TestCommandIndexRemoveGroup(t *testing.T) {
	e := New()
	called := false
	e.OnCommand(event.KindGroupMessage, "ping").Group("g").Handle(func(*Context) error {
		called = true
		return nil
	})
	if removed := e.RemoveGroup("g"); removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if called {
		t.Fatal("removed matcher still ran")
	}
}
