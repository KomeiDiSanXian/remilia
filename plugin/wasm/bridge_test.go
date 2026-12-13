package wasm

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// bridgeEmitter 记录引擎最终提交的效果。
type bridgeEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *bridgeEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.effects = append(e.effects, eff)
	return nil
}

func (e *bridgeEmitter) snapshot() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]effect.Effect(nil), e.effects...)
}

func startBridgeHost(t *testing.T, path string, opts Options, eng *engine.Engine) *plugin.Host {
	t.Helper()
	factory, err := Factory(path, testManifest("echo"), opts)
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(factory); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeNode,
		Registry: registry,
		Engine:   eng,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	return host
}

func TestEventBridgeEmitsAndDoesNotBlock(t *testing.T) {
	eng := engine.New()
	startBridgeHost(t, writeFixture(t, fixtureOptions{}), Options{}, eng)
	em := &bridgeEmitter{}

	observed := 0
	eng.On(event.KindGroupMessage).ID("observer").Handle(func(*engine.Context) error {
		observed++
		return nil
	})

	ev := testEvent()
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	effects := em.snapshot()
	if len(effects) != 1 {
		t.Fatalf("effects = %d, want 1", len(effects))
	}
	got := effects[0]
	if got.Action != effect.ActionSend || got.Chat.ID != ev.Chat.ID {
		t.Fatalf("effect = %+v", got)
	}
	if len(got.Message.Segments) != 1 || got.Message.Segments[0].Text != "pong" {
		t.Fatalf("segments = %+v", got.Message.Segments)
	}
	if observed != 1 {
		t.Fatalf("observer ran %d times, want 1 (WASM matcher must not Block)", observed)
	}

	// 默认事件列表不含 notice：不应投递给 guest。
	notice := ev
	notice.Kind = event.KindNotice
	if err := eng.Process(engine.WithEmitter(context.Background(), em), notice); err != nil {
		t.Fatalf("Process notice: %v", err)
	}
	if got := em.snapshot(); len(got) != 1 {
		t.Fatalf("notice produced effects: %+v", got)
	}
	if observed != 1 {
		t.Fatalf("observer ran for notice: %d", observed)
	}
}

func TestEventBridgeConfiguredKindsOnly(t *testing.T) {
	eng := engine.New()
	startBridgeHost(t, writeFixture(t, fixtureOptions{}), Options{Events: []event.Kind{event.KindGroupMessage}}, eng)
	em := &bridgeEmitter{}

	private := testEvent()
	private.Kind = event.KindPrivateMessage
	if err := eng.Process(engine.WithEmitter(context.Background(), em), private); err != nil {
		t.Fatalf("Process private: %v", err)
	}
	if effects := em.snapshot(); len(effects) != 0 {
		t.Fatalf("private message delivered despite events=[group_message]: %+v", effects)
	}

	if err := eng.Process(engine.WithEmitter(context.Background(), em), testEvent()); err != nil {
		t.Fatalf("Process group: %v", err)
	}
	if effects := em.snapshot(); len(effects) != 1 {
		t.Fatalf("group message effects = %d, want 1", len(effects))
	}
}

func TestEventBridgeMapsEffectFieldsAndForcesChat(t *testing.T) {
	response := `{"schema":1,"effects":[{"action":"send","target":"30003","chat":{"id":"evil"},"message":{` +
		`"segments":[{"type":"text","text":"rich"}],` +
		`"markdown":"**hi**",` +
		`"buttons":[{"id":"b1","label":"ok"}],` +
		`"embeds":[{"title":"T"}],` +
		`"forward":[{"name":"n","segments":[{"type":"text","text":"fwd"}]}],` +
		`"stream":{"id":"s1","seq":1,"final":true},` +
		`"duration":123000000000}}]}`
	eng := engine.New()
	startBridgeHost(t, writeFixture(t, fixtureOptions{response: response}), Options{}, eng)
	em := &bridgeEmitter{}

	ev := testEvent()
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	effects := em.snapshot()
	if len(effects) != 1 {
		t.Fatalf("effects = %d, want 1", len(effects))
	}
	got := effects[0]
	// chat 只能来自事件，guest 提供的 chat 被忽略。
	if got.Chat.ID != ev.Chat.ID {
		t.Fatalf("chat = %q, want event chat %q", got.Chat.ID, ev.Chat.ID)
	}
	if got.Target != "30003" {
		t.Fatalf("target = %q", got.Target)
	}
	if got.Action != effect.ActionSend {
		t.Fatalf("action = %q", got.Action)
	}
	if got.Message.Markdown != "**hi**" {
		t.Fatalf("markdown = %q", got.Message.Markdown)
	}
	if len(got.Message.Buttons) != 1 || got.Message.Buttons[0].Label != "ok" {
		t.Fatalf("buttons = %+v", got.Message.Buttons)
	}
	if len(got.Message.Embeds) != 1 || got.Message.Embeds[0].Title != "T" {
		t.Fatalf("embeds = %+v", got.Message.Embeds)
	}
	if len(got.Message.Forward) != 1 || got.Message.Forward[0].Name != "n" {
		t.Fatalf("forward = %+v", got.Message.Forward)
	}
	if got.Message.Stream == nil || got.Message.Stream.ID != "s1" || got.Message.Stream.Seq != 1 || !got.Message.Stream.Final {
		t.Fatalf("stream = %+v", got.Message.Stream)
	}
	if got.Message.Duration != 123*time.Second {
		t.Fatalf("duration = %s", got.Message.Duration)
	}
}

func TestEventBridgeGuestErrorDoesNotStopLaterEvents(t *testing.T) {
	eng := engine.New()
	startBridgeHost(t, writeFixture(t, fixtureOptions{firstError: `{"schema":1,"error":"boom"}`}), Options{}, eng)
	em := &bridgeEmitter{}

	ev := testEvent()
	err := eng.Process(engine.WithEmitter(context.Background(), em), ev)
	if !errors.Is(err, ErrGuest) {
		t.Fatalf("first Process = %v, want ErrGuest", err)
	}
	var handlerErr *engine.HandlerError
	if !errors.As(err, &handlerErr) {
		t.Fatalf("first Process = %v, want *engine.HandlerError", err)
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("first Process = %v, want guest text", err)
	}
	if effects := em.snapshot(); len(effects) != 0 {
		t.Fatalf("erroring guest emitted effects: %+v", effects)
	}

	// 同一插件实例第二次事件应恢复正常。
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("second Process: %v", err)
	}
	effects := em.snapshot()
	if len(effects) != 1 || effects[0].Message.Segments[0].Text != "pong" {
		t.Fatalf("second effects = %+v", effects)
	}
}

func TestParseEventKinds(t *testing.T) {
	defaults, err := ParseEventKinds(nil)
	if err != nil {
		t.Fatalf("ParseEventKinds(nil): %v", err)
	}
	if len(defaults) != len(DefaultEventKinds()) {
		t.Fatalf("defaults = %v", defaults)
	}
	got, err := ParseEventKinds([]string{"group_message", "group_message", "notice"})
	if err != nil {
		t.Fatalf("ParseEventKinds: %v", err)
	}
	if len(got) != 2 || got[0] != event.KindGroupMessage || got[1] != event.KindNotice {
		t.Fatalf("parsed = %v", got)
	}
	if _, err := ParseEventKinds([]string{"group_mesage"}); !errors.Is(err, ErrInvalidEventKind) {
		t.Fatalf("typo error = %v, want ErrInvalidEventKind", err)
	}
}
