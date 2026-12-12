package permission

import (
	"context"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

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

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func commandEvent(text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "admin"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

// newAuditTestHost 启动 auditlog(假) + permission，并返回 engine 与审计 sink。
func newAuditTestHost(t *testing.T) (*engine.Engine, *auditSink) {
	t.Helper()
	reg := plugin.NewRegistry()
	sink := &auditSink{}
	if err := reg.Register(auditDescriptor(sink)); err != nil {
		t.Fatalf("Register auditlog: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		Config: map[string]map[string]any{"permission": {"admins": []any{"admin"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, sink
}

func TestPermissionChangesAreAudited(t *testing.T) {
	eng, sink := newAuditTestHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, commandEvent("/perm grant u2 admin")); err != nil {
		t.Fatalf("Process grant: %v", err)
	}
	if err := eng.Process(ctx, commandEvent("/perm revoke u2 admin")); err != nil {
		t.Fatalf("Process revoke: %v", err)
	}
	recs := sink.all()
	if len(recs) != 2 {
		t.Fatalf("records = %+v", recs)
	}
	if recs[0].Action != "permission.grant" || recs[1].Action != "permission.revoke" {
		t.Fatalf("actions = %q, %q", recs[0].Action, recs[1].Action)
	}
	for _, rec := range recs {
		if rec.UserID != "admin" || rec.ChatID != "g" {
			t.Fatalf("identity = %+v", rec)
		}
		if rec.Content != "/perm "+map[string]string{"permission.grant": "grant", "permission.revoke": "revoke"}[rec.Action]+" u2 admin" {
			t.Fatalf("content = %q", rec.Content)
		}
		if rec.Meta["target"] != "u2" || rec.Meta["permission"] != "admin" {
			t.Fatalf("meta = %+v", rec.Meta)
		}
	}
}

// TestPermissionRolesAreAudited 覆盖 #168 + #166：角色定义/分配/撤销/删除
// 必须写入结构化审计记录（含 role/level/permissions/target）。
func TestPermissionRolesAreAudited(t *testing.T) {
	eng, sink := newAuditTestHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	commands := []string{
		"/perm role define mod 2 chat-admin,message:delete",
		"/perm role assign u2 mod",
		"/perm role revoke u2 mod",
		"/perm role delete mod",
	}
	for _, command := range commands {
		if err := eng.Process(ctx, commandEvent(command)); err != nil {
			t.Fatalf("Process %q: %v", command, err)
		}
	}
	// 只读的 role list 不写审计。
	if err := eng.Process(ctx, commandEvent("/perm role list")); err != nil {
		t.Fatalf("Process role list: %v", err)
	}

	recs := sink.all()
	wantActions := []string{
		"permission.role.define",
		"permission.role.assign",
		"permission.role.revoke",
		"permission.role.delete",
	}
	if len(recs) != len(wantActions) {
		t.Fatalf("records = %+v", recs)
	}
	for i, want := range wantActions {
		if recs[i].Action != want {
			t.Fatalf("record %d action = %q, want %q", i, recs[i].Action, want)
		}
		if recs[i].UserID != "admin" || recs[i].ChatID != "g" {
			t.Fatalf("record %d identity = %+v", i, recs[i])
		}
		if recs[i].Meta["role"] != "mod" {
			t.Fatalf("record %d meta = %+v", i, recs[i].Meta)
		}
	}
	define := recs[0].Meta
	if define["level"] != 2 {
		t.Fatalf("define level = %v", define["level"])
	}
	perms, ok := define["permissions"].([]string)
	if !ok || len(perms) != 2 || perms[0] != "chat-admin" || perms[1] != "message:delete" {
		t.Fatalf("define permissions = %#v", define["permissions"])
	}
	for _, i := range []int{1, 2} {
		if recs[i].Meta["target"] != "u2" || recs[i].Meta["level"] != 2 {
			t.Fatalf("record %d meta = %+v", i, recs[i].Meta)
		}
	}
	if recs[3].Meta["level"] != 2 {
		t.Fatalf("delete meta = %+v", recs[3].Meta)
	}
}
