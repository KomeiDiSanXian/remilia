package autoresponder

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

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func eventFor(text string, role event.GroupRole) event.Event {
	return eventForUser("u", text, role)
}

func eventForUser(user, text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: user, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newEngineHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host) {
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
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: mustStore(t),
		// #259：/auto 管理账号级规则，需要配置的账号级 admin。
		Config: map[string]map[string]any{"autoresponder": cfg, "permission": {"admins": []any{"u"}}},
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

func mustStore(t *testing.T) *filestore.Store {
	t.Helper()
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "state")})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	return st
}

func TestKeywordReply(t *testing.T) {
	eng, _ := newEngineHost(t, map[string]any{"rules": map[string]any{"hello": "hi there", "hello world": "long first"}})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, eventFor("well hello world!", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "long first" {
		t.Fatalf("texts = %+v", em.texts)
	}
	em.texts = nil
	if err := eng.Process(ctx, eventFor("/hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process slash: %v", err)
	}
	if len(em.texts) != 0 {
		t.Fatalf("slash command replied: %+v", em.texts)
	}
}

func TestAutoManage(t *testing.T) {
	eng, h := newEngineHost(t, nil)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	// #259：群管理员不能改账号级自动回复规则。
	if err := eng.Process(ctx, eventForUser("gadmin", "/auto add ping pong", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.texts) != 1 || !strings.Contains(em.texts[0], "权限不足") {
		t.Fatalf("denied = %+v", em.texts)
	}
	em.texts = nil
	if err := eng.Process(ctx, eventFor("/auto add ping pong", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process: %v", err)
	}
	inst, _ := h.Get("autoresponder")
	if _, ok := inst.(*Plugin).rules["ping"]; !ok {
		t.Fatal("rule not added")
	}
	em.texts = nil
	if err := eng.Process(ctx, eventFor("say ping", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process ping: %v", err)
	}
	if len(em.texts) != 1 || em.texts[0] != "pong" {
		t.Fatalf("texts = %+v", em.texts)
	}
}
