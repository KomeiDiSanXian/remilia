package acl

import (
	"context"
	"path/filepath"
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

func ev(chat, user, text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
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
	// 一个会被 ACL 阻止的普通 handler。
	var reached int
	eng.OnCommand(event.KindGroupMessage, "ping").ID("ping").Handle(func(c *engine.Context) error {
		reached++
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
	})
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		// #217：/acl 修改账号级名单，需要配置的账号级 admin。
		Config: map[string]map[string]any{"acl": cfg, "permission": {"admins": []any{"admin"}}},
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

func TestACLBlocksUserAndChat(t *testing.T) {
	eng, _ := newHost(t, map[string]any{"deny_users": []any{"bad"}})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("g", "bad", "/ping", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process bad: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("blocked user effects = %+v", em.effects)
	}
	if err := eng.Process(ctx, ev("g", "good", "/ping", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process good: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Message.Segments[0].Text != "pong" {
		t.Fatalf("good effects = %+v", em.effects)
	}
}

func TestACLManageAndAllowList(t *testing.T) {
	eng, h := newHost(t, map[string]any{"allow_chats": []any{"allowed"}})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("other", "u", "hi", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process other: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("non-allowed chat effects = %+v", em.effects)
	}
	if err := eng.Process(ctx, ev("allowed", "admin", "/acl deny-chat bad", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process acl: %v", err)
	}
	inst, _ := h.Get("acl")
	p := inst.(*Plugin)
	if _, ok := p.denyChats["bad"]; !ok {
		t.Fatal("deny-chat not applied")
	}
	if err := eng.Process(ctx, ev("allowed", "admin", "/acl allow-chat other", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process allow-chat: %v", err)
	}
	if !p.allowChats["other"] {
		t.Fatal("allow-chat did not add to allowChats")
	}
	if err := eng.Process(ctx, ev("other", "u", "hi", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process other after allow: %v", err)
	}
	if len(em.effects) == 0 {
		t.Fatal("allowed chat was still blocked")
	}
}
