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
