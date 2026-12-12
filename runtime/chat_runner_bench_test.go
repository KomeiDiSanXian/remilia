package runtime

import (
	"context"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func benchEvent(chat string) event.Event {
	return event.Event{
		ID:       "e",
		DedupKey: "d",
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: chat},
		Sender:   event.User{ID: "u"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/ping"}},
	}
}

// BenchmarkChatRunner measures per-chat serialized dispatch, including queue
// admission and worker handoff. The handler is a no-op so the result isolates
// the runner itself.
func BenchmarkChatRunner(b *testing.B) {
	for _, chats := range []int{1, 16} {
		b.Run(strconv.Itoa(chats)+"Chat", func(b *testing.B) {
			var processed atomic.Int64
			ctx := context.Background()
			s := NewChatRunnerSetWithWorkers(ctx, HandlerFunc(func(context.Context, event.Event) error {
				processed.Add(1)
				return nil
			}), chats, 1024, nil)
			defer func() { _ = s.Close(ctx) }()
			events := make([]event.Event, chats)
			for i := range events {
				events[i] = benchEvent("chat-" + strconv.Itoa(i))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := s.SubmitWait(ctx, events[i%chats]); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			for processed.Load() < int64(b.N) {
				runtime.Gosched()
			}
		})
	}
}
