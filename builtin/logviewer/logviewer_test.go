package logviewer

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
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

func TestLogsCommand(t *testing.T) {
	logs := logbuf.New(10)
	_, _ = logs.Write([]byte("line1\nline2\n"))
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(), Logs: logs,
		// #217：/logs 读取账号日志，需要配置的账号级 admin。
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
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev("/logs 1", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "line2" {
		t.Fatalf("texts = %+v", em.texts)
	}
}

// TestLogsIgnoresAuditSubcommands 覆盖 #168：/logs 的审计子命令归 auditlog，
// logviewer 只处理裸 /logs 与 /logs <n>，避免同一命令被两个插件重复响应。
func TestLogsIgnoresAuditSubcommands(t *testing.T) {
	logs := logbuf.New(10)
	_, _ = logs.Write([]byte("line1\n"))
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(), Logs: logs,
		Config: map[string]map[string]any{"permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())
	for _, command := range []string{"/logs recent", "/logs search user=u", "/logs stats", "/logs export"} {
		em := &emitter{}
		if err := eng.Process(engine.WithEmitter(context.Background(), em), ev(command, event.GroupRoleMember)); err != nil {
			t.Fatalf("Process %q: %v", command, err)
		}
		if len(em.texts) != 0 {
			t.Fatalf("%q should not be handled by logviewer, got %+v", command, em.texts)
		}
	}
}
