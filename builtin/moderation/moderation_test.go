package moderation

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct{ effects []effect.Effect }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func ev(text string, role event.GroupRole, mentions ...event.User) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "admin", GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
		Caps:     event.Caps{Mentions: mentions},
	}
}

func newHost(t *testing.T) (*engine.Engine, *plugin.Host) {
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

func TestMuteAndKick(t *testing.T) {
	eng, _ := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	target := event.User{ID: "u2"}

	if err := eng.Process(ctx, ev("/mute 5m", event.GroupRoleAdmin, target)); err != nil {
		t.Fatalf("mute: %v", err)
	}
	if len(em.effects) != 2 { // 效果 + 确认回复
		t.Fatalf("effects = %+v", em.effects)
	}
	mute := em.effects[0]
	if mute.Action != effect.ActionMute || mute.Target != "u2" || mute.Message.Duration != 5*time.Minute {
		t.Fatalf("mute = %+v", mute)
	}

	em.effects = nil
	if err := eng.Process(ctx, ev("/kick", event.GroupRoleAdmin, target)); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if len(em.effects) != 2 || em.effects[0].Action != effect.ActionKick || em.effects[0].Target != "u2" {
		t.Fatalf("kick = %+v", em.effects)
	}

	em.effects = nil
	if err := eng.Process(ctx, ev("/mute 5m", event.GroupRoleMember, target)); err != nil {
		t.Fatalf("denied: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Action != effect.ActionSend {
		t.Fatalf("denied effects = %+v", em.effects)
	}
}
