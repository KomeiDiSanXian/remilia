package engine

import (
	"context"
	"strconv"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type nopEmitter struct{}

func (nopEmitter) Emit(context.Context, effect.Effect) error { return nil }

func BenchmarkProcessCommandReply(b *testing.B) {
	eng := New()
	eng.OnCommand(event.KindGroupMessage, "ping").ID("bench/ping").Handle(func(c *Context) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
	})
	ctx := WithEmitter(context.Background(), nopEmitter{})
	ev := testEvent(event.KindGroupMessage, "ping")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ev.Seq = uint64(i + 1)
		ev.DedupKey = "dedup-" + strconv.Itoa(i)
		if err := eng.Process(ctx, ev); err != nil {
			b.Fatalf("Process: %v", err)
		}
	}
}

func BenchmarkProcessManyCommands(b *testing.B) {
	eng := New()
	for i := 0; i < 400; i++ {
		cmd := "cmd" + strconv.Itoa(i)
		eng.OnCommand(event.KindGroupMessage, cmd).ID("bench/" + cmd).Handle(func(c *Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "ok"})
		})
	}
	ctx := WithEmitter(context.Background(), nopEmitter{})
	ev := testEvent(event.KindGroupMessage, "cmd399 arg")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ev.Seq = uint64(i + 1)
		ev.DedupKey = "dedup-" + strconv.Itoa(i)
		if err := eng.Process(ctx, ev); err != nil {
			b.Fatalf("Process: %v", err)
		}
	}
}
