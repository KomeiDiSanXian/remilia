package about

import (
	"context"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type captureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (c *captureEmitter) Emit(_ context.Context, eff effect.Effect) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.effects = append(c.effects, eff)
	return nil
}

func (c *captureEmitter) snapshot() []effect.Effect {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]effect.Effect(nil), c.effects...)
}

// TestAboutManifestAndSetupRequiresEngine 验证插件清单与缺少 Engine 时的显式错误。
func TestAboutManifestAndSetupRequiresEngine(t *testing.T) {
	desc := New()
	if desc.Manifest.Name != "about" || desc.Manifest.Scope != plugin.ScopeAccount ||
		desc.Manifest.Source != plugin.SourceBuiltin || desc.Manifest.Isolation != plugin.IsolationInProc {
		t.Fatalf("unexpected manifest: %+v", desc.Manifest)
	}
	if desc.Setup == nil {
		t.Fatal("descriptor has no setup function")
	}
	_, err := desc.Setup(&plugin.Context{})
	if err == nil || !strings.Contains(err.Error(), "engine is required") {
		t.Fatalf("Setup without engine error = %v", err)
	}
}

// TestResolveVersionFallback 验证构建信息缺失、空版本和 (devel) 时回退 dev，正式版本原样展示。
func TestResolveVersionFallback(t *testing.T) {
	cases := []struct {
		name string
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{"no build info", nil, false, "dev"},
		{"empty version", &debug.BuildInfo{}, true, "dev"},
		{"devel", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, true, "dev"},
		{"release", &debug.BuildInfo{Main: debug.Module{Version: "v2.1.0"}}, true, "v2.1.0"},
		{"pre release", &debug.BuildInfo{Main: debug.Module{Version: "remilia-v2.1.0-rc.1"}}, true, "remilia-v2.1.0-rc.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveVersion(tc.info, tc.ok); got != tc.want {
				t.Fatalf("resolveVersion = %q, want %q", got, tc.want)
			}
		})
	}

	got := formatText("v2.1.0")
	want := "Remilia v2\n版本：v2.1.0\nGo：" + runtime.Version() + "\n平台：" + runtime.GOOS + "/" + runtime.GOARCH
	if got != want {
		t.Fatalf("formatText = %q, want %q", got, want)
	}
	if fallback := formatText("dev"); !strings.Contains(fallback, "版本：dev\n") {
		t.Fatalf("formatText fallback = %q", fallback)
	}
}

// TestAboutCommandsGroupPrivateAndAlias 验证 /about 与别名 /version 在群聊和私聊都能回复完整文本。
func TestAboutCommandsGroupPrivateAndAlias(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	if _, ok := h.Get("about"); !ok {
		t.Fatal("about plugin instance not registered")
	}

	cases := []struct {
		name string
		kind event.Kind
		text string
	}{
		{"group about", event.KindGroupMessage, "/about"},
		{"private about", event.KindPrivateMessage, "/about"},
		{"group alias", event.KindGroupMessage, "/version"},
		{"private alias", event.KindPrivateMessage, "/version"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			em := &captureEmitter{}
			ev := event.Event{
				ID: "e", DedupKey: "d", Kind: tc.kind, Seq: uint64(i + 1),
				Tenant: "t", Platform: "p", Account: "a",
				Chat:     event.Chat{ID: "chat", IsGroup: tc.kind == event.KindGroupMessage},
				Sender:   event.User{ID: "u"},
				Segments: []event.Segment{{Type: event.SegmentText, Text: tc.text}},
			}
			if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
				t.Fatalf("Process: %v", err)
			}
			effects := em.snapshot()
			if len(effects) != 1 {
				t.Fatalf("effects = %d, want 1", len(effects))
			}
			eff := effects[0]
			if eff.Action != effect.ActionSend || eff.Chat.ID != "chat" {
				t.Fatalf("unexpected effect target: %+v", eff)
			}
			if len(eff.Message.Segments) != 1 || eff.Message.Segments[0].Type != event.SegmentText {
				t.Fatalf("unexpected segments: %+v", eff.Message.Segments)
			}
			reply := eff.Message.Segments[0].Text
			for _, want := range []string{"Remilia v2\n版本：", "\nGo：" + runtime.Version(), "\n平台：" + runtime.GOOS + "/" + runtime.GOARCH} {
				if !strings.Contains(reply, want) {
					t.Fatalf("reply missing %q: %q", want, reply)
				}
			}
		})
	}
}

// TestUnknownCommandDoesNotTriggerAbout 验证未注册命令不会误触发 /about 回复。
func TestUnknownCommandDoesNotTriggerAbout(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	em := &captureEmitter{}
	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "chat"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/unknown"}},
	}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.snapshot()) != 0 {
		t.Fatalf("unexpected effects: %+v", em.snapshot())
	}
}
