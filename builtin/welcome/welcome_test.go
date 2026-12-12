package welcome

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type emitter struct{ effects []effect.Effect }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func joinEvent(user string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindMemberJoin, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:   event.Chat{ID: "g", Name: "测试群", IsGroup: true},
		Sender: event.User{ID: user},
	}
}

func newHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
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
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		// #259：welcome 管理命令是账号级 admin（群角色只用于会话内命令）。
		Config: map[string]map[string]any{"welcome": cfg, "permission": {"admins": []any{"admin"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h
}

func TestWelcomeOnJoin(t *testing.T) {
	eng, _ := newHost(t, map[string]any{"message": "欢迎 {user} 来到 {chat}!"})
	em := &emitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), joinEvent("42")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.effects) != 1 {
		t.Fatalf("effects = %d", len(em.effects))
	}
	segs := em.effects[0].Message.Segments
	if len(segs) != 3 || segs[0].Text != "欢迎 " || segs[1].Type != event.SegmentMention || segs[1].UserID != "42" || segs[2].Text != " 来到 测试群!" {
		t.Fatalf("segments = %+v", segs)
	}
}

func TestWelcomeToggleAndTemplatePersist(t *testing.T) {
	eng, h := newHost(t, nil)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	admin := event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "admin", GroupRole: event.GroupRoleAdmin},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/welcome off"}},
	}
	if err := eng.Process(ctx, admin); err != nil {
		t.Fatalf("Process off: %v", err)
	}
	if err := eng.Process(ctx, joinEvent("42")); err != nil {
		t.Fatalf("Process join: %v", err)
	}
	if len(em.effects) != 1 { // 只有 /welcome off 的回复
		t.Fatalf("effects after off = %d", len(em.effects))
	}
	inst, _ := h.Get("welcome")
	p := inst.(*Plugin)
	if err := p.SetTemplate(context.Background(), "hi {user}"); err != nil {
		t.Fatalf("SetTemplate: %v", err)
	}
	if err := p.SetEnabled(context.Background(), true); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	em.effects = nil
	if err := eng.Process(ctx, joinEvent("7")); err != nil {
		t.Fatalf("Process join2: %v", err)
	}
	if len(em.effects) != 1 || !strings.HasPrefix(em.effects[0].Message.Segments[0].Text, "hi ") {
		t.Fatalf("effects = %+v", em.effects)
	}
}
