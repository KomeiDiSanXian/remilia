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

// BenchmarkChatRunner 测量每会话串行分发路径：单个 goroutine 提交事件，
// 分别覆盖 1 个与 16 个 chat、no-op handler 和 SubmitWait 同步屏障，测量队列
// 准入、worker 唤醒与按 chat 串行化的每事件延迟和分配（b.ReportAllocs）。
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
