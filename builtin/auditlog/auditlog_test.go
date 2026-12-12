package auditlog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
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

func TestAuditWritesCommands(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "audit.jsonl")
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
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
		Config: map[string]map[string]any{"auditlog": {"path": logPath}, "permission": {"admins": []any{"u"}}},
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
	if err := eng.Process(ctx, ev("/ping", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(raw), `"text":"/ping"`) || !strings.Contains(string(raw), `"user_id":"u"`) {
		t.Fatalf("log = %s", raw)
	}

	em.texts = nil
	if err := eng.Process(ctx, ev("/audit tail", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process tail: %v", err)
	}
	if len(em.texts) == 0 || !strings.Contains(em.texts[0], "/ping") {
		t.Fatalf("tail = %+v", em.texts)
	}
}

func auditHost(t *testing.T, logPath string, cfg map[string]any, sched *scheduler.Scheduler) (*plugin.Host, *engine.Engine) {
	t.Helper()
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
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
		Scheduler: sched,
		Config:    map[string]map[string]any{"auditlog": cfg, "permission": {"admins": []any{"u"}}},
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

// TestAuditTailHonorsCount 覆盖 #285：/audit tail N 必须使用 N，而不是固定 20。
func TestAuditTailHonorsCount(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	_, eng := auditHost(t, logPath, map[string]any{"path": logPath}, nil)

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	for i := 0; i < 25; i++ {
		if err := eng.Process(ctx, ev(fmt.Sprintf("/cmd%d", i), event.GroupRoleMember)); err != nil {
			t.Fatalf("Process cmd%d: %v", i, err)
		}
	}
	em.texts = nil
	if err := eng.Process(ctx, ev("/audit tail 2", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process tail: %v", err)
	}
	if len(em.texts) == 0 {
		t.Fatal("tail produced no reply")
	}
	lines := strings.Split(strings.TrimSpace(em.texts[0]), "\n")
	if len(lines) != 2 {
		t.Fatalf("tail 2 returned %d lines: %q", len(lines), em.texts[0])
	}
}

// TestAuditRotatesAndRetains 覆盖 #285：按大小轮转、周期 retention 清理旧轮转文件。
func TestAuditRotatesAndRetains(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "audit.jsonl")
	sched := scheduler.New()
	_, eng := auditHost(t, logPath, map[string]any{
		"path":           logPath,
		"max_bytes":      64,
		"retention_days": 1,
	}, sched)

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	for i := 0; i < 5; i++ {
		if err := eng.Process(ctx, ev(fmt.Sprintf("/rotate%d", i), event.GroupRoleMember)); err != nil {
			t.Fatalf("Process rotate%d: %v", i, err)
		}
	}
	matches, err := filepath.Glob(filepath.Join(dir, "audit.*.jsonl"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("expected rotated audit files, got %v %v", matches, err)
	}

	old := filepath.Join(dir, "audit.20200101T000000.000000000.jsonl")
	if err := os.WriteFile(old, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile old: %v", err)
	}
	oldTime := time.Now().AddDate(0, 0, -10)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	if err := sched.RunNow(context.Background(), "auditlog/retention"); err != nil {
		t.Fatalf("RunNow retention: %v", err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expired rotated audit file should be removed: %v", err)
	}
}

// TestAuditRetentionDaysUpperBound 覆盖 #285 的 CodeQL 整数转换告警：
// retention_days 必须在转换到 int 前做上限校验。
func TestAuditRetentionDaysUpperBound(t *testing.T) {
	dir := t.TempDir()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		Config: map[string]map[string]any{"auditlog": {
			"path":           filepath.Join(dir, "audit.jsonl"),
			"retention_days": int64(maxRetentionDays + 1),
		}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err == nil {
		t.Fatal("Start should reject retention_days above maxRetentionDays")
	}
}
