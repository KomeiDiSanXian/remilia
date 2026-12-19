package pluginctrl

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func evInChat(chat, text string, role event.GroupRole) event.Event {
	e := ev(text, role)
	e.Chat.ID = chat
	return e
}

// TestPluginctrlColonChatIDsPersistAndReload547 覆盖 #547：
// off:<plugin>:<chat> 必须按第一个分隔符解析，chat ID 内含冒号时禁用状态在
// reload 后仍保留，且兼容旧的无冒号 key、保留冒号在首尾的边界。
func TestPluginctrlColonChatIDsPersistAndReload547(t *testing.T) {
	ctx := context.Background()
	st := state.NewMemory()
	cases := map[string]struct {
		plugin string
		chat   string
	}{
		"off:dice:!room:server": {"dice", "!room:server"},
		"off:dice::server":      {"dice", ":server"},
		"off:dice:room:":        {"dice", "room:"},
		"off:my-plugin_1:plain": {"my-plugin_1", "plain"},
	}
	for key := range cases {
		if err := st.Put(ctx, namespace, key, []byte("1")); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}
	p := &Plugin{store: st, off: make(map[string]map[string]bool)}
	if err := p.load(ctx); err != nil {
		t.Fatalf("load: %v", err)
	}
	for key, want := range cases {
		if !p.disabled(want.plugin, want.chat) {
			t.Fatalf("%s parsed wrong: disabled(%q,%q)=false", key, want.plugin, want.chat)
		}
	}
	if p.disabled("dice:!room", "server") {
		t.Fatal("colon chat ID was split at last colon")
	}
	if p.disabled("dice", "server") {
		t.Fatal("chat suffix was used as full chat ID")
	}
	if p.disabled("dice", "room") {
		t.Fatal("trailing-colon chat ID truncated")
	}

	// 端到端：/plugin off 写入后重启 Host（同一 state）仍保持禁用。
	reg := plugin.NewRegistry()
	if err := reg.Register(dummy); err != nil {
		t.Fatalf("Register dummy: %v", err)
	}
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register pluginctrl: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	start := func() *plugin.Host {
		t.Helper()
		h, err := plugin.NewHost(plugin.HostConfig{
			Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
			Config: map[string]map[string]any{"permission": {"admins": []any{"u"}}},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		return h
	}
	h1 := start()
	em := &emitter{}
	if err := eng.Process(engine.WithEmitter(ctx, em), evInChat("!room:server", "/plugin off a", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process off: %v", err)
	}
	if len(em.texts) != 1 || !strings.Contains(em.texts[0], "已停用 a") {
		t.Fatalf("off reply = %+v", em.texts)
	}
	if err := h1.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	h2 := start()
	t.Cleanup(func() { _ = h2.Stop(context.Background()) })
	inst, ok := h2.Get("pluginctrl")
	if !ok {
		t.Fatal("pluginctrl missing after reload")
	}
	p2 := inst.(*Plugin)
	if !p2.disabled("a", "!room:server") {
		t.Fatal("colon chat disable state lost after reload")
	}
	if p2.disabled("a", "!room") || p2.disabled("a:!room", "server") {
		t.Fatal("colon chat disable state applied to wrong key")
	}
}

// testUnloadDescriptor 构造可配置依赖/Teardown 行为的测试插件。
func testUnloadDescriptor(name string, deps []string, teardown func() error) plugin.Factory {
	return func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: name, Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
				Deps: deps,
			},
			Setup: func(*plugin.Context) (any, error) {
				if name == "a" {
					return "a-instance", nil
				}
				return name + "-instance", nil
			},
			Teardown: func(*plugin.Context) error {
				if teardown != nil {
					return teardown()
				}
				return nil
			},
		}
	}
}

func newUnloadAuditHost(t *testing.T, factories ...plugin.Factory) (*engine.Engine, *plugin.Host, *auditSink) {
	t.Helper()
	reg := plugin.NewRegistry()
	sink := &auditSink{}
	if err := reg.Register(auditDescriptor(sink)); err != nil {
		t.Fatalf("Register auditlog: %v", err)
	}
	for _, f := range factories {
		if err := reg.Register(f); err != nil {
			t.Fatalf("Register factory: %v", err)
		}
	}
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register pluginctrl: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
		Config: map[string]map[string]any{"permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h, sink
}

func assertNoUnloadSuccess(t *testing.T, sink *auditSink) {
	t.Helper()
	for _, rec := range sink.all() {
		if rec.Action != "plugin.unload" {
			continue
		}
		if rec.Meta["state"] == "unloaded" {
			t.Fatalf("failed/partial unload audited as success: %+v", rec)
		}
	}
}

func findUnloadAudit(sink *auditSink, state string) (plugin.AuditRecord, bool) {
	for _, rec := range sink.all() {
		if rec.Action == "plugin.unload" && rec.Meta["state"] == state {
			return rec, true
		}
	}
	return plugin.AuditRecord{}, false
}

// TestPluginUnloadFailureAuditTruthful602 覆盖 #602：
// 未知插件、依赖阻止、卸载失败不得记录 plugin.unload state=unloaded 成功审计；
// 应写 failed 判定并保持插件实际状态。
func TestPluginUnloadFailureAuditTruthful602(t *testing.T) {
	t.Run("unknown plugin", func(t *testing.T) {
		eng, _, sink := newControlHost(t)
		got := run(t, eng, "/plugin unload nosuchplugin")
		if !strings.Contains(got, "卸载失败") || !strings.Contains(got, "not loaded") {
			t.Fatalf("unknown unload reply = %q", got)
		}
		assertNoUnloadSuccess(t, sink)
		rec, ok := findUnloadAudit(sink, "failed")
		if !ok || rec.Meta["plugin"] != "nosuchplugin" {
			t.Fatalf("missing failure audit: %+v", sink.all())
		}
		if errText, _ := rec.Meta["error"].(string); !strings.Contains(errText, "not loaded") {
			t.Fatalf("failure audit error = %v", rec.Meta["error"])
		}
	})

	t.Run("dependency blocked", func(t *testing.T) {
		eng, h, sink := newUnloadAuditHost(t,
			testUnloadDescriptor("a", nil, nil),
			testUnloadDescriptor("b", []string{"a"}, nil),
		)
		got := run(t, eng, "/plugin unload a")
		if !strings.Contains(got, "卸载失败") || !strings.Contains(got, "required by") || !strings.Contains(got, `"b"`) {
			t.Fatalf("dependency unload reply = %q", got)
		}
		assertNoUnloadSuccess(t, sink)
		rec, ok := findUnloadAudit(sink, "failed")
		if !ok || rec.Meta["plugin"] != "a" {
			t.Fatalf("missing failure audit: %+v", sink.all())
		}
		if !h.Loaded("a") {
			t.Fatal("dependency-blocked unload removed plugin a")
		}
		if _, ok := h.Get("a"); !ok {
			t.Fatal("dependency-blocked unload left a unavailable")
		}
	})

	t.Run("repeated unload", func(t *testing.T) {
		eng, _, sink := newControlHost(t)
		if got := run(t, eng, "/plugin unload a"); !strings.Contains(got, "已卸载 a") {
			t.Fatalf("first unload reply = %q", got)
		}
		if got := run(t, eng, "/plugin unload a"); !strings.Contains(got, "卸载失败") || !strings.Contains(got, "not loaded") {
			t.Fatalf("second unload reply = %q", got)
		}
		successCount := 0
		for _, rec := range sink.all() {
			if rec.Action == "plugin.unload" && rec.Meta["state"] == "unloaded" {
				successCount++
			}
		}
		if successCount != 1 {
			t.Fatalf("successful unload audit count = %d, want 1: %+v", successCount, sink.all())
		}
		if _, ok := findUnloadAudit(sink, "failed"); !ok {
			t.Fatalf("repeated unload missing failure audit: %+v", sink.all())
		}
	})
}

// TestPluginUnloadTeardownErrorReportsPartialState602 覆盖 #602：
// Teardown 在移除插件后报错时，回复与审计必须反映“已停用但清理出错”的部分
// 成功状态，不能记录为完全成功，也不能声称插件仍在运行；错误中的 secret 需脱敏。
func TestPluginUnloadTeardownErrorReportsPartialState602(t *testing.T) {
	teardownErr := errors.New("cleanup boom token=secret-602")
	eng, h, sink := newUnloadAuditHost(t,
		testUnloadDescriptor("flaky", nil, func() error { return teardownErr }),
	)
	got := run(t, eng, "/plugin unload flaky")
	if !strings.Contains(got, "已卸载 flaky") || !strings.Contains(got, "清理过程出错") {
		t.Fatalf("partial unload reply = %q", got)
	}
	if strings.Contains(got, "secret-602") {
		t.Fatalf("partial unload reply leaked error secret: %q", got)
	}
	if h.Loaded("flaky") {
		t.Fatal("teardown-error plugin still reported loaded")
	}
	if _, ok := h.Get("flaky"); ok {
		t.Fatal("teardown-error plugin instance still present")
	}
	assertNoUnloadSuccess(t, sink)
	rec, ok := findUnloadAudit(sink, "unloaded_with_errors")
	if !ok {
		t.Fatalf("missing partial unload audit: %+v", sink.all())
	}
	errText, _ := rec.Meta["error"].(string)
	if !strings.Contains(errText, "cleanup boom") || !strings.Contains(errText, "[redacted]") || strings.Contains(errText, "secret-602") {
		t.Fatalf("partial audit error = %q", errText)
	}
}
