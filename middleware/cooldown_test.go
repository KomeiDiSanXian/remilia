package middleware

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func ev(user, text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func TestCooldownBlocksWithinWindow(t *testing.T) {
	eng := engine.New()
	var runs int
	eng.OnCommand(event.KindGroupMessage, "daily").
		ID("daily").
		Use(Cooldown(state.NewMemory(), time.Minute)).
		Handle(func(*engine.Context) error {
			runs++
			return nil
		})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("u1", "/daily")); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := eng.Process(ctx, ev("u1", "/daily")); err != nil {
		t.Fatalf("second: %v", err)
	}
	if runs != 1 {
		t.Fatalf("runs = %d", runs)
	}
	if len(em.texts) != 1 || em.texts[0] == "" {
		t.Fatalf("cooldown reply = %+v", em.texts)
	}
	// 其他用户不受影响。
	if err := eng.Process(ctx, ev("u2", "/daily")); err != nil {
		t.Fatalf("other: %v", err)
	}
	if runs != 2 {
		t.Fatalf("runs after other user = %d", runs)
	}
}

func TestCooldownExpires(t *testing.T) {
	eng := engine.New()
	var runs int
	eng.OnCommand(event.KindGroupMessage, "x").
		ID("x").
		Use(Cooldown(state.NewMemory(), 20*time.Millisecond)).
		Handle(func(*engine.Context) error {
			runs++
			return nil
		})
	ctx := context.Background()
	if err := eng.Process(ctx, ev("u", "/x")); err != nil {
		t.Fatalf("first: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if err := eng.Process(ctx, ev("u", "/x")); err != nil {
		t.Fatalf("second: %v", err)
	}
	if runs != 2 {
		t.Fatalf("runs = %d", runs)
	}
}
