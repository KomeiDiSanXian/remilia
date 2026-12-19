package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type stubAuthorizer struct {
	allow map[string]bool
}

func (s stubAuthorizer) Authorize(_ context.Context, _ event.Event, perms ...string) bool {
	for _, p := range perms {
		if s.allow[p] {
			return true
		}
	}
	return false
}

func TestDefinitionAliasArgsAndHelp(t *testing.T) {
	e := New()
	var got command.Invocation
	e.OnDefinition(event.KindGroupMessage, command.Definition{
		Name:        "ban",
		Aliases:     []string{"b"},
		Usage:       "/ban <user> [reason]",
		Summary:     "ban a user",
		Category:    "admin",
		Permissions: []string{"admin"},
	}).
		ID("mod/ban").
		Handle(func(c *Context) error {
			var ok bool
			got, ok = c.Invocation()
			if !ok {
				t.Error("missing invocation")
			}
			return nil
		})

	ctx := context.Background()
	if err := e.Process(ctx, testEvent(event.KindGroupMessage, "/b alice --reason=spam")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	// 无 authorizer 时权限命令应被拒绝。
	if got.Name != "" {
		t.Fatalf("unauthorized command executed: %+v", got)
	}

	e.SetAuthorizer(stubAuthorizer{allow: map[string]bool{"admin": true}})
	if err := e.Process(ctx, testEvent(event.KindGroupMessage, "/ban alice --reason=spam")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got.Name != "ban" || len(got.Args) != 1 || got.Args[0] != "alice" {
		t.Fatalf("invocation = %+v", got)
	}
	if v, _ := got.Flag("reason"); v != "spam" {
		t.Fatalf("reason = %q", v)
	}

	infos := e.Commands()
	if len(infos) != 1 || infos[0].Name != "ban" || infos[0].Category != "admin" || infos[0].Usage == "" {
		t.Fatalf("commands = %+v", infos)
	}
}

func TestBlockStopsLaterMatchers(t *testing.T) {
	e := New()
	var order []string
	e.On(event.KindGroupMessage).
		ID("first").
		Block().
		Handle(func(*Context) error { order = append(order, "first"); return nil })
	e.OnCommand(event.KindGroupMessage, "ping").
		ID("second").
		Handle(func(*Context) error { order = append(order, "second"); return nil })

	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(order) != 1 || order[0] != "first" {
		t.Fatalf("order = %+v", order)
	}
}

// #307：Block 在拒绝路径上必须与允许路径一致——拒绝处理结束后停止候选循环，
// 后续 matcher 不再执行，因此不会出现第二份拒绝回复或无需权限的 fallback。
func TestBlockMatcherStopsOnDeniedPath(t *testing.T) {
	t.Run("with denial handler", func(t *testing.T) {
		e := New()
		em := &captureEmitter{}
		var fallbackCalls, fallbackDenied int
		e.OnCommand(event.KindGroupMessage, "cmd").
			ID("blocked").
			Priority(0).
			Block().
			Permissions("admin").
			OnDenied(func(c *Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "denied"})
			}).
			Handle(func(*Context) error {
				t.Fatal("denied matcher handler must not run")
				return nil
			})
		e.OnCommand(event.KindGroupMessage, "cmd").
			ID("fallback").
			Priority(1).
			Permissions("admin").
			OnDenied(func(c *Context) error {
				fallbackDenied++
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "denied again"})
			}).
			Handle(func(*Context) error {
				fallbackCalls++
				return nil
			})
		e.SetAuthorizer(stubAuthorizer{})

		if err := e.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "/cmd")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if fallbackCalls != 0 {
			t.Fatalf("fallback handler ran %d times, want 0", fallbackCalls)
		}
		if fallbackDenied != 0 {
			t.Fatalf("fallback denial ran %d times, want 0", fallbackDenied)
		}
		effects := em.snapshot()
		if len(effects) != 1 {
			t.Fatalf("effects = %d, want 1 denial reply", len(effects))
		}
		if got := effects[0].Message.Segments[0].Text; got != "denied" {
			t.Fatalf("reply = %q, want %q", got, "denied")
		}
	})

	// 没有 OnDenied 时拒绝是静默的，但 Block 仍必须终止路由：否则无需权限的
	// 同名 fallback 会被执行，等于绕过权限检查。
	t.Run("without denial handler", func(t *testing.T) {
		e := New()
		var fallbackCalls int
		e.OnCommand(event.KindGroupMessage, "cmd").
			ID("blocked").
			Priority(0).
			Block().
			Permissions("admin").
			Handle(func(*Context) error {
				t.Fatal("denied matcher handler must not run")
				return nil
			})
		e.OnCommand(event.KindGroupMessage, "cmd").
			ID("fallback").
			Priority(1).
			Handle(func(*Context) error {
				fallbackCalls++
				return nil
			})
		e.SetAuthorizer(stubAuthorizer{})

		if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/cmd")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if fallbackCalls != 0 {
			t.Fatalf("fallback handler ran %d times, want 0", fallbackCalls)
		}
	})
}

func TestPerMatcherMiddlewareRunsBeforeGlobal(t *testing.T) {
	e := New()
	var order []string
	e.Use(func(next Handler) Handler {
		return func(c *Context) error {
			order = append(order, "global")
			return next(c)
		}
	})
	e.OnCommand(event.KindGroupMessage, "ping").
		ID("mw").
		Use(func(next Handler) Handler {
			return func(c *Context) error {
				order = append(order, "matcher")
				return next(c)
			}
		}).
		Handle(func(*Context) error {
			order = append(order, "handler")
			return nil
		})
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(order) != 3 || order[0] != "matcher" || order[1] != "global" || order[2] != "handler" {
		t.Fatalf("order = %+v", order)
	}
}

func TestOnDeniedHandler(t *testing.T) {
	e := New()
	var denied bool
	e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "secret", Permissions: []string{"owner"}}).
		ID("secret").
		OnDenied(func(c *Context) error {
			denied = true
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "denied"})
		}).
		Handle(func(*Context) error {
			t.Fatal("handler must not run")
			return nil
		})
	e.SetAuthorizer(stubAuthorizer{})
	if err := e.Process(WithEmitter(context.Background(), &captureEmitter{}), testEvent(event.KindGroupMessage, "/secret")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !denied {
		t.Fatal("denied handler did not run")
	}
}

func TestValidateReportsBadDefinition(t *testing.T) {
	e := New()
	e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "bad name"}).
		ID("bad").
		Handle(func(*Context) error { return nil })
	if err := e.Validate(); err == nil {
		t.Fatal("invalid definition should surface via Validate")
	}
}

func TestHandlerErrorStillAggregated(t *testing.T) {
	e := New()
	e.OnCommand(event.KindGroupMessage, "boom").
		ID("boom").
		Handle(func(*Context) error { return errors.New("boom") })
	err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/boom"))
	var he *HandlerError
	if !errors.As(err, &he) || he.MatcherID != "boom" {
		t.Fatalf("err = %v", err)
	}
}

// #539：handler 看到的 Context.BoolFlag/Flag 必须与重复 flag 的最终出现一致。
func TestContextBoolFlagReflectsFinalFlagOccurrence539(t *testing.T) {
	e := New()
	type seen struct {
		flag  string
		bare  bool
		value string
		ok    bool
	}
	var got []seen
	e.OnDefinition(event.KindGroupMessage, command.Definition{Name: "mod"}).
		ID("mod/flags").
		Handle(func(c *Context) error {
			value, ok := c.Flag("ban")
			got = append(got, seen{flag: "ban", bare: c.BoolFlag("ban"), value: value, ok: ok})
			return nil
		})
	inputs := []string{
		"/mod --ban --ban=false",
		"/mod --ban",
		"/mod --ban=false --ban",
		"/mod --ban --ban=true",
	}
	for _, input := range inputs {
		if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, input)); err != nil {
			t.Fatalf("Process(%q): %v", input, err)
		}
	}
	want := []seen{
		{flag: "ban", bare: false, value: "false", ok: true},
		{flag: "ban", bare: true, value: "true", ok: true},
		{flag: "ban", bare: true, value: "true", ok: true},
		{flag: "ban", bare: false, value: "true", ok: true},
	}
	if len(got) != len(want) {
		t.Fatalf("handler calls = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("call %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestTextPrefixAndRegexMatchers(t *testing.T) {
	e := New()
	var hits []string
	e.OnText(event.KindGroupMessage, "exact").ID("exact").Block().Handle(func(*Context) error {
		hits = append(hits, "exact")
		return nil
	})
	e.OnPrefix(event.KindGroupMessage, "!do ").ID("prefix").Block().Handle(func(*Context) error {
		hits = append(hits, "prefix")
		return nil
	})
	e.OnRegex(event.KindGroupMessage, `^/roll\s+\d+$`).ID("regex").Block().Handle(func(*Context) error {
		hits = append(hits, "regex")
		return nil
	})
	ctx := context.Background()
	for _, text := range []string{"exact", "!do thing", "/roll 6", "nomatch"} {
		if err := e.Process(ctx, testEvent(event.KindGroupMessage, text)); err != nil {
			t.Fatalf("Process %q: %v", text, err)
		}
	}
	if len(hits) != 3 || hits[0] != "exact" || hits[1] != "prefix" || hits[2] != "regex" {
		t.Fatalf("hits = %+v", hits)
	}
}

func TestInvalidRegexSurfacesInValidate(t *testing.T) {
	e := New()
	e.OnRegex(event.KindGroupMessage, `(`).ID("bad").Handle(func(*Context) error { return nil })
	if err := e.Validate(); err == nil {
		t.Fatal("invalid regex should surface via Validate")
	}
}

// CommandInfo 是只读快照，调用方修改参数元数据不能反向污染命令定义。
func TestCommandInfoArgumentsDoNotAliasDefinition(t *testing.T) {
	e := New()
	min := 1.0
	e.OnDefinition(event.KindGroupMessage, command.Definition{
		Name: "snapshot",
		Arguments: []command.Argument{{
			Name:    "mode",
			Choices: []string{"fast"},
			Min:     &min,
		}},
	}).ID("snapshot").Handle(func(*Context) error { return nil })

	infos := e.Commands()
	if len(infos) != 1 || len(infos[0].Arguments) != 1 {
		t.Fatalf("commands = %+v", infos)
	}
	infos[0].Arguments[0].Choices[0] = "mutated"
	*infos[0].Arguments[0].Min = 99

	again := e.Commands()[0].Arguments[0]
	if again.Choices[0] != "fast" {
		t.Fatalf("choices aliased definition: %v", again.Choices)
	}
	if again.Min == nil || *again.Min != 1 {
		t.Fatalf("min aliased definition: %v", again.Min)
	}
}
