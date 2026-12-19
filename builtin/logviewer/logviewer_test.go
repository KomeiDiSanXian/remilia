package logviewer

import (
	"context"
	"fmt"
	"strings"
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
	_, _ = logs.WriteAccount("t/p/a", []byte("line1\nline2\n"))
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
		// #217：/logs 读取当前账号日志，需要配置的账号级 admin。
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

func newLogsHost(t *testing.T, shared *logbuf.Buffer, account identity.AccountRef, admins ...any) (*plugin.Host, *engine.Engine) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(), Logs: shared,
		Config: map[string]map[string]any{"permission": {"admins": admins}},
	})
	if err != nil {
		t.Fatalf("NewHost(%s): %v", account.Key(), err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start(%s): %v", account.Key(), err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return h, eng
}

func processLogs(t *testing.T, eng *engine.Engine, eventValue event.Event) []string {
	t.Helper()
	em := &emitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), eventValue); err != nil {
		t.Fatalf("Process /logs: %v", err)
	}
	return em.texts
}

// TestLogsCrossAccountIsolation563 复现共享进程缓冲中账号 B 哨兵被账号 A 读取的
// 泄漏；同时验证 chat-admin/非 admin 拒绝、reload/disable-enable 后隔离保持。
func TestLogsCrossAccountIsolation563(t *testing.T) {
	const (
		sentinelB = "account-B secret business line from chat B-12345"
		lineA     = "account-A only line"
		global    = "process-global unscoped line"
	)
	shared := logbuf.New(100)
	if _, err := shared.Write([]byte(global + "\n")); err != nil {
		t.Fatalf("global write: %v", err)
	}
	if _, err := shared.WriteAccount("t/p/b", []byte(sentinelB+"\n")); err != nil {
		t.Fatalf("B write: %v", err)
	}
	if _, err := shared.WriteAccount("t/p/a", []byte(lineA+"\n")); err != nil {
		t.Fatalf("A write: %v", err)
	}

	accountA := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	hA, engA := newLogsHost(t, shared, accountA, "u")
	textsA := strings.Join(processLogs(t, engA, ev("/logs 10", event.GroupRoleMember)), "\n")
	if !strings.Contains(textsA, lineA) {
		t.Fatalf("account A /logs missing own line: %q", textsA)
	}
	if strings.Contains(textsA, sentinelB) || strings.Contains(textsA, global) {
		t.Fatalf("account A /logs leaked B/global log lines: %q", textsA)
	}

	accountB := identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}
	hB, engB := newLogsHost(t, shared, accountB, "u")
	textsB := strings.Join(processLogs(t, engB, ev("/logs 10", event.GroupRoleMember)), "\n")
	if !strings.Contains(textsB, sentinelB) {
		t.Fatalf("account B /logs missing own line: %q", textsB)
	}
	if strings.Contains(textsB, lineA) || strings.Contains(textsB, global) {
		t.Fatalf("account B /logs leaked A/global log lines: %q", textsB)
	}

	// 未配置 admin 的群主（chat-admin）必须被拒绝且回复清晰，不泄露任何日志。
	stranger := ev("/logs 10", event.GroupRoleOwner)
	stranger.Sender.ID = "stranger"
	denied := strings.Join(processLogs(t, engA, stranger), "\n")
	if !strings.Contains(denied, "权限不足") || !strings.Contains(denied, "admin") {
		t.Fatalf("non-admin denial reply unclear: %q", denied)
	}
	if strings.Contains(denied, lineA) || strings.Contains(denied, sentinelB) {
		t.Fatalf("denied reply leaked log data: %q", denied)
	}

	// reload 与 disable/enable 后仍使用账号范围视图。
	if err := hA.ReloadPlugin(context.Background(), "logviewer"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	reloaded := strings.Join(processLogs(t, engA, ev("/logs 10", event.GroupRoleMember)), "\n")
	if !strings.Contains(reloaded, lineA) || strings.Contains(reloaded, sentinelB) || strings.Contains(reloaded, global) {
		t.Fatalf("after reload /logs = %q", reloaded)
	}
	if err := hA.DisablePlugin(context.Background(), "logviewer"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if err := hA.EnablePlugin(context.Background(), "logviewer"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	reenabled := strings.Join(processLogs(t, engA, ev("/logs 10", event.GroupRoleMember)), "\n")
	if !strings.Contains(reenabled, lineA) || strings.Contains(reenabled, sentinelB) || strings.Contains(reenabled, global) {
		t.Fatalf("after disable/enable /logs = %q", reenabled)
	}
	_ = hB
}

func TestLogsNilBufferAndArgClamp563(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	_, eng := newLogsHost(t, nil, account, "u")
	texts := strings.Join(processLogs(t, eng, ev("/logs", event.GroupRoleMember)), "\n")
	if !strings.Contains(texts, "日志缓冲未启用") {
		t.Fatalf("nil buffer reply = %q", texts)
	}

	logs := logbuf.New(300)
	view := logs.AccountView(account.Key())
	for i := range 250 {
		if _, err := view.Write([]byte(fmt.Sprintf("line-%03d\n", i))); err != nil {
			t.Fatalf("write line %d: %v", i, err)
		}
	}
	_, eng2 := newLogsHost(t, logs, account, "u")
	chunks := processLogs(t, eng2, ev("/logs 999", event.GroupRoleMember))
	if len(chunks) == 0 {
		t.Fatal("/logs returned no chunks")
	}
	for _, chunk := range chunks {
		if len(chunk) > 3000 {
			t.Fatalf("chunk length %d > 3000", len(chunk))
		}
	}
	joined := strings.Join(chunks, "\n")
	if !strings.Contains(joined, "line-249") || strings.Contains(joined, "line-000") {
		t.Fatalf("/logs clamp expected tail 200 lines, got %d bytes", len(joined))
	}
}
