package plugin

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type commandCaptureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *commandCaptureEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *commandCaptureEmitter) snapshot() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]effect.Effect(nil), e.effects...)
}

func commandEffectTexts(effects []effect.Effect) []string {
	out := make([]string, 0, len(effects))
	for _, eff := range effects {
		var b strings.Builder
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText {
				b.WriteString(seg.Text)
			}
		}
		if b.Len() > 0 {
			out = append(out, b.String())
		}
	}
	return out
}

func commandTestEvent798(kind event.Kind, content, sender string) event.Event {
	return event.Event{
		ID: "evt-" + string(kind) + "-" + content, DedupKey: "dedup-" + string(kind) + "-" + content,
		Kind: kind, Seq: 1, Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "chat"},
		Sender:   event.User{ID: sender},
		Segments: []event.Segment{{Type: event.SegmentText, Text: content}},
	}
}

func TestRegisterCommandValidation798(t *testing.T) {
	noopHandler := func(*engine.Context) error { return nil }
	validDef := command.Definition{Name: "hello", Usage: "/hello", Summary: "greet"}
	kind := event.KindGroupMessage

	cases := []struct {
		name    string
		run     func(*Context) error
		wantSub []string
	}{
		{
			name: "nil context",
			run: func(*Context) error {
				return RegisterCommand(nil, validDef, noopHandler, kind)
			},
			wantSub: []string{"context is nil", `"hello"`},
		},
		{
			name: "missing plugin name",
			run: func(*Context) error {
				return RegisterCommand(&Context{Engine: engine.New()}, validDef, noopHandler, kind)
			},
			wantSub: []string{"Context.PluginName is empty", `"hello"`},
		},
		{
			name: "nil engine",
			run: func(*Context) error {
				return RegisterCommand(&Context{PluginName: "demo"}, validDef, noopHandler, kind)
			},
			wantSub: []string{`plugin "demo"`, "Engine is nil", `"hello"`},
		},
		{
			name: "nil handler",
			run: func(ctx *Context) error {
				return RegisterCommand(ctx, validDef, nil, kind)
			},
			wantSub: []string{`plugin "demo"`, `"hello"`, "handler is nil"},
		},
		{
			name: "invalid definition",
			run: func(ctx *Context) error {
				return RegisterCommand(ctx, command.Definition{}, noopHandler, kind)
			},
			wantSub: []string{`plugin "demo"`, "invalid command definition", "name is required"},
		},
		{
			name: "invalid definition argument order",
			run: func(ctx *Context) error {
				return RegisterCommand(ctx, command.Definition{
					Name: "bad",
					Arguments: []command.Argument{
						{Name: "optional", Required: false},
						{Name: "required", Required: true},
					},
				}, noopHandler, kind)
			},
			wantSub: []string{`plugin "demo"`, `"bad"`, "invalid command definition", "required argument"},
		},
		{
			name: "no kinds",
			run: func(ctx *Context) error {
				return RegisterCommand(ctx, validDef, noopHandler)
			},
			wantSub: []string{`plugin "demo"`, `"hello"`, "at least one event kind is required"},
		},
		{
			name: "empty kind",
			run: func(ctx *Context) error {
				return RegisterCommand(ctx, validDef, noopHandler, kind, event.Kind(""))
			},
			wantSub: []string{`plugin "demo"`, `"hello"`, "event kind must not be empty"},
		},
		{
			name: "duplicate kind",
			run: func(ctx *Context) error {
				return RegisterCommand(ctx, validDef, noopHandler, kind, event.KindGroupMessage)
			},
			wantSub: []string{`plugin "demo"`, `"hello"`, `duplicate event kind "group_message"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := engine.New()
			ctx := &Context{PluginName: "demo", Engine: eng}
			err := tc.run(ctx)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(err.Error(), sub) {
					t.Fatalf("err = %q, want substring %q", err, sub)
				}
			}
			// 校验失败的调用不能留下任何 matcher。
			em := &commandCaptureEmitter{}
			if err := eng.Process(engine.WithEmitter(context.Background(), em), commandTestEvent798(kind, "/hello", "u")); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if len(em.snapshot()) != 0 {
				t.Fatalf("invalid registration left effects: %+v", em.snapshot())
			}
		})
	}

	t.Run("duplicate registration in same context", func(t *testing.T) {
		eng := engine.New()
		ctx := &Context{PluginName: "demo", Engine: eng}
		var hits atomic.Int32
		handler := func(c *engine.Context) error {
			hits.Add(1)
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "ok"})
		}
		if err := RegisterCommand(ctx, validDef, handler, kind); err != nil {
			t.Fatalf("first RegisterCommand: %v", err)
		}
		err := RegisterCommand(ctx, validDef, handler, kind)
		if err == nil || !strings.Contains(err.Error(), `plugin "demo"`) ||
			!strings.Contains(err.Error(), "duplicate registration") ||
			!strings.Contains(err.Error(), `"group_message"`) ||
			!strings.Contains(err.Error(), `"demo/hello/group_message"`) {
			t.Fatalf("duplicate registration err = %v", err)
		}
		em := &commandCaptureEmitter{}
		if err := eng.Process(engine.WithEmitter(context.Background(), em), commandTestEvent798(kind, "/hello", "u")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if hits.Load() != 1 || len(em.snapshot()) != 1 {
			t.Fatalf("duplicate registration registered extra matcher: hits=%d effects=%d", hits.Load(), len(em.snapshot()))
		}
	})
}

func TestRegisterCommandMultiKindIdsAndReply798(t *testing.T) {
	type observed struct {
		kind      event.Kind
		command   string
		args      []string
		handlerID string
	}
	eng := engine.New()
	ctx := &Context{PluginName: "demo", Engine: eng}
	var mu sync.Mutex
	var observations []observed
	handler := func(c *engine.Context) error {
		mu.Lock()
		observations = append(observations, observed{
			kind: c.Event().Kind, command: c.Command(), args: c.Args(), handlerID: c.HandlerID(),
		})
		mu.Unlock()
		text := "hello"
		if args := c.Args(); len(args) > 0 {
			text += " " + strings.Join(args, ",")
		}
		return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
	}
	def := command.Definition{
		Name: "hello", Aliases: []string{"hi"}, Usage: "/hello [name]", Summary: "greet", Category: "demo",
	}
	if err := RegisterCommand(ctx, def, handler, event.KindGroupMessage, event.KindPrivateMessage); err != nil {
		t.Fatalf("RegisterCommand: %v", err)
	}

	em := &commandCaptureEmitter{}
	process := func(kind event.Kind, content string) {
		t.Helper()
		if err := eng.Process(engine.WithEmitter(context.Background(), em), commandTestEvent798(kind, content, "u")); err != nil {
			t.Fatalf("Process(%s, %q): %v", kind, content, err)
		}
	}
	process(event.KindGroupMessage, "/hello Alice")
	process(event.KindPrivateMessage, "/hi Bob")

	if len(observations) != 2 {
		t.Fatalf("observations = %+v, want 2", observations)
	}
	if observations[0].kind != event.KindGroupMessage || observations[0].command != "hello" ||
		len(observations[0].args) != 1 || observations[0].args[0] != "Alice" ||
		observations[0].handlerID != "demo/hello/group_message" {
		t.Fatalf("group observation = %+v", observations[0])
	}
	if observations[1].kind != event.KindPrivateMessage || observations[1].command != "hi" ||
		len(observations[1].args) != 1 || observations[1].args[0] != "Bob" ||
		observations[1].handlerID != "demo/hello/private_message" {
		t.Fatalf("private observation = %+v", observations[1])
	}
	texts := commandEffectTexts(em.snapshot())
	if len(texts) != 2 || texts[0] != "hello Alice" || texts[1] != "hello Bob" {
		t.Fatalf("reply texts = %v", texts)
	}

	// kind 顺序不影响 ID / 行为。
	eng2 := engine.New()
	ctx2 := &Context{PluginName: "demo", Engine: eng2}
	var ids []string
	if err := RegisterCommand(ctx2, def, func(c *engine.Context) error {
		ids = append(ids, string(c.Event().Kind)+"|"+c.HandlerID())
		return nil
	}, event.KindPrivateMessage, event.KindGroupMessage); err != nil {
		t.Fatalf("reversed RegisterCommand: %v", err)
	}
	process2 := func(kind event.Kind, content string) {
		t.Helper()
		if err := eng2.Process(context.Background(), commandTestEvent798(kind, content, "u")); err != nil {
			t.Fatalf("Process2: %v", err)
		}
	}
	process2(event.KindPrivateMessage, "/hello Bob")
	process2(event.KindGroupMessage, "/hello Alice")
	if len(ids) != 2 || ids[0] != "private_message|demo/hello/private_message" || ids[1] != "group_message|demo/hello/group_message" {
		t.Fatalf("reversed kind IDs = %v", ids)
	}
}

type commandTestAuthorizer struct {
	allow bool
}

func (a *commandTestAuthorizer) Authorize(context.Context, event.Event, ...string) bool {
	return a.allow
}

func TestRegisterCommandOptionsParity798(t *testing.T) {
	type scenarioResult struct {
		handled   int
		denied    int
		fallback  int
		handlerID string
		texts     []string
	}
	runScenario := func(useHelper bool) map[string]scenarioResult {
		eng := engine.New()
		auth := &commandTestAuthorizer{allow: true}
		eng.SetAuthorizer(auth)
		var handled, denied, fallback, advanced int
		var handlerID string
		handler := func(c *engine.Context) error {
			handled++
			handlerID = c.HandlerID()
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "handled"})
		}
		deniedHandler := func(c *engine.Context) error {
			denied++
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "denied"})
		}
		rule := func(c *engine.Context) bool { return c.Event().Sender.ID != "blocked" }
		def := command.Definition{Name: "guard", Permissions: []string{"admin"}}

		if useHelper {
			ctx := &Context{PluginName: "demo", Engine: eng}
			if err := RegisterCommandWith(ctx, def, handler, CommandOptions{
				Rules:    []engine.Rule{rule},
				Block:    true,
				OnDenied: deniedHandler,
			}, event.KindGroupMessage); err != nil {
				t.Fatalf("RegisterCommandWith: %v", err)
			}
		} else {
			eng.OnDefinition(event.KindGroupMessage, def, rule).
				ID("demo/guard/group_message").Block().OnDenied(deniedHandler).Handle(handler)
		}
		eng.OnCommand(event.KindGroupMessage, "guard").ID("fallback/guard").Handle(func(*engine.Context) error {
			fallback++
			return nil
		})
		eng.OnRegex(event.KindGroupMessage, `^/num\s+\d+$`).ID("demo/advanced").Handle(func(*engine.Context) error {
			advanced++
			return nil
		})

		em := &commandCaptureEmitter{}
		process := func(content, sender string) scenarioResult {
			t.Helper()
			if err := eng.Process(engine.WithEmitter(context.Background(), em), commandTestEvent798(event.KindGroupMessage, content, sender)); err != nil {
				t.Fatalf("Process(%q): %v", content, err)
			}
			return scenarioResult{
				handled: handled, denied: denied, fallback: fallback, handlerID: handlerID,
				texts: commandEffectTexts(em.snapshot()),
			}
		}
		a := process("/guard", "alice")
		auth.allow = true
		b := process("/guard", "blocked")
		auth.allow = false
		c := process("/guard", "alice")
		auth.allow = true
		d := process("/num 42", "alice")
		if advanced != 1 || d.handled != c.handled || d.denied != c.denied {
			t.Fatalf("advanced Engine API matcher broken alongside helper: advanced=%d d=%+v c=%+v", advanced, d, c)
		}
		return map[string]scenarioResult{"allow": a, "rule_false": b, "denied": c, "advanced": d}
	}

	helper := runScenario(true)
	manual := runScenario(false)
	for _, key := range []string{"allow", "rule_false", "denied", "advanced"} {
		h, m := helper[key], manual[key]
		if h.handled != m.handled || h.denied != m.denied || h.fallback != m.fallback ||
			(h.handled > 0 && h.handlerID != m.handlerID) ||
			strings.Join(h.texts, "|") != strings.Join(m.texts, "|") {
			t.Fatalf("scenario %s mismatch: helper=%+v manual=%+v", key, h, m)
		}
	}
	// 行为本身也明确断言，避免两个实现同时错误。
	if allow := helper["allow"]; allow.handled != 1 || allow.denied != 0 || allow.fallback != 0 ||
		allow.handlerID != "demo/guard/group_message" || strings.Join(allow.texts, "|") != "handled" {
		t.Fatalf("allow scenario = %+v", allow)
	}
	if ruleFalse := helper["rule_false"]; ruleFalse.handled != 1 || ruleFalse.fallback != 1 || ruleFalse.denied != 0 ||
		strings.Join(ruleFalse.texts, "|") != "handled" {
		t.Fatalf("rule_false scenario = %+v", ruleFalse)
	}
	if denied := helper["denied"]; denied.handled != 1 || denied.denied != 1 || denied.fallback != 1 ||
		strings.Join(denied.texts, "|") != "handled|denied" {
		t.Fatalf("denied scenario = %+v", denied)
	}
}

func TestRegisterCommandHostLifecycle798(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var setups atomic.Int32
	var mu sync.Mutex
	var handlerIDs []string
	var replies []string
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("cmds", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				setups.Add(1)
				err := RegisterCommand(pctx, command.Definition{Name: "hello", Usage: "/hello"}, func(c *engine.Context) error {
					mu.Lock()
					handlerIDs = append(handlerIDs, c.HandlerID())
					mu.Unlock()
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "hello reply"})
				}, event.KindGroupMessage, event.KindPrivateMessage)
				if err != nil {
					return nil, err
				}
				return "cmds-instance", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	em := &commandCaptureEmitter{}
	process := func(kind event.Kind, content string) int {
		t.Helper()
		before := len(em.snapshot())
		if err := eng.Process(engine.WithEmitter(ctx, em), commandTestEvent798(kind, content, "u")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		after := em.snapshot()
		for _, eff := range after[before:] {
			mu.Lock()
			replies = append(replies, commandEffectTexts([]effect.Effect{eff})[0])
			mu.Unlock()
		}
		return len(after) - before
	}
	if got := process(event.KindGroupMessage, "/hello"); got != 1 {
		t.Fatalf("initial group replies = %d, want 1", got)
	}
	if got := process(event.KindPrivateMessage, "/hello"); got != 1 {
		t.Fatalf("initial private replies = %d, want 1", got)
	}

	if err := h.DisablePlugin(ctx, "cmds"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if got := process(event.KindGroupMessage, "/hello"); got != 0 {
		t.Fatalf("disabled plugin replies = %d, want 0", got)
	}
	if err := h.EnablePlugin(ctx, "cmds"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if got := process(event.KindGroupMessage, "/hello"); got != 1 {
		t.Fatalf("enabled plugin replies = %d, want 1", got)
	}
	if err := h.ReloadPlugin(ctx, "cmds"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if got := process(event.KindGroupMessage, "/hello"); got != 1 {
		t.Fatalf("reloaded plugin replies = %d, want 1 (no duplicated matcher)", got)
	}
	if setupCount := setups.Load(); setupCount != 3 {
		t.Fatalf("setups = %d, want 3 (start+enable+reload)", setupCount)
	}
	wantIDs := []string{
		"cmds/hello/group_message", "cmds/hello/private_message",
		"cmds/hello/group_message", "cmds/hello/group_message",
	}
	if len(handlerIDs) != len(wantIDs) {
		t.Fatalf("handler IDs = %v, want %v", handlerIDs, wantIDs)
	}
	for i := range wantIDs {
		if handlerIDs[i] != wantIDs[i] {
			t.Fatalf("handler IDs = %v, want %v", handlerIDs, wantIDs)
		}
	}
	if len(replies) != 4 {
		t.Fatalf("replies = %v, want 4", replies)
	}
	for _, reply := range replies {
		if reply != "hello reply" {
			t.Fatalf("reply = %q, want hello reply", reply)
		}
	}
}

func TestRegisterCommandHostIsolationAndRollback798(t *testing.T) {
	ctx := context.Background()
	var hitsA, hitsB atomic.Int32
	register := func(reg *Registry, name string, hits *atomic.Int32, idOut *sync.Map) error {
		return reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest(name, ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					return name, RegisterCommand(pctx, command.Definition{Name: "shared"}, func(c *engine.Context) error {
						hits.Add(1)
						if idOut != nil {
							idOut.Store(name, c.HandlerID())
						}
						return nil
					}, event.KindGroupMessage)
				},
			}
		})
	}

	reg := NewRegistry()
	var ids sync.Map
	if err := register(reg, "alpha", &hitsA, &ids); err != nil {
		t.Fatalf("Register alpha: %v", err)
	}
	if err := register(reg, "beta", &hitsB, &ids); err != nil {
		t.Fatalf("Register beta: %v", err)
	}
	eng := engine.New()
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg, Engine: eng})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	ev := commandTestEvent798(event.KindGroupMessage, "/shared", "u")
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("same-name commands across plugins: alpha=%d beta=%d, want 1/1", hitsA.Load(), hitsB.Load())
	}
	if got, _ := ids.Load("alpha"); got != "alpha/shared/group_message" {
		t.Fatalf("alpha handler ID = %v", got)
	}
	if got, _ := ids.Load("beta"); got != "beta/shared/group_message" {
		t.Fatalf("beta handler ID = %v", got)
	}
	if err := h.DisablePlugin(ctx, "alpha"); err != nil {
		t.Fatalf("DisablePlugin(alpha): %v", err)
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("Process after disable: %v", err)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 2 {
		t.Fatalf("after disabling alpha: alpha=%d beta=%d, want 1/2", hitsA.Load(), hitsB.Load())
	}

	// Setup 中途失败：此前通过 helper 注册的 matcher 必须随 Host 注册分组一起回滚。
	var rollbackHits atomic.Int32
	rollbackReg := NewRegistry()
	if err := rollbackReg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("broken", ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				if err := RegisterCommand(pctx, command.Definition{Name: "first"}, func(*engine.Context) error {
					rollbackHits.Add(1)
					return nil
				}, event.KindGroupMessage); err != nil {
					return nil, err
				}
				if err := RegisterCommand(pctx, command.Definition{Name: "first"}, func(*engine.Context) error {
					return nil
				}, event.KindGroupMessage); err != nil {
					return nil, err
				}
				return "broken", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register broken: %v", err)
	}
	rollbackEng := engine.New()
	h2, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: rollbackReg, Engine: rollbackEng})
	if err != nil {
		t.Fatalf("NewHost broken: %v", err)
	}
	err = h2.Start(ctx)
	if err == nil || !strings.Contains(err.Error(), `setup "broken"`) ||
		!strings.Contains(err.Error(), "RegisterCommand") ||
		!strings.Contains(err.Error(), `"first"`) ||
		!strings.Contains(err.Error(), "duplicate registration") {
		t.Fatalf("broken Start err = %v", err)
	}
	if err := rollbackEng.Process(ctx, commandTestEvent798(event.KindGroupMessage, "/first", "u")); err != nil {
		t.Fatalf("Process broken: %v", err)
	}
	if rollbackHits.Load() != 0 {
		t.Fatalf("broken Setup left partial matcher: hits=%d", rollbackHits.Load())
	}
	// 再次 Start 必须仍因同一错误失败，不能把错误当作成功后静默跳过。
	if err := h2.Start(ctx); err == nil || !strings.Contains(err.Error(), "duplicate registration") {
		t.Fatalf("second broken Start err = %v", err)
	}
}
