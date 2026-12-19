package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type commandToolCaptureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *commandToolCaptureEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *commandToolCaptureEmitter) text() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var b strings.Builder
	for _, eff := range e.effects {
		if eff.Message.Markdown != "" {
			b.WriteString(eff.Message.Markdown)
		}
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText {
				b.WriteString(seg.Text)
			}
		}
	}
	return b.String()
}

func engineCommandEvent(id, text string) event.Event {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	return event.Event{
		Schema: event.SchemaVersion, ID: id, DedupKey: "d-" + id,
		Tenant: "t", Platform: "p", Account: "a",
		Kind: event.KindGroupMessage, OccurredAt: now, ReceivedAt: now,
		Chat: event.Chat{ID: "g1", IsGroup: true}, Sender: event.User{ID: "u1"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func weatherCommandDefinition() command.Definition {
	return command.Definition{
		Name:        "weather",
		Usage:       "/weather <city> [days] [--verbose] [--mode=c|f]",
		Summary:     "天气",
		Permissions: []string{"command:weather"},
		Arguments: []command.Argument{
			{Name: "city", Type: command.ArgText, Required: true},
			{Name: "days", Type: command.ArgInt, Default: "2", Min: new(float64(1)), Max: new(float64(7))},
		},
		Flags: []command.Argument{
			{Name: "verbose", Type: command.ArgBool, Default: "false"},
			{Name: "mode", Type: command.ArgText, Default: "c", Choices: []string{"c", "f"}},
		},
		Tool: &command.ToolSpec{
			Name:        "cmd_weather",
			Description: "查询天气",
			Permission:  "ai.tool.cmd.weather",
		},
	}
}

func TestCommandToolsDiscoveryOptInAndDeterministicConflict(t *testing.T) {
	e := New()
	def := weatherCommandDefinition()
	plain := command.Definition{Name: "secret", Summary: "秘密命令", Permissions: []string{"admin"}}
	var calls atomic.Int32
	handler := func(c *Context) error {
		calls.Add(1)
		return nil
	}
	e.OnDefinition(event.KindGroupMessage, def).ID("weather/group").Group("weather").Handle(handler)
	e.OnDefinition(event.KindPrivateMessage, def).ID("weather/private").Group("weather").Handle(handler)
	e.OnDefinition(event.KindGroupMessage, plain).ID("secret/group").Handle(handler)

	if err := e.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	groupTools := e.CommandTools(event.KindGroupMessage)
	if len(groupTools) != 1 || groupTools[0].Name != "cmd_weather" {
		t.Fatalf("group command tools = %+v", groupTools)
	}
	info := groupTools[0]
	if info.Tool.Permission != "ai.tool.cmd.weather" || info.Definition.Name != "weather" || len(info.Permissions) != 1 || info.Permissions[0] != "command:weather" {
		t.Fatalf("command tool info = %+v", info)
	}
	if _, ok := e.CommandTool(event.KindPrivateMessage, "cmd_weather"); !ok {
		t.Fatal("private command tool missing")
	}
	if _, ok := e.CommandTool(event.KindGroupMessage, "secret"); ok {
		t.Fatal("non-opt-in command exposed")
	}
	if len(e.CommandTools(event.KindPrivateMessage)) != 1 {
		t.Fatalf("private tools = %+v", e.CommandTools(event.KindPrivateMessage))
	}

	// 停用分组后命令工具消失，重新启用后恢复。
	if err := e.DisableGroup("weather"); err != nil {
		t.Fatalf("DisableGroup: %v", err)
	}
	if got := e.CommandTools(event.KindGroupMessage); len(got) != 0 {
		t.Fatalf("tools after disable = %+v", got)
	}
	if _, ok := e.CommandTool(event.KindGroupMessage, "cmd_weather"); ok {
		t.Fatal("disabled command tool still resolvable")
	}
	if err := e.EnableGroup("weather"); err != nil {
		t.Fatalf("EnableGroup: %v", err)
	}
	if got := e.CommandTools(event.KindGroupMessage); len(got) != 1 {
		t.Fatalf("tools after enable = %+v", got)
	}

	// 不同命令定义声明同一暴露名：Validate 报冲突，选择结果与注册顺序无关。
	defA := command.Definition{Name: "alpha", Tool: &command.ToolSpec{Name: "cmd_dup"}}
	defB := command.Definition{Name: "beta", Tool: &command.ToolSpec{Name: "cmd_dup"}}
	first := New()
	first.OnDefinition(event.KindGroupMessage, defB).ID("b").Handle(handler)
	first.OnDefinition(event.KindGroupMessage, defA).ID("a").Handle(handler)
	second := New()
	second.OnDefinition(event.KindGroupMessage, defA).ID("a").Handle(handler)
	second.OnDefinition(event.KindGroupMessage, defB).ID("b").Handle(handler)
	for name, eng := range map[string]*Engine{"first": first, "second": second} {
		if err := eng.Validate(); err == nil || !strings.Contains(err.Error(), "conflict") {
			t.Fatalf("%s duplicate tool Validate error = %v", name, err)
		}
		tools := eng.CommandTools(event.KindGroupMessage)
		if len(tools) != 1 || tools[0].Definition.Name != "alpha" {
			t.Fatalf("%s deterministic selection = %+v", name, tools)
		}
	}
}

type recordingCommandAuthorizer struct {
	allow  map[string]bool
	events []event.Event
}

func (a *recordingCommandAuthorizer) Authorize(_ context.Context, ev event.Event, perms ...string) bool {
	a.events = append(a.events, ev)
	for _, perm := range perms {
		if a.allow[perm] {
			return true
		}
	}
	return false
}

func TestInvokeCommandToolPermissionBindingAndContext(t *testing.T) {
	e := New()
	def := weatherCommandDefinition()
	var calls atomic.Int32
	var gotCommand, gotCity, gotFlag string
	var gotDays int64
	var gotBoundValid, gotFlagsValid bool
	handler := func(c *Context) error {
		calls.Add(1)
		gotCommand = c.Command()
		cd, ok := c.Definition()
		if !ok {
			return errors.New("definition missing")
		}
		gotInv, ok := c.Invocation()
		if !ok {
			return errors.New("invocation missing")
		}
		bound, err := cd.Bind(gotInv)
		if err != nil {
			return err
		}
		if !bound.Validated() {
			return errors.New("not validated")
		}
		gotBoundValid = bound.Validated()
		gotCity, _ = bound.String("city")
		gotDays, _ = bound.Int("days")
		flags, err := cd.BindFlags(gotInv)
		if err != nil {
			return err
		}
		gotFlagsValid = len(flags) == 2
		gotFlag, _ = c.Flag("verbose")
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "weather:" + gotCity + ":" + gotFlag})
	}
	e.OnDefinition(event.KindGroupMessage, def).ID("weather/group").Group("weather").Handle(handler)
	inv, err := def.BuildToolInvocation(jsonx.RawMessage(`{"city":"Paris","days":5,"verbose":true,"mode":"f"}`))
	if err != nil {
		t.Fatalf("BuildToolInvocation: %v", err)
	}
	ev := engineCommandEvent("ev1", `/weather Paris 5 --verbose --mode=f`)

	// 无 Authorizer 或缺少命令权限：fail closed 且 handler 不执行。
	em := &commandToolCaptureEmitter{}
	if err := e.InvokeCommandTool(context.Background(), event.KindGroupMessage, ev, "cmd_weather", inv, em); !errors.Is(err, ErrCommandDenied) {
		t.Fatalf("nil authorizer error = %v, want ErrCommandDenied", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("handler ran without authorizer: %d", calls.Load())
	}
	e.SetAuthorizer(stubAuthorizer{allow: map[string]bool{"other": true}})
	if err := e.InvokeCommandTool(context.Background(), event.KindGroupMessage, ev, "cmd_weather", inv, em); !errors.Is(err, ErrCommandDenied) {
		t.Fatalf("unauthorized error = %v, want ErrCommandDenied", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("handler ran unauthorized: %d", calls.Load())
	}

	auth := &recordingCommandAuthorizer{allow: map[string]bool{"command:weather": true}}
	e.SetAuthorizer(auth)
	if err := e.InvokeCommandTool(context.Background(), event.KindGroupMessage, ev, "cmd_weather", inv, em); err != nil {
		t.Fatalf("InvokeCommandTool: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", calls.Load())
	}
	if gotCommand != "weather" || gotCity != "Paris" || gotDays != 5 || gotFlag != "true" || !gotBoundValid || !gotFlagsValid {
		t.Fatalf("handler context command=%q city=%q days=%d flag=%q bound=%v flags=%v", gotCommand, gotCity, gotDays, gotFlag, gotBoundValid, gotFlagsValid)
	}
	if got := em.text(); got != "weather:Paris:true" {
		t.Fatalf("captured output = %q", got)
	}
	if len(auth.events) == 0 || auth.events[0].Sender.ID != "u1" || auth.events[0].Chat.ID != "g1" {
		t.Fatalf("authorizer events = %+v", auth.events)
	}

	// 参数/flag 未通过 Bind/BindFlags 时在 handler 前拒绝。
	badInv := inv
	badInv.Args = nil
	if err := e.InvokeCommandTool(context.Background(), event.KindGroupMessage, ev, "cmd_weather", badInv, em); err == nil {
		t.Fatal("missing required argument accepted")
	}
	badFlags := inv
	badFlags.Flags = map[string]string{"verbose": "true", "mode": "c", "unknown": "1"}
	if err := e.InvokeCommandTool(context.Background(), event.KindGroupMessage, ev, "cmd_weather", badFlags, em); err == nil {
		t.Fatal("unknown flag accepted")
	}
	badName := inv
	badName.Name = "other"
	if err := e.InvokeCommandTool(context.Background(), event.KindGroupMessage, ev, "cmd_weather", badName, em); err == nil {
		t.Fatal("mismatched invocation name accepted")
	}
	if calls.Load() != 1 {
		t.Fatalf("handler ran for invalid invocation: %d", calls.Load())
	}

	// 事件种类不匹配/未知工具/停用分组均返回 ErrCommandToolNotFound。
	if err := e.InvokeCommandTool(context.Background(), event.KindPrivateMessage, ev, "cmd_weather", inv, em); !errors.Is(err, ErrCommandToolNotFound) {
		t.Fatalf("wrong kind error = %v", err)
	}
	if err := e.InvokeCommandTool(context.Background(), event.KindGroupMessage, ev, "missing", inv, em); !errors.Is(err, ErrCommandToolNotFound) {
		t.Fatalf("missing tool error = %v", err)
	}
	if err := e.DisableGroup("weather"); err != nil {
		t.Fatalf("DisableGroup weather: %v", err)
	}
	if err := e.InvokeCommandTool(context.Background(), event.KindGroupMessage, ev, "cmd_weather", inv, em); !errors.Is(err, ErrCommandToolNotFound) {
		t.Fatalf("disabled group tool error = %v, want ErrCommandToolNotFound", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler ran after group disable: %d", calls.Load())
	}
}

func TestInvokeCommandToolPanicAndCancellation(t *testing.T) {
	e := New()
	panicDef := command.Definition{Name: "paniccmd", Tool: &command.ToolSpec{Name: "cmd_panic"}}
	var panicCalls atomic.Int32
	e.OnDefinition(event.KindGroupMessage, panicDef).ID("panic/group").Handle(func(*Context) error {
		panicCalls.Add(1)
		panic("engine command boom")
	})
	e.SetAuthorizer(stubAuthorizer{allow: map[string]bool{"*": true}})
	inv := command.Invocation{Name: "paniccmd"}
	err := e.InvokeCommandTool(context.Background(), event.KindGroupMessage, engineCommandEvent("p", "/paniccmd"), "cmd_panic", inv, &commandToolCaptureEmitter{})
	if err == nil || !strings.Contains(err.Error(), "panic") || !strings.Contains(err.Error(), "engine command boom") {
		t.Fatalf("panic error = %v", err)
	}
	if strings.Contains(err.Error(), "engine/command_tool.go") || strings.Contains(err.Error(), "goroutine ") {
		t.Fatalf("panic error leaked stack internals: %v", err)
	}
	if panicCalls.Load() != 1 {
		t.Fatalf("panic handler calls = %d, want 1", panicCalls.Load())
	}

	blockDef := command.Definition{Name: "blockcmd", Tool: &command.ToolSpec{Name: "cmd_block"}}
	started := make(chan struct{})
	finished := make(chan struct{})
	var sawCancel atomic.Bool
	e.OnDefinition(event.KindGroupMessage, blockDef).ID("block/group").Handle(func(c *Context) error {
		close(started)
		<-c.Context().Done()
		sawCancel.Store(true)
		close(finished)
		return c.Context().Err()
	})
	preCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.InvokeCommandTool(preCanceled, event.KindGroupMessage, engineCommandEvent("c0", "/blockcmd"), "cmd_block", command.Invocation{Name: "blockcmd"}, &commandToolCaptureEmitter{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled error = %v, want context.Canceled", err)
	}
	select {
	case <-started:
		t.Fatal("handler ran with pre-canceled context")
	default:
	}

	ctx, cancelRun := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- e.InvokeCommandTool(ctx, event.KindGroupMessage, engineCommandEvent("c1", "/blockcmd"), "cmd_block", command.Invocation{Name: "blockcmd"}, &commandToolCaptureEmitter{})
	}()
	<-started
	cancelRun()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled handler error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("InvokeCommandTool did not return after cancellation (deadlock guard)")
	}
	<-finished
	if !sawCancel.Load() {
		t.Fatal("handler context was not canceled")
	}
}
