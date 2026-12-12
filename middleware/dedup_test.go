package middleware

import (
	"context"
	"testing"
	"time"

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

// 修复 #283：空 DedupKey 表示事件没有幂等键，不能把同一 handler 的所有无键
// 事件当成同一个事件；带真实 DedupKey 的事件仍然只执行一次。
func TestDedupEmptyDedupKeyDoesNotDedupe(t *testing.T) {
	eng := engine.New()
	var runs int
	eng.OnCommand(event.KindGroupMessage, "once").
		ID("once").
		Use(Dedup(state.NewMemory(), time.Hour)).
		Handle(func(*engine.Context) error {
			runs++
			return nil
		})
	ctx := context.Background()
	for _, id := range []string{"e1", "e2", "e3"} {
		ev := event.Event{
			ID: id, DedupKey: "", Kind: event.KindGroupMessage, Seq: 1,
			Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
			Segments: []event.Segment{{Type: event.SegmentText, Text: "/once"}},
		}
		if err := eng.Process(ctx, ev); err != nil {
			t.Fatalf("process %s: %v", id, err)
		}
	}
	if runs != 3 {
		t.Fatalf("empty DedupKey events ran %d times, want 3", runs)
	}

	ev := event.Event{
		ID: "e4", DedupKey: "real-key", Kind: event.KindGroupMessage, Seq: 2,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/once"}},
	}
	for i := 0; i < 2; i++ {
		if err := eng.Process(ctx, ev); err != nil {
			t.Fatalf("process real key #%d: %v", i, err)
		}
	}
	if runs != 4 {
		t.Fatalf("real DedupKey ran %d times total, want 4", runs)
	}
}
