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

func startAboutHost(t *testing.T, services map[string]any) (*plugin.Host, *engine.Engine) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, Services: services,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return h, eng
}

func runAbout(t *testing.T, eng *engine.Engine, kind event.Kind, text string) string {
	t.Helper()
	em := &captureEmitter{}
	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: kind, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "chat", IsGroup: kind == event.KindGroupMessage},
		Sender:   event.User{ID: "u"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	effects := em.snapshot()
	if len(effects) != 1 || len(effects[0].Message.Segments) != 1 {
		t.Fatalf("effects = %+v", effects)
	}
	return effects[0].Message.Segments[0].Text
}

// TestAboutUsesInjectedVersionInfo578 覆盖 #578：/about 必须读取 Host 注入的
// plugin.VersionInfo，覆盖群聊/私聊与指针形式，并与 --version 同源。
func TestAboutUsesInjectedVersionInfo578(t *testing.T) {
	injected := plugin.VersionInfo{
		Distribution: "2.9.0", Framework: "v2.9.0",
		Commit: "abc1234", Built: "2026-12-19T00:00:00Z",
	}
	for _, tc := range []struct {
		name     string
		services map[string]any
	}{
		{"value", map[string]any{plugin.ServiceVersion: injected}},
		{"pointer", map[string]any{plugin.ServiceVersion: &injected}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, eng := startAboutHost(t, tc.services)
			for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
				reply := runAbout(t, eng, kind, "/about")
				for _, want := range []string{
					"Remilia v2\n", "发行版本：2.9.0\n", "框架版本：v2.9.0\n",
					"提交：abc1234\n", "构建时间：2026-12-19T00:00:00Z\n",
					"\nGo：" + runtime.Version(), "\n平台：" + runtime.GOOS + "/" + runtime.GOARCH,
				} {
					if !strings.Contains(reply, want) {
						t.Fatalf("%s reply missing %q:\n%s", kind, want, reply)
					}
				}
				if strings.Contains(reply, "\n版本：") {
					t.Fatalf("injected service unexpectedly used build-info fallback:\n%s", reply)
				}
			}
			if alias := runAbout(t, eng, event.KindGroupMessage, "/version"); !strings.Contains(alias, "发行版本：2.9.0") {
				t.Fatalf("/version alias = %s", alias)
			}
		})
	}
}

// TestAboutVersionResolutionMatrix578 覆盖注入/部分字段/未知类型/缺失服务的确定性回退。
func TestAboutVersionResolutionMatrix578(t *testing.T) {
	platformTail := "Go：" + runtime.Version() + "\n平台：" + runtime.GOOS + "/" + runtime.GOARCH
	cases := []struct {
		name     string
		services map[string]any
		want     []string
		absent   []string
	}{
		{
			name:     "nil services falls back to build version",
			services: nil,
			want:     []string{"Remilia v2\n版本：v2.1.0\n" + platformTail},
		},
		{
			name:     "missing service key falls back to build version",
			services: map[string]any{"other": "value"},
			want:     []string{"Remilia v2\n版本：v2.1.0\n" + platformTail},
		},
		{
			name:     "wrong service type falls back safely",
			services: map[string]any{plugin.ServiceVersion: "not-version-info"},
			want:     []string{"Remilia v2\n版本：v2.1.0\n" + platformTail},
		},
		{
			name:     "nil pointer service falls back safely",
			services: map[string]any{plugin.ServiceVersion: (*plugin.VersionInfo)(nil)},
			want:     []string{"Remilia v2\n版本：v2.1.0\n" + platformTail},
		},
		{
			name:     "zero VersionInfo falls back safely",
			services: map[string]any{plugin.ServiceVersion: plugin.VersionInfo{}},
			want:     []string{"Remilia v2\n版本：v2.1.0\n" + platformTail},
		},
		{
			name: "distribution only",
			services: map[string]any{plugin.ServiceVersion: plugin.VersionInfo{
				Distribution: "2.9.0", Commit: "c0ffee",
			}},
			want:   []string{"Remilia v2\n发行版本：2.9.0\n提交：c0ffee\n" + platformTail},
			absent: []string{"框架版本：", "构建时间：", "\n版本："},
		},
		{
			name: "framework only",
			services: map[string]any{plugin.ServiceVersion: plugin.VersionInfo{
				Framework: "v2.9.0",
			}},
			want:   []string{"Remilia v2\n框架版本：v2.9.0\n" + platformTail},
			absent: []string{"发行版本：", "提交：", "构建时间：", "\n版本："},
		},
		{
			name: "commit and build time only fall back version with metadata",
			services: map[string]any{plugin.ServiceVersion: plugin.VersionInfo{
				Commit: "c0ffee", Built: "2026-12-19T00:00:00Z",
			}},
			want: []string{
				"Remilia v2\n版本：v2.1.0\n提交：c0ffee\n构建时间：2026-12-19T00:00:00Z\n" + platformTail,
			},
			absent: []string{"发行版本：", "框架版本："},
		},
		{
			name: "blank fields are treated as unavailable",
			services: map[string]any{plugin.ServiceVersion: plugin.VersionInfo{
				Distribution: "  ", Framework: "\t", Commit: " ", Built: "",
			}},
			want: []string{"Remilia v2\n版本：v2.1.0\n" + platformTail},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatAbout(tc.services, "v2.1.0")
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Fatalf("formatAbout missing %q:\n%s", want, got)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(got, absent) {
					t.Fatalf("formatAbout unexpectedly contains %q:\n%s", absent, got)
				}
			}
			if again := formatAbout(tc.services, "v2.1.0"); again != got {
				t.Fatalf("formatAbout not deterministic:\n%s\n---\n%s", got, again)
			}
		})
	}
}

// TestAboutWithoutServiceFallsBackToBuildInfo578 验证真实 Host 无 VersionInfo 服务时
// 回退到构建信息且不 panic，保留旧输出格式。
func TestAboutWithoutServiceFallsBackToBuildInfo578(t *testing.T) {
	_, eng := startAboutHost(t, nil)
	reply := runAbout(t, eng, event.KindGroupMessage, "/about")
	if !strings.HasPrefix(reply, "Remilia v2\n版本：") || !strings.Contains(reply, "\nGo："+runtime.Version()) {
		t.Fatalf("fallback reply = %q", reply)
	}
	info, ok := debug.ReadBuildInfo()
	want := formatText(resolveVersion(info, ok))
	if reply != want {
		t.Fatalf("reply = %q, want %q", reply, want)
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
