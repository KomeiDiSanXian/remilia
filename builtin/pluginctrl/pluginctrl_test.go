package pluginctrl

import (
	"context"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func ev(text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "u", GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func dummy() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2", Name: "a", Version: "1.0.0",
			Description: "测试插件 A",
			Scope:       plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			pctx.Engine.OnCommand(event.KindGroupMessage, "a").ID("a/cmd").Handle(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "a-hit"})
			})
			return struct{}{}, nil
		},
	}
}

// TestReloadPluginctrlKeepsPerChatEnableWorking 覆盖 #281：
// pluginctrl reload 必须替换旧中间件；否则旧闭包仍用旧 off 表抑制插件，
// /plugin on 回复成功但插件依旧无响应。
func TestReloadPluginctrlKeepsPerChatEnableWorking(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(dummy); err != nil {
		t.Fatalf("Register a: %v", err)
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
	ctx := context.Background()
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(ctx)

	em := &emitter{}
	ectx := engine.WithEmitter(ctx, em)
	if err := eng.Process(ectx, ev("/plugin off a", event.GroupRoleMember)); err != nil {
		t.Fatalf("off: %v", err)
	}
	em.texts = nil
	if err := eng.Process(ectx, ev("/a", event.GroupRoleMember)); err != nil {
		t.Fatalf("a disabled: %v", err)
	}
	if len(em.texts) != 0 {
		t.Fatalf("disabled a replied: %+v", em.texts)
	}
	if err := h.ReloadPlugin(ctx, "pluginctrl"); err != nil {
		t.Fatalf("reload pluginctrl: %v", err)
	}
	em.texts = nil
	if err := eng.Process(ectx, ev("/plugin on a", event.GroupRoleMember)); err != nil {
		t.Fatalf("on: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "已启用 a。" {
		t.Fatalf("on reply = %+v", em.texts)
	}
	em.texts = nil
	if err := eng.Process(ectx, ev("/a", event.GroupRoleMember)); err != nil {
		t.Fatalf("a enabled: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "a-hit" {
		t.Fatalf("enabled after reload texts = %+v", em.texts)
	}
}

func TestPerChatDisable(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(dummy); err != nil {
		t.Fatalf("Register a: %v", err)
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
		// #217：/plugin 影响整个账号的插件状态，需要配置的账号级 admin。
		Config: map[string]map[string]any{"permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("/a", event.GroupRoleMember)); err != nil {
		t.Fatalf("a: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "a-hit" {
		t.Fatalf("texts = %+v", em.texts)
	}
	em.texts = nil
	if err := eng.Process(ctx, ev("/plugin off a", event.GroupRoleMember)); err != nil {
		t.Fatalf("off: %v", err)
	}
	if len(em.texts) != 1 {
		t.Fatalf("off reply = %+v", em.texts)
	}
	em.texts = nil
	if err := eng.Process(ctx, ev("/a", event.GroupRoleMember)); err != nil {
		t.Fatalf("a disabled: %v", err)
	}
	if len(em.texts) != 0 {
		t.Fatalf("disabled a replied: %+v", em.texts)
	}
	em.texts = nil
	if err := eng.Process(ctx, ev("/plugin on a", event.GroupRoleMember)); err != nil {
		t.Fatalf("on: %v", err)
	}
	em.texts = nil
	if err := eng.Process(ctx, ev("/a", event.GroupRoleMember)); err != nil {
		t.Fatalf("a enabled: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "a-hit" {
		t.Fatalf("enabled texts = %+v", em.texts)
	}
}

// auditSink 是测试用 auditlog 实例，记录 Host 路由过来的审计记录。
type auditSink struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (s *auditSink) Audit(rec plugin.AuditRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	return nil
}

func (s *auditSink) all() []plugin.AuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]plugin.AuditRecord(nil), s.records...)
}

func newAuditSink() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2", Name: "auditlog", Version: "1.0.0",
			Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
		},
		Setup: func(*plugin.Context) (any, error) { return &auditSink{}, nil },
	}
}

func TestPluginControlIsAudited(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(dummy); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := reg.Register(newAuditSink); err != nil {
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
	defer func() { _ = h.Stop(context.Background()) }()
	inst, ok := h.Get("auditlog")
	if !ok {
		t.Fatal("auditlog instance missing")
	}
	sink := inst.(*auditSink)

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	for _, command := range []string{"/plugin off a", "/plugin on a", "/plugin reload a"} {
		if err := eng.Process(ctx, ev(command, event.GroupRoleMember)); err != nil {
			t.Fatalf("Process %q: %v", command, err)
		}
	}
	recs := sink.all()
	if len(recs) != 3 {
		t.Fatalf("records = %+v", recs)
	}
	want := []string{"plugin.off", "plugin.on", "plugin.reload"}
	for i, action := range want {
		if recs[i].Action != action {
			t.Fatalf("record %d action = %q, want %q", i, recs[i].Action, action)
		}
		if recs[i].UserID != "u" || recs[i].ChatID != "g" {
			t.Fatalf("record %d identity = %+v", i, recs[i])
		}
	}
	if recs[0].Meta["plugin"] != "a" || recs[0].Meta["state"] != "off" || recs[0].Meta["chat"] != "g" {
		t.Fatalf("off meta = %+v", recs[0].Meta)
	}
	if recs[2].Meta["plugin"] != "a" {
		t.Fatalf("reload meta = %+v", recs[2].Meta)
	}
}
