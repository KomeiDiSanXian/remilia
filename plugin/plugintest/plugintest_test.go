package plugintest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/plugintest"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func testManifest(name string) plugin.Manifest {
	return plugin.Manifest{
		APIVersion: plugin.APIVersion,
		Name:       name,
		Version:    "1.0.0",
		Scope:      plugin.ScopeAccount,
		Source:     plugin.SourceNative,
		Isolation:  plugin.IsolationInProc,
	}
}

type fakeTB struct {
	testing.TB
	mu       sync.Mutex
	errors   []string
	cleanups []func()
}

func (f *fakeTB) Helper() {}

func (f *fakeTB) Errorf(format string, args ...any) {
	f.mu.Lock()
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
	f.mu.Unlock()
}

func (f *fakeTB) Cleanup(fn func()) {
	f.mu.Lock()
	f.cleanups = append(f.cleanups, fn)
	f.mu.Unlock()
}

func (f *fakeTB) errorCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.errors)
}

func (f *fakeTB) errorText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.errors, "\n")
}

func (f *fakeTB) runCleanups() {
	f.mu.Lock()
	cleanups := append([]func(){}, f.cleanups...)
	f.mu.Unlock()
	for i := len(cleanups) - 1; i >= 0; i-- {
		cleanups[i]()
	}
}

func sendAndAssertReply(t *testing.T, env *plugintest.Environment, text, want string) {
	t.Helper()
	env.Outbox().Reset()
	if err := env.SendMessage(text); err != nil {
		t.Fatalf("SendMessage(%q): %v", text, err)
	}
	env.AssertReply(want)
}

func TestSampleNativePluginThroughEnvironment(t *testing.T) {
	desc := func() *plugin.Descriptor {
		inst := &sampleInstance{}
		return &plugin.Descriptor{
			Manifest: testManifest("hello"),
			Setup: func(pctx *plugin.Context) (any, error) {
				if pctx.Engine == nil {
					return nil, errors.New("engine is required")
				}
				def := command.Definition{
					Name:     "hello",
					Usage:    "/hello [name]",
					Summary:  "打招呼",
					Category: "示例",
				}
				for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
					pctx.Engine.OnDefinition(kind, def).ID("hello/" + string(kind)).Handle(func(c *engine.Context) error {
						name := "world"
						if args := c.Args(); len(args) > 0 {
							name = args[0]
						}
						inst.replies++
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "hello, " + name})
					})
				}
				return inst, nil
			},
			Teardown: func(*plugin.Context) error { return nil },
		}
	}

	env := plugintest.New(t)
	if err := env.Install(desc()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if env.Generation() == 0 {
		t.Fatal("Generation = 0 after Start")
	}
	if _, ok := env.Instance("hello"); !ok {
		t.Fatal("hello instance missing after Start")
	}

	if err := env.SendMessage("/hello Remilia"); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	env.AssertReply("hello, Remilia")
	if !env.Outbox().HasMessage("hello, Remilia") {
		t.Fatal("Outbox.HasMessage(exact) = false")
	}
	if !env.Outbox().HasMessageContaining("Remilia") {
		t.Fatal("Outbox.HasMessageContaining = false")
	}
	env.Outbox().Reset()
	env.AssertNoReplies()
	if len(env.Outbox().Effects()) != 0 {
		t.Fatal("Outbox not empty after Reset")
	}

	if err := env.SendGroupMessage("group-1", "/hello"); err != nil {
		t.Fatalf("SendGroupMessage: %v", err)
	}
	if err := env.SendPrivateMessage("private-1", "/hello 世界"); err != nil {
		t.Fatalf("SendPrivateMessage: %v", err)
	}
	env.AssertReplies("hello, world", "hello, 世界")

	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := env.Start(); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Start after Close = %v, want closed error", err)
	}
	if err := env.Stop(); err != nil {
		t.Fatalf("Stop after Close: %v", err)
	}
}

type sampleInstance struct {
	replies int
}

func TestEventInjectionReachesCommandAndEventHandlers(t *testing.T) {
	account := identity.AccountRef{Tenant: "tenant-a", Platform: "platform-a", Account: "acc-a"}
	var mu sync.Mutex
	var seen []event.Event
	record := func(ev event.Event) {
		mu.Lock()
		seen = append(seen, ev)
		mu.Unlock()
	}
	desc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("inject"),
			Setup: func(pctx *plugin.Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "ping").ID("inject/group-ping").Handle(func(c *engine.Context) error {
					record(c.Event())
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
				})
				pctx.Engine.OnCommand(event.KindPrivateMessage, "ping").ID("inject/private-ping").Handle(func(c *engine.Context) error {
					record(c.Event())
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
				})
				pctx.Engine.On(event.KindGroupMessage, func(c *engine.Context) bool {
					return strings.HasPrefix(event.Content(c.Event()), "note:")
				}).ID("inject/note").Handle(func(c *engine.Context) error {
					record(c.Event())
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "noted"})
				})
				pctx.Engine.On(event.KindMemberJoin).ID("inject/join").Handle(func(c *engine.Context) error {
					record(c.Event())
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "welcome"})
				})
				return "inject-instance", nil
			},
		}
	}

	env := plugintest.New(t,
		plugintest.WithAccount(account),
		plugintest.WithService("platform", "fake-platform"),
	)
	if got := env.Account(); got != account {
		t.Fatalf("Account = %+v, want %+v", got, account)
	}
	if got, ok := env.Service("platform"); !ok || got != "fake-platform" {
		t.Fatalf("Service(platform) = %#v/%v", got, ok)
	}
	if value, ok := env.Service("missing"); ok || value != nil {
		t.Fatalf("Service(missing) = %#v/%v, want nil/false", value, ok)
	}
	if env.Engine() == nil || env.Host() == nil || env.Registry() == nil || env.Bus() == nil {
		t.Fatal("environment accessors must be non-nil")
	}
	if err := env.Install(desc()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := env.SendMessage("note: hello"); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	env.AssertReply("noted")
	env.Outbox().Reset()
	if err := env.SendGroupMessage("g-42", "/ping"); err != nil {
		t.Fatalf("SendGroupMessage: %v", err)
	}
	env.AssertReply("pong")
	env.Outbox().Reset()
	if err := env.SendPrivateMessage("p-7", "/ping"); err != nil {
		t.Fatalf("SendPrivateMessage: %v", err)
	}
	env.AssertReply("pong")
	env.Outbox().Reset()
	custom := event.Event{
		Kind:     event.KindMemberJoin,
		Chat:     event.Chat{ID: "g-join", IsGroup: true},
		NativeID: "native-custom",
	}
	if err := env.Emit(custom); err != nil {
		t.Fatalf("Emit(custom): %v", err)
	}
	env.AssertReply("welcome")

	mu.Lock()
	got := append([]event.Event(nil), seen...)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("handled events = %d, want 4", len(got))
	}
	for i, ev := range got {
		if ev.Schema != event.SchemaVersion {
			t.Fatalf("seen[%d].Schema = %d, want %d", i, ev.Schema, event.SchemaVersion)
		}
		if ev.Tenant != account.Tenant || ev.Platform != account.Platform || ev.Account != account.Account {
			t.Fatalf("seen[%d] account fields = %s/%s/%s", i, ev.Tenant, ev.Platform, ev.Account)
		}
		if ev.ID == "" || ev.DedupKey == "" || ev.Seq == 0 || ev.NativeID == "" {
			t.Fatalf("seen[%d] missing defaults: %+v", i, ev)
		}
		if ev.OccurredAt.IsZero() || ev.ReceivedAt.IsZero() {
			t.Fatalf("seen[%d] missing timestamps: %+v", i, ev)
		}
		if ev.Seq != uint64(i+1) {
			t.Fatalf("seen[%d].Seq = %d, want %d", i, ev.Seq, i+1)
		}
	}
	if got[0].Kind != event.KindGroupMessage || !got[0].Chat.IsGroup || got[0].Chat.ID == "" {
		t.Fatalf("default SendMessage event = %+v", got[0])
	}
	if got[1].Kind != event.KindGroupMessage || got[1].Chat.ID != "g-42" || !got[1].Chat.IsGroup {
		t.Fatalf("SendGroupMessage event = %+v", got[1])
	}
	if got[2].Kind != event.KindPrivateMessage || got[2].Chat.ID != "p-7" || !got[2].Chat.IsDM {
		t.Fatalf("SendPrivateMessage event = %+v", got[2])
	}
	if got[3].Kind != event.KindMemberJoin || got[3].Chat.ID != "g-join" || got[3].NativeID != "native-custom" {
		t.Fatalf("custom Emit event = %+v", got[3])
	}

	if err := env.Emit(event.Event{Schema: event.SchemaVersion + 1}); err == nil || !strings.Contains(err.Error(), "invalid event") {
		t.Fatalf("Emit(invalid schema) = %v, want invalid event error", err)
	}
	if err := env.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := env.SendMessage("/ping"); err == nil || !strings.Contains(err.Error(), "not started") {
		t.Fatalf("SendMessage after Stop = %v, want not started", err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := env.SendMessage("/ping"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("SendMessage after Close = %v, want closed", err)
	}
}

func TestEventDefaultsAreDeterministicAcrossEnvironments(t *testing.T) {
	type captured struct {
		id       string
		dedupKey string
		seq      uint64
		occurred time.Time
		chatID   string
	}
	run := func() captured {
		var got captured
		env := plugintest.New(t)
		if err := env.Install(&plugin.Descriptor{
			Manifest: testManifest("deterministic"),
			Setup: func(pctx *plugin.Context) (any, error) {
				pctx.Engine.On(event.KindGroupMessage).ID("deterministic/any").Handle(func(c *engine.Context) error {
					ev := c.Event()
					got = captured{
						id:       ev.ID,
						dedupKey: ev.DedupKey,
						seq:      ev.Seq,
						occurred: ev.OccurredAt,
						chatID:   ev.Chat.ID,
					}
					return nil
				})
				return "instance", nil
			},
		}); err != nil {
			t.Fatalf("Install: %v", err)
		}
		if err := env.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := env.SendMessage("hello"); err != nil {
			t.Fatalf("SendMessage: %v", err)
		}
		if err := env.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		return got
	}
	first := run()
	second := run()
	if first != second {
		t.Fatalf("event defaults are not deterministic: first=%+v second=%+v", first, second)
	}
	if first.id != "evt-1" || first.seq != 1 {
		t.Fatalf("first event id/seq = %q/%d, want evt-1/1", first.id, first.seq)
	}
	if first.dedupKey == "" || first.occurred.IsZero() || first.chatID == "" {
		t.Fatalf("event defaults missing: %+v", first)
	}
}

func TestConfigSchemaDefaultsReloadAndRecovery(t *testing.T) {
	var setups atomic.Int32
	var reloadCalls atomic.Int32
	desc := func() *plugin.Descriptor {
		holder := &configInstance{}
		return &plugin.Descriptor{
			Manifest: testManifest("configurable"),
			ConfigSchema: []plugin.ConfigField{
				{Key: "greeting", Type: plugin.ConfigTypeString, Default: "hi"},
				{Key: "mode", Type: plugin.ConfigTypeString, Required: true},
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				setups.Add(1)
				holder.mode, _ = pctx.Config["mode"].(string)
				holder.greeting, _ = pctx.Config["greeting"].(string)
				pctx.Engine.OnCommand(event.KindGroupMessage, "cfg").ID("configurable/cfg").Handle(func(c *engine.Context) error {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: holder.greeting + ":" + holder.mode})
				})
				return holder, nil
			},
			Reload: func(prev any, pctx *plugin.Context) (any, error) {
				reloadCalls.Add(1)
				mode, _ := pctx.Config["mode"].(string)
				if mode == "boom" {
					return nil, errors.New("reload boom")
				}
				inst, ok := prev.(*configInstance)
				if !ok {
					return nil, errors.New("unexpected instance type")
				}
				inst.mode = mode
				inst.greeting, _ = pctx.Config["greeting"].(string)
				return inst, nil
			},
		}
	}

	env := plugintest.New(t, plugintest.WithConfig("configurable", map[string]any{"mode": "fast"}))
	if err := env.Install(desc()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	firstAny, ok := env.Instance("configurable")
	if !ok {
		t.Fatal("configurable instance missing")
	}
	first, ok := firstAny.(*configInstance)
	if !ok || first.mode != "fast" || first.greeting != "hi" {
		t.Fatalf("initial instance = %#v, want fast/hi", firstAny)
	}
	generation := env.Generation()
	sendAndAssertReply(t, env, "/cfg", "hi:fast")

	if err := env.ReloadConfig("configurable", map[string]any{"mode": "safe", "greeting": "welcome"}); err != nil {
		t.Fatalf("ReloadConfig(valid): %v", err)
	}
	if reloadCalls.Load() != 1 {
		t.Fatalf("reload calls = %d, want 1", reloadCalls.Load())
	}
	if env.Generation() != generation {
		t.Fatalf("Generation changed on ReloadConfig: %d -> %d", generation, env.Generation())
	}
	secondAny, ok := env.Instance("configurable")
	if !ok {
		t.Fatal("configurable instance missing after ReloadConfig")
	}
	if secondAny.(*configInstance).mode != "safe" || secondAny.(*configInstance).greeting != "welcome" {
		t.Fatalf("instance config after in-place reload = %#v", secondAny)
	}
	sendAndAssertReply(t, env, "/cfg", "welcome:safe")

	beforeInvalid := secondAny
	if err := env.ReloadConfig("configurable", map[string]any{"greeting": "missing-mode"}); err == nil ||
		!strings.Contains(err.Error(), "configurable") || !strings.Contains(err.Error(), "config") {
		t.Fatalf("ReloadConfig(invalid) = %v, want config context error", err)
	}
	afterInvalid, _ := env.Instance("configurable")
	if afterInvalid != beforeInvalid {
		t.Fatalf("invalid ReloadConfig replaced instance: %#v -> %#v", beforeInvalid, afterInvalid)
	}
	sendAndAssertReply(t, env, "/cfg", "welcome:safe")

	if err := env.ReloadConfig("configurable", map[string]any{"mode": "boom", "greeting": "changed"}); err == nil ||
		!strings.Contains(err.Error(), "reload boom") {
		t.Fatalf("ReloadConfig(failing hook) = %v, want reload boom", err)
	}
	afterFailedHook, _ := env.Instance("configurable")
	if afterFailedHook != beforeInvalid {
		t.Fatalf("failed in-place reload replaced instance: %#v -> %#v", beforeInvalid, afterFailedHook)
	}
	sendAndAssertReply(t, env, "/cfg", "welcome:safe")

	reloadBefore := reloadCalls.Load()
	if err := env.Reload("configurable"); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if reloadCalls.Load() != reloadBefore+1 {
		t.Fatalf("Reload calls = %d, want %d", reloadCalls.Load(), reloadBefore+1)
	}
	sendAndAssertReply(t, env, "/cfg", "welcome:safe")

	invalidEnv := plugintest.New(t, plugintest.WithConfig("configurable", map[string]any{"mode": 42}))
	if err := invalidEnv.Install(desc()); err != nil {
		t.Fatalf("Install(invalid env): %v", err)
	}
	if err := invalidEnv.Start(); err == nil ||
		!strings.Contains(err.Error(), "configurable") || !strings.Contains(err.Error(), "config") {
		t.Fatalf("Start(invalid config) = %v, want plugin/config context", err)
	}
	if _, ok := invalidEnv.Instance("configurable"); ok {
		t.Fatal("instance exists after invalid config Start")
	}
	if invalidEnv.Generation() != 0 {
		t.Fatalf("Generation = %d after invalid config Start, want 0", invalidEnv.Generation())
	}
	if err := invalidEnv.SendMessage("/cfg"); err == nil || !strings.Contains(err.Error(), "not started") {
		t.Fatalf("SendMessage after failed Start = %v, want not started", err)
	}
	if err := invalidEnv.Close(); err != nil {
		t.Fatalf("Close(invalid env): %v", err)
	}
	if err := invalidEnv.Close(); err != nil {
		t.Fatalf("second Close(invalid env): %v", err)
	}
}

type configInstance struct {
	mode     string
	greeting string
}

func TestConfigWithoutSchemaPassesThroughAndEmptyConfigWorks(t *testing.T) {
	var raw map[string]any
	desc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("rawconfig"),
			Setup: func(pctx *plugin.Context) (any, error) {
				raw = pctx.Config
				return "raw", nil
			},
		}
	}
	env := plugintest.New(t, plugintest.WithConfig("rawconfig", map[string]any{"owner": "42"}))
	if err := env.Install(desc()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if raw["owner"] != "42" {
		t.Fatalf("raw config = %#v, want owner=42", raw)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var empty map[string]any
	emptyDesc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("emptyconfig"),
			Setup: func(pctx *plugin.Context) (any, error) {
				empty = pctx.Config
				return "empty", nil
			},
		}
	}
	emptyEnv := plugintest.New(t, plugintest.WithConfig("emptyconfig", nil))
	if err := emptyEnv.Install(emptyDesc()); err != nil {
		t.Fatalf("Install(empty): %v", err)
	}
	if err := emptyEnv.Start(); err != nil {
		t.Fatalf("Start(empty): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("empty config = %#v, want empty map", empty)
	}
	if err := emptyEnv.Close(); err != nil {
		t.Fatalf("Close(empty): %v", err)
	}
}

func TestFailedSetupLeavesEnvironmentClean(t *testing.T) {
	var hits atomic.Int32
	desc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("broken"),
			Setup: func(pctx *plugin.Context) (any, error) {
				pctx.Engine.OnCommand(event.KindGroupMessage, "broken").ID("broken/cmd").Handle(func(*engine.Context) error {
					hits.Add(1)
					return nil
				})
				return nil, errors.New("setup boom")
			},
		}
	}
	env := plugintest.New(t)
	if err := env.Install(desc()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err == nil ||
		!strings.Contains(err.Error(), "broken") || !strings.Contains(err.Error(), "setup boom") {
		t.Fatalf("Start = %v, want plugin/setup context", err)
	}
	if env.Generation() != 0 {
		t.Fatalf("Generation = %d after failed Start, want 0", env.Generation())
	}
	if _, ok := env.Instance("broken"); ok {
		t.Fatal("instance exists after failed Setup")
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         "evt",
		DedupKey:   "dedup",
		NativeID:   "native",
		Tenant:     env.Account().Tenant,
		Platform:   env.Account().Platform,
		Account:    env.Account().Account,
		Kind:       event.KindGroupMessage,
		OccurredAt: now,
		ReceivedAt: now,
		Seq:        1,
		Chat:       event.Chat{ID: "chat", IsGroup: true},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: "/broken"}},
	}
	if err := env.Engine().Process(context.Background(), ev); err != nil {
		t.Fatalf("Engine.Process after failed Start: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("matcher from failed Setup still executed: hits=%d", hits.Load())
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestStateFixturesDefaultAndDeclaredNamespaceOwnership(t *testing.T) {
	ctx := context.Background()
	defaultDesc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("defaultstate"),
			Setup: func(pctx *plugin.Context) (any, error) {
				if err := pctx.State.Put(ctx, "prefs", "theme", []byte("dark")); err != nil {
					return nil, err
				}
				pctx.Engine.OnCommand(event.KindGroupMessage, "prefs").ID("defaultstate/prefs").Handle(func(c *engine.Context) error {
					raw, err := pctx.State.Get(c.Context(), "prefs", "theme")
					if err != nil {
						return err
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: string(raw)})
				})
				return "default-instance", nil
			},
		}
	}
	declaredManifest := testManifest("declaredstate")
	declaredManifest.StateNamespaces = []string{"declared.data"}
	declaredDesc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: declaredManifest,
			Setup: func(pctx *plugin.Context) (any, error) {
				if err := pctx.State.Put(ctx, "declared.data", "k", []byte("initial")); err != nil {
					return nil, err
				}
				pctx.Engine.OnCommand(event.KindGroupMessage, "read").ID("declaredstate/read").Handle(func(c *engine.Context) error {
					raw, err := pctx.State.Get(c.Context(), "declared.data", "k")
					if err != nil {
						return err
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: string(raw)})
				})
				return "declared-instance", nil
			},
		}
	}

	env := plugintest.New(t)
	if err := env.Install(defaultDesc()); err != nil {
		t.Fatalf("Install(default): %v", err)
	}
	if err := env.Install(declaredDesc()); err != nil {
		t.Fatalf("Install(declared): %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	raw, err := env.State().Get(ctx, "plugin/defaultstate/prefs", "theme")
	if err != nil || string(raw) != "dark" {
		t.Fatalf("raw default state = (%q, %v), want dark", raw, err)
	}
	defaultState := env.PluginState("defaultstate")
	if got, err := defaultState.Get(ctx, "prefs", "theme"); err != nil || string(got) != "dark" {
		t.Fatalf("PluginState(default) Get = (%q, %v)", got, err)
	}
	if err := defaultState.Put(ctx, "settings", "x", []byte("y")); err != nil {
		t.Fatalf("PluginState(default) Put: %v", err)
	}
	raw, err = env.State().Get(ctx, "plugin/defaultstate/settings", "x")
	if err != nil || string(raw) != "y" {
		t.Fatalf("raw default mapped state = (%q, %v), want y", raw, err)
	}
	if err := defaultState.Put(ctx, "prefs", "theme", []byte("light")); err != nil {
		t.Fatalf("PluginState(default) update: %v", err)
	}
	sendAndAssertReply(t, env, "/prefs", "light")

	for _, ns := range []string{"declared.data", "qos", "fsm", "plugin/other/x"} {
		if _, err := defaultState.Get(ctx, ns, "k"); !errors.Is(err, plugin.ErrStateNamespaceForbidden) {
			t.Fatalf("PluginState(default).Get(%q) err = %v, want ErrStateNamespaceForbidden", ns, err)
		}
	}

	raw, err = env.State().Get(ctx, "declared.data", "k")
	if err != nil || string(raw) != "initial" {
		t.Fatalf("raw declared state = (%q, %v), want initial", raw, err)
	}
	declaredState := env.PluginState("declaredstate")
	if got, err := declaredState.Get(ctx, "declared.data", "k"); err != nil || string(got) != "initial" {
		t.Fatalf("PluginState(declared) Get = (%q, %v)", got, err)
	}
	if err := declaredState.Put(ctx, "declared.data", "k", []byte("updated")); err != nil {
		t.Fatalf("PluginState(declared) Put: %v", err)
	}
	sendAndAssertReply(t, env, "/read", "updated")

	if err := declaredState.Put(ctx, "declared.data/sub", "k", []byte("sub")); err != nil {
		t.Fatalf("PluginState(declared) child namespace Put: %v", err)
	}
	raw, err = env.State().Get(ctx, "declared.data/sub", "k")
	if err != nil || string(raw) != "sub" {
		t.Fatalf("raw declared child state = (%q, %v), want sub", raw, err)
	}
	for _, ns := range []string{"undeclared", "qos", "fsm"} {
		if _, err := declaredState.Get(ctx, ns, "k"); !errors.Is(err, plugin.ErrStateNamespaceForbidden) {
			t.Fatalf("PluginState(declared).Get(%q) err = %v, want ErrStateNamespaceForbidden", ns, err)
		}
	}
	if err := declaredState.Put(ctx, "interaction", "tok", []byte("1")); err != nil {
		t.Fatalf("PluginState shared interaction namespace Put: %v", err)
	}
	raw, err = env.State().Get(ctx, "interaction", "tok")
	if err != nil || string(raw) != "1" {
		t.Fatalf("raw interaction state = (%q, %v), want 1", raw, err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestManifestAndCapabilityVisibility(t *testing.T) {
	manifest := testManifest("caps")
	manifest.Description = "capability demo"
	manifest.Capabilities = []plugin.Capability{plugin.CapabilityState, plugin.CapabilityConfig}
	env := plugintest.New(t)
	if err := env.Install(&plugin.Descriptor{Manifest: manifest}); err != nil {
		t.Fatalf("Install(caps): %v", err)
	}
	if err := env.Install(&plugin.Descriptor{Manifest: testManifest("nocaps")}); err != nil {
		t.Fatalf("Install(nocaps): %v", err)
	}
	got, ok := env.Manifest("caps")
	if !ok {
		t.Fatal("Manifest(caps) not found")
	}
	if got.Name != "caps" || got.Description != "capability demo" || len(got.Capabilities) != 2 {
		t.Fatalf("Manifest(caps) = %+v", got)
	}
	if !env.HasCapability("caps", plugin.CapabilityState) || !env.HasCapability("caps", plugin.CapabilityConfig) {
		t.Fatal("declared capabilities not visible")
	}
	if env.HasCapability("caps", plugin.CapabilityHTTP) {
		t.Fatal("undeclared capability reported present")
	}
	if env.HasCapability("nocaps", plugin.CapabilityState) {
		t.Fatal("empty manifest reported capability")
	}
	if env.HasCapability("missing", plugin.CapabilityState) {
		t.Fatal("missing plugin reported capability")
	}
	if _, ok := env.Manifest("missing"); ok {
		t.Fatal("Manifest(missing) found")
	}
	got.Capabilities[0] = plugin.CapabilityHTTP
	if !env.HasCapability("caps", plugin.CapabilityState) {
		t.Fatal("Manifest copy mutation leaked into registry")
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

type dependencyNotification struct {
	event plugin.DependencyChangedEvent
	value any
	ok    bool
}

func receiveDependencyNotification(t *testing.T, ch <-chan dependencyNotification) dependencyNotification {
	t.Helper()
	select {
	case n := <-ch:
		return n
	default:
		t.Fatal("expected dependency notification on channel")
		return dependencyNotification{}
	}
}

func dependencyStatusFor(statuses []plugin.DependencyStatus, pluginName, depName string) (plugin.DependencyStatus, bool) {
	for _, status := range statuses {
		if status.Plugin == pluginName && status.Name == depName {
			return status, true
		}
	}
	return plugin.DependencyStatus{}, false
}

func TestDependencyFixturesServicesAndNotifications(t *testing.T) {
	type platformService struct{ name string }
	platform := &platformService{name: "fake-platform"}
	var baseSeq atomic.Int32

	baseDesc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("base"),
			Setup: func(*plugin.Context) (any, error) {
				return fmt.Sprintf("base-%d", baseSeq.Add(1)), nil
			},
		}
	}
	requiredManifest := testManifest("required")
	requiredManifest.Deps = []string{"base"}
	var requiredSawBase any
	var requiredResolved plugin.ServiceInstance
	var requiredResolvedOK bool
	var requiredSawPlatform any
	requiredDesc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: requiredManifest,
			Setup: func(pctx *plugin.Context) (any, error) {
				requiredSawBase, _ = pctx.Services["base"]
				requiredSawPlatform, _ = pctx.Services["platform"]
				requiredResolved, requiredResolvedOK = pctx.ResolveDep("base")
				pctx.Engine.OnCommand(event.KindGroupMessage, "req").ID("required/req").Handle(func(c *engine.Context) error {
					platformName := ""
					if svc, ok := pctx.Services["platform"].(*platformService); ok {
						platformName = svc.name
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("%v|%s", pctx.Services["base"], platformName)})
				})
				return "required-instance", nil
			},
		}
	}

	env := plugintest.New(t, plugintest.WithService("platform", platform))
	if err := env.Install(baseDesc()); err != nil {
		t.Fatalf("Install(base): %v", err)
	}
	if err := env.Install(requiredDesc()); err != nil {
		t.Fatalf("Install(required): %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if requiredSawBase != "base-1" {
		t.Fatalf("required saw base = %#v, want base-1", requiredSawBase)
	}
	if requiredSawPlatform != platform {
		t.Fatalf("required saw platform = %#v, want injected pointer", requiredSawPlatform)
	}
	if !requiredResolvedOK || requiredResolved.Value != "base-1" {
		t.Fatalf("required ResolveDep = %+v/%v, want base-1/true", requiredResolved, requiredResolvedOK)
	}
	status, ok := dependencyStatusFor(env.DependencyStatus(), "required", "base")
	if !ok {
		t.Fatalf("DependencyStatus missing required/base: %+v", env.DependencyStatus())
	}
	if !status.Present || status.Stale || !status.Known {
		t.Fatalf("required/base status = %+v, want present=true stale=false known=true", status)
	}
	if status.Injected == 0 || status.Current == 0 {
		t.Fatalf("required/base generations = %+v", status)
	}
	sendAndAssertReply(t, env, "/req", "base-1|fake-platform")
	if err := env.Reload("base"); err == nil || !strings.Contains(err.Error(), "required by") {
		t.Fatalf("Reload(required dep) = %v, want required-by error", err)
	}
	if err := env.Disable("base"); err == nil || !strings.Contains(err.Error(), "required by") {
		t.Fatalf("Disable(required dep) = %v, want required-by error", err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 可选依赖完全缺失时容忍并正常启动。
	var absentHadDep, absentResolveOK bool
	absentManifest := testManifest("optional-absent")
	absentManifest.OptionalDeps = []string{"missing-opt"}
	absentDesc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: absentManifest,
			Setup: func(pctx *plugin.Context) (any, error) {
				_, absentHadDep = pctx.Services["missing-opt"]
				_, absentResolveOK = pctx.ResolveDep("missing-opt")
				return "absent-instance", nil
			},
		}
	}
	absentEnv := plugintest.New(t)
	if err := absentEnv.Install(absentDesc()); err != nil {
		t.Fatalf("Install(optional-absent): %v", err)
	}
	if err := absentEnv.Start(); err != nil {
		t.Fatalf("Start(optional-absent): %v", err)
	}
	if absentHadDep || absentResolveOK {
		t.Fatalf("absent optional dep injected=%v resolved=%v, want false/false", absentHadDep, absentResolveOK)
	}
	if err := absentEnv.Close(); err != nil {
		t.Fatalf("Close(optional-absent): %v", err)
	}

	// 必选依赖缺失导致 Start 失败并带上下文。
	missingManifest := testManifest("missing-client")
	missingManifest.Deps = []string{"missing-dep"}
	missingEnv := plugintest.New(t)
	if err := missingEnv.Install(&plugin.Descriptor{Manifest: missingManifest}); err != nil {
		t.Fatalf("Install(missing): %v", err)
	}
	if err := missingEnv.Start(); err == nil ||
		!strings.Contains(err.Error(), "missing-client") || !strings.Contains(err.Error(), "missing-dep") {
		t.Fatalf("Start(missing dep) = %v, want plugin/dependency context", err)
	}
	if err := missingEnv.Close(); err != nil {
		t.Fatalf("Close(missing): %v", err)
	}

	// 可选依赖存在时注入，并通过 Bus/ResolveDep 观测 reload/disable/enable。
	var optSeq atomic.Int32
	notifications := make(chan dependencyNotification, 16)
	optDesc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("opt"),
			Setup: func(*plugin.Context) (any, error) {
				return fmt.Sprintf("opt-%d", optSeq.Add(1)), nil
			},
		}
	}
	consumerManifest := testManifest("consumer")
	consumerManifest.OptionalDeps = []string{"opt"}
	var initialOptional any
	var consumerSetups atomic.Int32
	consumerDesc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: consumerManifest,
			Setup: func(pctx *plugin.Context) (any, error) {
				consumerSetups.Add(1)
				initialOptional = pctx.Services["opt"]
				if pctx.Bus == nil {
					return nil, errors.New("consumer bus is nil")
				}
				pctx.Bus.Subscribe(plugin.TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
					ev, ok := payload.(plugin.DependencyChangedEvent)
					if !ok || ev.Plugin != "consumer" || ev.Name != "opt" {
						return nil
					}
					inst, ok := pctx.ResolveDep(ev.Name)
					notifications <- dependencyNotification{event: ev, value: inst.Value, ok: ok}
					return nil
				})
				pctx.Engine.OnCommand(event.KindGroupMessage, "opt").ID("consumer/opt").Handle(func(c *engine.Context) error {
					value := "none"
					if inst, ok := pctx.ResolveDep("opt"); ok {
						value = fmt.Sprintf("%v", inst.Value)
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: value})
				})
				return "consumer-instance", nil
			},
		}
	}
	depEnv := plugintest.New(t)
	if err := depEnv.Install(optDesc()); err != nil {
		t.Fatalf("Install(opt): %v", err)
	}
	if err := depEnv.Install(consumerDesc()); err != nil {
		t.Fatalf("Install(consumer): %v", err)
	}
	if err := depEnv.Start(); err != nil {
		t.Fatalf("Start(deps): %v", err)
	}
	if initialOptional != "opt-1" {
		t.Fatalf("consumer initial optional = %#v, want opt-1", initialOptional)
	}
	status, ok = dependencyStatusFor(depEnv.DependencyStatus(), "consumer", "opt")
	if !ok || !status.Present || status.Stale {
		t.Fatalf("consumer/opt initial status = %+v/%v, want present non-stale", status, ok)
	}
	sendAndAssertReply(t, depEnv, "/opt", "opt-1")

	if err := depEnv.Reload("opt"); err != nil {
		t.Fatalf("Reload(opt): %v", err)
	}
	reloaded := receiveDependencyNotification(t, notifications)
	if reloaded.event.Present != true || reloaded.event.Reason != "reloaded" || !reloaded.ok || reloaded.value != "opt-2" {
		t.Fatalf("reload notification = %+v, want present/reloaded/opt-2", reloaded)
	}
	status, ok = dependencyStatusFor(depEnv.DependencyStatus(), "consumer", "opt")
	if !ok || !status.Present || !status.Stale {
		t.Fatalf("consumer/opt after reload status = %+v/%v, want present stale", status, ok)
	}
	sendAndAssertReply(t, depEnv, "/opt", "opt-2")

	if err := depEnv.Disable("opt"); err != nil {
		t.Fatalf("Disable(opt): %v", err)
	}
	disabled := receiveDependencyNotification(t, notifications)
	if disabled.event.Present || disabled.event.Reason != "disabled" || disabled.ok || disabled.value != nil {
		t.Fatalf("disable notification = %+v, want absent/disabled", disabled)
	}
	status, ok = dependencyStatusFor(depEnv.DependencyStatus(), "consumer", "opt")
	if !ok || status.Present || !status.Stale {
		t.Fatalf("consumer/opt after disable status = %+v/%v, want absent stale", status, ok)
	}
	sendAndAssertReply(t, depEnv, "/opt", "none")

	if err := depEnv.Enable("opt"); err != nil {
		t.Fatalf("Enable(opt): %v", err)
	}
	enabled := receiveDependencyNotification(t, notifications)
	if !enabled.event.Present || enabled.event.Reason != "enabled" || !enabled.ok || enabled.value != "opt-3" {
		t.Fatalf("enable notification = %+v, want present/enabled/opt-3", enabled)
	}
	sendAndAssertReply(t, depEnv, "/opt", "opt-3")
	if consumerSetups.Load() != 1 {
		t.Fatalf("consumer setups = %d, want 1 (must not be re-run for optional dependency changes)", consumerSetups.Load())
	}
	if err := depEnv.Close(); err != nil {
		t.Fatalf("Close(deps): %v", err)
	}
}

type runInstance struct {
	count int
}

func TestLifecycleHelpersStopDisableEnableRestartAndCloseIdempotency(t *testing.T) {
	var setups, teardowns atomic.Int32
	desc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("life"),
			Setup: func(pctx *plugin.Context) (any, error) {
				setups.Add(1)
				ctx := context.Background()
				count := 0
				raw, err := pctx.State.Get(ctx, "runs", "count")
				if err == nil {
					if _, scanErr := fmt.Sscanf(string(raw), "%d", &count); scanErr != nil {
						return nil, scanErr
					}
				} else if !errors.Is(err, state.ErrNotFound) {
					return nil, err
				}
				count++
				if err := pctx.State.Put(ctx, "runs", "count", []byte(fmt.Sprintf("%d", count))); err != nil {
					return nil, err
				}
				inst := &runInstance{count: count}
				pctx.Engine.OnCommand(event.KindGroupMessage, "runs").ID("life/runs").Handle(func(c *engine.Context) error {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("%d", inst.count)})
				})
				return inst, nil
			},
			Teardown: func(*plugin.Context) error {
				teardowns.Add(1)
				return nil
			},
		}
	}

	env := plugintest.New(t)
	if err := env.Install(desc()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	generation := env.Generation()
	if generation == 0 {
		t.Fatal("Generation = 0 after Start")
	}
	sendAndAssertReply(t, env, "/runs", "1")

	if err := env.Disable("life"); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if _, ok := env.Instance("life"); ok {
		t.Fatal("instance still loaded after Disable")
	}
	if env.Generation() != generation {
		t.Fatalf("Generation changed on Disable: %d -> %d", generation, env.Generation())
	}
	env.Outbox().Reset()
	if err := env.SendMessage("/runs"); err != nil {
		t.Fatalf("SendMessage while disabled: %v", err)
	}
	env.AssertNoReplies()
	if err := env.Reload("life"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("Reload(disabled) = %v, want disabled error", err)
	}

	if err := env.Enable("life"); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	sendAndAssertReply(t, env, "/runs", "2")
	if err := env.Reload("life"); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	sendAndAssertReply(t, env, "/runs", "3")

	if err := env.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if env.Generation() != 0 {
		t.Fatalf("Generation after Stop = %d, want 0", env.Generation())
	}
	if _, ok := env.Instance("life"); ok {
		t.Fatal("instance still loaded after Stop")
	}
	afterStopTeardowns := teardowns.Load()
	if err := env.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	if teardowns.Load() != afterStopTeardowns {
		t.Fatalf("repeated Stop ran Teardown again: %d -> %d", afterStopTeardowns, teardowns.Load())
	}

	if err := env.Start(); err != nil {
		t.Fatalf("restart Start: %v", err)
	}
	nextGeneration := env.Generation()
	if nextGeneration <= generation {
		t.Fatalf("restart Generation = %d, want > %d", nextGeneration, generation)
	}
	sendAndAssertReply(t, env, "/runs", "4")

	if err := env.Stop(); err != nil {
		t.Fatalf("Stop before Close: %v", err)
	}
	beforeCloseTeardowns := teardowns.Load()
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if teardowns.Load() != beforeCloseTeardowns {
		t.Fatalf("Close after Stop ran Teardown again: %d -> %d", beforeCloseTeardowns, teardowns.Load())
	}
	if err := env.Start(); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Start after Close = %v, want closed", err)
	}
	if err := env.Reload("life"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Reload after Close = %v, want closed", err)
	}
	if err := env.ReloadConfig("life", nil); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("ReloadConfig after Close = %v, want closed", err)
	}
	if err := env.Disable("life"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Disable after Close = %v, want closed", err)
	}
	if err := env.Enable("life"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Enable after Close = %v, want closed", err)
	}
	if err := env.Install(desc()); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Install after Close = %v, want closed", err)
	}
	if err := env.Stop(); err != nil {
		t.Fatalf("Stop after Close: %v", err)
	}
	if setups.Load() != 4 {
		t.Fatalf("setups = %d, want 4", setups.Load())
	}
}

type workerInstance struct {
	done chan struct{}
}

func newWorkerDescriptor() *plugin.Descriptor {
	inst := &workerInstance{done: make(chan struct{})}
	return &plugin.Descriptor{
		Manifest: testManifest("worker"),
		Setup: func(*plugin.Context) (any, error) {
			return inst, nil
		},
		Activate: func(pctx *plugin.Context) error {
			go func() {
				<-pctx.Ctx.Done()
				close(inst.done)
			}()
			return nil
		},
		Teardown: func(*plugin.Context) error {
			<-inst.done
			return nil
		},
	}
}

func TestStopAndCloseCancelLifecycleContextAndWaitForWorker(t *testing.T) {
	env := plugintest.New(t)
	if err := env.Register(func() *plugin.Descriptor { return newWorkerDescriptor() }); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	firstAny, ok := env.Instance("worker")
	if !ok {
		t.Fatal("worker instance missing")
	}
	first := firstAny.(*workerInstance)
	select {
	case <-first.done:
		t.Fatal("worker stopped before Stop/Close")
	default:
	}

	if err := env.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-first.done:
	default:
		t.Fatal("Stop did not cancel lifecycle context / wait for worker")
	}

	if err := env.Start(); err != nil {
		t.Fatalf("restart Start: %v", err)
	}
	secondAny, ok := env.Instance("worker")
	if !ok {
		t.Fatal("worker instance missing after restart")
	}
	second := secondAny.(*workerInstance)
	if second == first {
		t.Fatal("restart reused previous worker instance")
	}
	select {
	case <-second.done:
		t.Fatal("second worker stopped before Close")
	default:
	}

	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-second.done:
	default:
		t.Fatal("Close did not cancel lifecycle context / wait for worker")
	}
}

func TestRepeatedCreateCloseLeavesNoGoroutineGrowth(t *testing.T) {
	newEnv := func() *plugintest.Environment {
		env := plugintest.New(t, plugintest.WithSetupTimeout(-1)) // 显式覆盖默认值同样无额外 goroutine
		if err := env.Register(func() *plugin.Descriptor {
			return &plugin.Descriptor{
				Manifest: testManifest("cycle"),
				Setup:    func(*plugin.Context) (any, error) { return "cycle-instance", nil },
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		if err := env.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := env.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		return env
	}

	// 先跑一轮以稳定测试/运行时的惰性资源，再记录基线。
	_ = newEnv()
	runtime.Gosched()
	baseline := runtime.NumGoroutine()
	for i := 0; i < 8; i++ {
		_ = newEnv()
	}
	runtime.Gosched()
	if after := runtime.NumGoroutine(); after > baseline {
		t.Fatalf("goroutine leak across create/close cycles: baseline=%d after=%d", baseline, after)
	}
}

func TestOutboxExtractionAssertionsAndCleanupWithFakeTB(t *testing.T) {
	tb := &fakeTB{}
	env := plugintest.New(tb, plugintest.WithState(nil))
	tb.mu.Lock()
	cleanupCount := len(tb.cleanups)
	tb.mu.Unlock()
	if cleanupCount != 1 {
		t.Fatalf("registered cleanups = %d, want 1", cleanupCount)
	}
	if env.State() == nil {
		t.Fatal("WithState(nil) did not fall back to memory Store")
	}

	ctx := context.Background()
	out := env.Outbox()
	mustEmit := func(eff effect.Effect) {
		t.Helper()
		if err := out.Emit(ctx, eff); err != nil {
			t.Fatalf("Outbox.Emit: %v", err)
		}
	}
	mustEmit(effect.Effect{
		Action: effect.ActionSend,
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "hel"},
			{Type: event.SegmentText, Text: "lo"},
		}},
	})
	mustEmit(effect.Effect{
		Action:  effect.ActionSend,
		Message: effect.Message{Markdown: "**bold**"},
	})
	mustEmit(effect.Effect{Action: effect.ActionReact})

	effects := out.Effects()
	if len(effects) != 3 {
		t.Fatalf("Effects len = %d, want 3", len(effects))
	}
	effects[0].Message.Segments[0].Text = "mutated"
	if got := out.Texts(); !slices.Equal(got, []string{"hello", "bold", ""}) {
		t.Fatalf("Texts = %#v, want [hello bold \"\"]", got)
	}
	if !out.HasMessage("hello") || out.HasMessage("hell") {
		t.Fatal("HasMessage exact matching is wrong")
	}
	if !out.HasMessageContaining("ell") || !out.HasMessageContaining("old") || out.HasMessageContaining("zzz") {
		t.Fatal("HasMessageContaining matching is wrong")
	}

	before := tb.errorCount()
	env.AssertNoReplies()
	if tb.errorCount() != before+1 {
		t.Fatalf("AssertNoReplies recorded %d errors, want 1", tb.errorCount()-before)
	}
	before = tb.errorCount()
	env.AssertReply("wrong")
	if tb.errorCount() != before+1 {
		t.Fatalf("AssertReply mismatch recorded %d errors, want 1", tb.errorCount()-before)
	}
	before = tb.errorCount()
	env.AssertReplies("hello")
	if tb.errorCount() != before+1 {
		t.Fatalf("AssertReplies mismatch recorded %d errors, want 1", tb.errorCount()-before)
	}
	errText := tb.errorText()
	for _, want := range []string{"expected no replies", "replies differ", `"wrong"`, `"hello"`, "want 1", "got 3"} {
		if !strings.Contains(errText, want) {
			t.Fatalf("assertion errors missing %q:\n%s", want, errText)
		}
	}

	out.Reset()
	if len(out.Effects()) != 0 || len(out.Texts()) != 0 || out.HasMessage("hello") {
		t.Fatal("Outbox not cleared by Reset")
	}
	before = tb.errorCount()
	env.AssertNoReplies()
	if tb.errorCount() != before {
		t.Fatal("AssertNoReplies reported error on empty outbox")
	}
	mustEmit(effect.Effect{Message: effect.Message{Markdown: "**direct**"}})
	before = tb.errorCount()
	out.AssertReply("direct")
	if tb.errorCount() != before {
		t.Fatal("Outbox.AssertReply reported error on matching reply")
	}

	tb.runCleanups()
	if err := env.Start(); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Start after cleanup Close = %v, want closed", err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close after cleanup: %v", err)
	}
}

func TestOptionValidationAndInstallErrors(t *testing.T) {
	t.Run("invalid scope", func(t *testing.T) {
		env := plugintest.New(t, plugintest.WithScope(plugin.Scope("bogus")))
		if err := env.Start(); err == nil || !strings.Contains(err.Error(), "scope") || !strings.Contains(err.Error(), "bogus") {
			t.Fatalf("Start = %v, want invalid scope error", err)
		}
		if err := env.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	t.Run("invalid account", func(t *testing.T) {
		env := plugintest.New(t, plugintest.WithAccount(identity.AccountRef{}))
		if err := env.Start(); err == nil || !strings.Contains(err.Error(), "account") {
			t.Fatalf("Start = %v, want invalid account error", err)
		}
		if err := env.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	t.Run("empty config plugin name", func(t *testing.T) {
		env := plugintest.New(t, plugintest.WithConfig("", map[string]any{"k": "v"}))
		if err := env.Start(); err == nil || !strings.Contains(err.Error(), "WithConfig") {
			t.Fatalf("Start = %v, want WithConfig option error", err)
		}
		if err := env.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	t.Run("empty service name", func(t *testing.T) {
		env := plugintest.New(t, plugintest.WithService(" ", "value"))
		if err := env.Start(); err == nil || !strings.Contains(err.Error(), "WithService") {
			t.Fatalf("Start = %v, want WithService option error", err)
		}
		if err := env.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	t.Run("nil descriptor and factory", func(t *testing.T) {
		env := plugintest.New(t)
		if err := env.Install(nil); err == nil || !strings.Contains(err.Error(), "nil descriptor") {
			t.Fatalf("Install(nil) = %v", err)
		}
		if err := env.Register(nil); err == nil || !strings.Contains(err.Error(), "nil factory") {
			t.Fatalf("Register(nil) = %v", err)
		}
		if err := env.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	t.Run("duplicate install", func(t *testing.T) {
		env := plugintest.New(t)
		desc := &plugin.Descriptor{Manifest: testManifest("dup"), Setup: func(*plugin.Context) (any, error) { return "dup", nil }}
		if err := env.Install(desc); err != nil {
			t.Fatalf("first Install: %v", err)
		}
		if err := env.Install(desc); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("second Install = %v, want duplicate error", err)
		}
		if err := env.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	t.Run("install rejected while running and allowed after stop", func(t *testing.T) {
		env := plugintest.New(t)
		if err := env.Install(&plugin.Descriptor{
			Manifest: testManifest("first"),
			Setup:    func(*plugin.Context) (any, error) { return "first", nil },
		}); err != nil {
			t.Fatalf("Install(first): %v", err)
		}
		if err := env.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := env.Install(&plugin.Descriptor{
			Manifest: testManifest("second"),
			Setup:    func(*plugin.Context) (any, error) { return "second", nil },
		}); err == nil || !strings.Contains(err.Error(), "running") {
			t.Fatalf("Install while running = %v, want running error", err)
		}
		if err := env.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if err := env.Install(&plugin.Descriptor{
			Manifest: testManifest("second"),
			Setup:    func(*plugin.Context) (any, error) { return "second", nil },
		}); err != nil {
			t.Fatalf("Install(second after stop): %v", err)
		}
		if err := env.Start(); err != nil {
			t.Fatalf("restart Start: %v", err)
		}
		if _, ok := env.Instance("first"); !ok {
			t.Fatal("first plugin missing after restart")
		}
		if _, ok := env.Instance("second"); !ok {
			t.Fatal("second plugin missing after restart")
		}
		if err := env.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestWithStateLoggerAndPrimitives(t *testing.T) {
	custom := state.NewMemory()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	start := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	virtual := clock.NewVirtual(start)
	var nowSeen time.Time
	var idSeen string
	var firstID string
	var loggerSeen *slog.Logger
	var stateErr error
	desc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("opts"),
			Setup: func(pctx *plugin.Context) (any, error) {
				nowSeen = pctx.Now()
				idSeen = pctx.NewID("demo")
				loggerSeen = pctx.Logger
				pctx.Logger.Info("hello-from-plugin")
				stateErr = pctx.State.Put(context.Background(), "raw", "k", []byte("v"))
				return "opts-instance", nil
			},
		}
	}
	env := plugintest.New(t,
		plugintest.WithState(custom),
		plugintest.WithLogger(logger),
		plugintest.WithPrimitives(clock.Source{
			Clock:       virtual,
			Random:      clock.NewSeededRandom(7),
			IDGenerator: clock.NewSeededIDGenerator(7),
		}),
	)
	memory, ok := env.State().(*state.Memory)
	if !ok || memory != custom {
		t.Fatalf("State() = %#v, want injected custom store", env.State())
	}
	if err := env.Install(desc()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !nowSeen.Equal(start) {
		t.Fatalf("pctx.Now = %s, want %s", nowSeen, start)
	}
	if !strings.HasPrefix(idSeen, "demo-") {
		t.Fatalf("pctx.NewID = %q, want demo- prefix", idSeen)
	}
	firstID = idSeen
	if loggerSeen == nil {
		t.Fatal("pctx.Logger is nil")
	}
	if !strings.Contains(logs.String(), "hello-from-plugin") {
		t.Fatalf("injected logger output missing message: %q", logs.String())
	}
	if stateErr != nil {
		t.Fatalf("Setup state write: %v", stateErr)
	}
	raw, err := custom.Get(context.Background(), "plugin/opts/raw", "k")
	if err != nil || string(raw) != "v" {
		t.Fatalf("raw custom state = (%q, %v), want v", raw, err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 相同种子/虚拟起点的新环境产生相同 ID。
	otherDesc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("opts"),
			Setup: func(pctx *plugin.Context) (any, error) {
				idSeen = pctx.NewID("demo")
				return "opts-instance", nil
			},
		}
	}
	other := plugintest.New(t, plugintest.WithPrimitives(clock.Source{
		Clock:       clock.NewVirtual(start),
		Random:      clock.NewSeededRandom(7),
		IDGenerator: clock.NewSeededIDGenerator(7),
	}))
	if err := other.Install(otherDesc()); err != nil {
		t.Fatalf("Install(other): %v", err)
	}
	if err := other.Start(); err != nil {
		t.Fatalf("Start(other): %v", err)
	}
	if idSeen != firstID {
		t.Fatalf("deterministic primitives produced different IDs: first=%q other=%q", firstID, idSeen)
	}
	if err := other.Close(); err != nil {
		t.Fatalf("Close(other): %v", err)
	}
}

func TestConcurrentEmitAndOutboxReadsAreRaceClean(t *testing.T) {
	desc := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: testManifest("concurrent"),
			Setup: func(pctx *plugin.Context) (any, error) {
				pctx.Engine.On(event.KindGroupMessage).ID("concurrent/echo").Handle(func(c *engine.Context) error {
					text := event.Content(c.Event())
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "echo:" + text})
				})
				return "concurrent-instance", nil
			},
		}
	}
	env := plugintest.New(t)
	if err := env.Install(desc()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := env.SendMessage(fmt.Sprintf("msg-%02d", i)); err != nil {
				errs <- err
				return
			}
			_ = env.Outbox().Texts()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent SendMessage: %v", err)
	}
	texts := env.Outbox().Texts()
	if len(texts) != workers {
		t.Fatalf("captured replies = %d, want %d", len(texts), workers)
	}
	slices.Sort(texts)
	want := make([]string, workers)
	for i := 0; i < workers; i++ {
		want[i] = fmt.Sprintf("echo:msg-%02d", i)
	}
	slices.Sort(want)
	if !slices.Equal(texts, want) {
		t.Fatalf("captured replies = %v, want %v", texts, want)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
