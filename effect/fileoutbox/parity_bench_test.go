package fileoutbox

import (
	"context"
	"strconv"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func BenchmarkParityEnqueue(b *testing.B) {
	ctx := context.Background()
	o, err := OpenAndStart(ctx, Config{
		Dir:       b.TempDir(),
		Workers:   1,
		QueueSize: 1 << 20,
		Send:      func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = o.Close(ctx) }()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := "e-" + strconv.Itoa(i)
		e := effect.Effect{
			ID:       key,
			DedupKey: key,
			ShardKey: "chat",
			Action:   effect.ActionSend,
			Chat:     event.Chat{ID: "chat"},
			Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
		}
		if err := o.Enqueue(ctx, e); err != nil {
			b.Fatal(err)
		}
	}
}
