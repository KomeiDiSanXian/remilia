package pluginctrl

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/help"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// newControlHost 启动 a + auditlog(假) + permission + pluginctrl，
// 返回 engine、Host 与审计 sink。
func newControlHost(t *testing.T) (*engine.Engine, *plugin.Host, *auditSink) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(dummy); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	sink := &auditSink{}
	if err := reg.Register(auditDescriptor(sink)); err != nil {
		t.Fatalf("Register auditlog: %v", err)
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

// auditDescriptor 是测试用 auditlog 工厂，把记录写入共享 sink。
func auditDescriptor(sink *auditSink) plugin.Factory {
	return func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "auditlog", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) { return sink, nil },
		}
	}
}

func run(t *testing.T, eng *engine.Engine, text string) string {
	t.Helper()
	em := &emitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev(text, event.GroupRoleMember)); err != nil {
		t.Fatalf("Process %q: %v", text, err)
	}
	if len(em.texts) != 1 {
		t.Fatalf("Process %q texts = %+v", text, em.texts)
	}
	return em.texts[0]
}

func TestPluginListShowsVersionAndState(t *testing.T) {
	eng, _, _ := newControlHost(t)

	list := run(t, eng, "/plugin list")
	for _, want := range []string{
		"a (1.0.0, enabled)",
		"pluginctrl (2.1.0, enabled)",
		"permission (2.1.0, enabled)",
	} {
		if !strings.Contains(list, want) {
			t.Fatalf("list missing %q:\n%s", want, list)
		}
	}

	if got := run(t, eng, "/plugin off a"); !strings.Contains(got, "已停用 a") {
		t.Fatalf("off reply = %q", got)
	}
	list = run(t, eng, "/plugin list")
	if !strings.Contains(list, "a (1.0.0, enabled) [本会话已关闭]") {
		t.Fatalf("list after off = %q", list)
	}
}

func TestPluginInfo(t *testing.T) {
	eng, _, _ := newControlHost(t)

	info := run(t, eng, "/plugin info a")
	for _, want := range []string{
		"插件：a (1.0.0)",
		"说明：测试插件 A",
		"作用域：account",
		"来源：builtin",
		"隔离：inproc",
		"依赖：无",
		"状态：enabled",
		"本会话：on",
	} {
		if !strings.Contains(info, want) {
			t.Fatalf("info missing %q:\n%s", want, info)
		}
	}

	if got := run(t, eng, "/plugin off a"); !strings.Contains(got, "已停用 a") {
		t.Fatalf("off reply = %q", got)
	}
	info = run(t, eng, "/plugin info a")
	if !strings.Contains(info, "本会话：off") {
		t.Fatalf("info after off = %q", info)
	}

	if got := run(t, eng, "/plugin info missing"); !strings.Contains(got, "未找到插件：missing") {
		t.Fatalf("unknown info = %q", got)
	}
	if got := run(t, eng, "/plugin info"); !strings.Contains(got, "用法：/plugin info <name>") {
		t.Fatalf("info usage = %q", got)
	}
}

func TestPluginUnload(t *testing.T) {
	eng, h, sink := newControlHost(t)

	if got := run(t, eng, "/a"); got != "a-hit" {
		t.Fatalf("a reply = %q", got)
	}
	if got := run(t, eng, "/plugin unload a"); !strings.Contains(got, "已卸载 a") || !strings.Contains(got, "/admin enable a") {
		t.Fatalf("unload reply = %q", got)
	}

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("/a", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process a after unload: %v", err)
	}
	if len(em.texts) != 0 {
		t.Fatalf("unloaded plugin replied: %+v", em.texts)
	}

	list := run(t, eng, "/plugin list")
	if !strings.Contains(list, "a (1.0.0, disabled)") {
		t.Fatalf("list after unload = %q", list)
	}
	info := run(t, eng, "/plugin info a")
	if !strings.Contains(info, "状态：disabled") || !strings.Contains(info, "/admin enable a") {
		t.Fatalf("info after unload = %q", info)
	}

	recs := sink.all()
	found := false
	for _, rec := range recs {
		if rec.Action != "plugin.unload" {
			continue
		}
		found = true
		if rec.UserID != "u" || rec.ChatID != "g" {
			t.Fatalf("unload audit identity = %+v", rec)
		}
		if rec.Meta["plugin"] != "a" || rec.Meta["state"] != "unloaded" {
			t.Fatalf("unload audit meta = %+v", rec.Meta)
		}
	}
	if !found {
		t.Fatalf("plugin.unload audit missing: %+v", recs)
	}

	// 恢复后命令重新可用，证明 unload 是账号级停用而不是一次性破坏。
	if err := h.EnablePlugin(context.Background(), "a"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	em.texts = nil
	if err := eng.Process(ctx, ev("/a", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process a after enable: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "a-hit" {
		t.Fatalf("enabled a texts = %+v", em.texts)
	}
}

func TestPluginUnloadRefusesCorePlugins(t *testing.T) {
	eng, _, sink := newControlHost(t)

	cases := map[string]string{
		"pluginctrl": "/plugin 命令自身",
		"permission": "权限执行器",
		"admin":      "插件恢复入口",
	}
	for name, reason := range cases {
		got := run(t, eng, "/plugin unload "+name)
		if !strings.Contains(got, "不能操作核心插件 "+name) || !strings.Contains(got, reason) {
			t.Fatalf("unload %s reply = %q", name, got)
		}
	}
	// 拒绝后 /plugin 自身仍然可用，且没有产生 plugin.unload 审计。
	if got := run(t, eng, "/plugin info pluginctrl"); !strings.Contains(got, "插件：pluginctrl") {
		t.Fatalf("info after self-unload refusal = %q", got)
	}
	for _, rec := range sink.all() {
		if rec.Action == "plugin.unload" {
			t.Fatalf("refused unload must not be audited as success: %+v", rec)
		}
	}
}

func TestPluginHelpMetadata(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register pluginctrl: %v", err)
	}
	if err := reg.Register(help.New); err != nil {
		t.Fatalf("Register help: %v", err)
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
	defer func() { _ = h.Stop(context.Background()) }()

	got := run(t, eng, "/help plugin")
	for _, want := range []string{
		"用法：/plugin <list|info|off|on|reload|unload> [name]",
		"/plugin info <name>",
		"/plugin unload <name>",
		"账号级停用插件",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("help missing %q:\n%s", want, got)
		}
	}
}
