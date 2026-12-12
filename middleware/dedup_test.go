package middleware

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestDedupRunsOncePerEvent(t *testing.T) {
	eng := engine.New()
	var runs int
	eng.OnCommand(event.KindGroupMessage, "once").
		ID("once").
		Use(Dedup(state.NewMemory(), 0)).
		Handle(func(*engine.Context) error {
			runs++
			return nil
		})
	ev := event.Event{
		ID: "e1", DedupKey: "same", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/once"}},
	}
	ctx := context.Background()
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("second: %v", err)
	}
	if runs != 1 {
		t.Fatalf("runs = %d", runs)
	}
	ev.DedupKey = "other"
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("third: %v", err)
	}
	if runs != 2 {
		t.Fatalf("runs after new event = %d", runs)
	}
}
