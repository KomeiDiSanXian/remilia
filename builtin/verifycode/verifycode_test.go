package verifycode

import (
	"context"
	"regexp"
	"testing"
	"time"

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

func joinEv(user string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindMemberJoin, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: user},
	}
}

func msgEv(user, text string) event.Event {
	return event.Event{
		ID: "e2", DedupKey: "d2", Kind: event.KindGroupMessage, Seq: 2,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newHost(t *testing.T) (*engine.Engine, *plugin.Host) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
		Config: map[string]map[string]any{"verifycode": {"max_attempts": 2, "action": "mute", "mute_duration": "5m"}},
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

func codeFromReply(t *testing.T, em *emitter) string {
	t.Helper()
	re := regexp.MustCompile(`：(\d{4})`)
	for _, eff := range em.effects {
		for _, seg := range eff.Message.Segments {
			if m := re.FindStringSubmatch(seg.Text); len(m) == 2 {
				return m[1]
			}
		}
	}
	t.Fatalf("no code in effects: %+v", em.effects)
	return ""
}

func TestVerifySuccess(t *testing.T) {
	eng, _ := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, joinEv("u2")); err != nil {
		t.Fatalf("join: %v", err)
	}
	code := codeFromReply(t, em)
	em.effects = nil
	if err := eng.Process(ctx, msgEv("u2", code)); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Message.Segments[0].Text != "验证通过。" {
		t.Fatalf("effects = %+v", em.effects)
	}
}

func TestVerifyFailureMutes(t *testing.T) {
	eng, _ := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, joinEv("u2")); err != nil {
		t.Fatalf("join: %v", err)
	}
	_ = codeFromReply(t, em)
	em.effects = nil
	for i := 0; i < 2; i++ {
		if err := eng.Process(ctx, msgEv("u2", "0000")); err != nil {
			t.Fatalf("wrong %d: %v", i, err)
		}
	}
	var muted bool
	for _, eff := range em.effects {
		if eff.Action == effect.ActionMute && eff.Target == "u2" && eff.Message.Duration == 5*time.Minute {
			muted = true
		}
	}
	if !muted {
		t.Fatalf("effects = %+v", em.effects)
	}
}
