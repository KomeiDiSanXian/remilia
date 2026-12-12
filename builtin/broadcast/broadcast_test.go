package broadcast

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

func ev(chat, text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: "u", GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newHost(t *testing.T) (*engine.Engine, *plugin.Host) {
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
		// #217：/broadcast 会向其他会话发消息，需要配置的账号级 admin。
		Config: map[string]map[string]any{"permission": {"admins": []any{"u"}}},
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

func TestBroadcastToKnownChats(t *testing.T) {
	eng, h := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	// 记录两个群。
	if err := eng.Process(ctx, ev("g1", "hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("track g1: %v", err)
	}
	if err := eng.Process(ctx, ev("g2", "hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("track g2: %v", err)
	}
	inst, _ := h.Get("broadcast")
	if len(inst.(*Plugin).Chats()) != 2 {
		t.Fatalf("chats = %+v", inst.(*Plugin).Chats())
	}
	em.effects = nil
	if err := eng.Process(ctx, ev("g1", "/broadcast notice", event.GroupRoleMember)); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	// 一条发往 g2，一条回复 g1。
	var toG2 int
	for _, eff := range em.effects {
		if eff.Chat.ID == "g2" && eff.Action == effect.ActionSend {
			toG2++
		}
	}
	if toG2 != 1 {
		t.Fatalf("effects = %+v", em.effects)
	}
}
