package runtime

import (
	"context"
	"fmt"
	"math/bits"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// BenchmarkChatRunner 测量固定 worker 数下的 per-chat 分发路径：单个提交
// goroutine 通过 SubmitWait 轮转投递，handler 为 no-op；矩阵覆盖 fixed
// workers 8/16、queue 64/1024、active chats 1/16/256/1024/4096，报告 ns/op
// 与 allocs/op（吞吐 = 1e9 / ns/op）。#639 要求 active chat 增长时每事件
// 成本保持平坦；#643 的 baseline diff 会捕获重新引入 O(active chats) 扫描。
func BenchmarkChatRunner(b *testing.B) {
	for _, workers := range []int{8, 16} {
		for _, queueSize := range []int{64, 1024} {
			for _, chats := range []int{1, 16, 256, 1024, 4096} {
				name := fmt.Sprintf("workers=%d/queue=%d/chats=%d", workers, queueSize, chats)
				b.Run(name, func(b *testing.B) {
					var processed atomic.Int64
					ctx := context.Background()
					s := NewChatRunnerSetWithOptions(ctx, HandlerFunc(func(context.Context, event.Event) error {
						processed.Add(1)
						return nil
					}), ChatRunnerOptions{Workers: workers, QueueSize: queueSize}, nil)
					defer func() { _ = s.Close(context.Background()) }()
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
					if err := s.WaitIdle(ctx); err != nil {
						b.Fatal(err)
					}
					if got := processed.Load(); got != int64(b.N) {
						b.Fatalf("processed = %d, want %d", got, b.N)
					}
				})
			}
		}
	}
}

// latencyHistogram 是固定内存的对数桶延迟统计（无样本切片分配），用于
// benchmark 报告分位延迟；桶上界为 2^b 纳秒。
type latencyHistogram struct {
	buckets [64]atomic.Int64
}

func (h *latencyHistogram) observe(d time.Duration) {
	ns := max(d.Nanoseconds(), 1)
	bucket := bits.Len64(uint64(ns))
	if bucket >= len(h.buckets) {
		bucket = len(h.buckets) - 1
	}
	h.buckets[bucket].Add(1)
}

func (h *latencyHistogram) percentile(p float64) int64 {
	var total int64
	for i := range h.buckets {
		total += h.buckets[i].Load()
	}
	if total == 0 {
		return 0
	}
	target := int64(float64(total)*p + 0.999999)
	var seen int64
	for i := range h.buckets {
		seen += h.buckets[i].Load()
		if seen >= target {
			if i == 0 {
				return 1
			}
			return int64(1) << uint(i)
		}
	}
	return 9223372036854775807
}

// BenchmarkChatRunnerLatency 测量固定 workers=16/queue=1024 下每事件从
// SubmitWait 调用到 handler 开始执行的端到端延迟桶（p50/p95/p99，单位 ns），
// 覆盖 1 与 256 chats；latency 使用 event.OccurredAt 传递提交时间戳，handler
// 不做其他工作，测量对象是队列准入+worker 调度延迟。
func BenchmarkChatRunnerLatency(b *testing.B) {
	for _, chats := range []int{1, 256} {
		b.Run(fmt.Sprintf("chats=%d", chats), func(b *testing.B) {
			var hist latencyHistogram
			var processed atomic.Int64
			ctx := context.Background()
			s := NewChatRunnerSetWithOptions(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
				hist.observe(time.Since(e.OccurredAt))
				processed.Add(1)
				return nil
			}), ChatRunnerOptions{Workers: 16, QueueSize: 1024}, nil)
			defer func() { _ = s.Close(context.Background()) }()
			events := make([]event.Event, chats)
			for i := range events {
				events[i] = benchEvent("chat-" + strconv.Itoa(i))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				e := events[i%chats]
				e.OccurredAt = time.Now()
				if err := s.SubmitWait(ctx, e); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if err := s.WaitIdle(ctx); err != nil {
				b.Fatal(err)
			}
			if processed.Load() != int64(b.N) {
				b.Fatalf("processed = %d, want %d", processed.Load(), b.N)
			}
			b.ReportMetric(float64(hist.percentile(0.50)), "p50-ns")
			b.ReportMetric(float64(hist.percentile(0.95)), "p95-ns")
			b.ReportMetric(float64(hist.percentile(0.99)), "p99-ns")
		})
	}
}

// BenchmarkChatRunnerPending 验证 #639 Pending() 为 O(1)：map 中有 1 或 4096
// 个 active chat 队列时测量单次 Pending 调用；旧实现对每个 chat 扫描 map，
// baseline 趋势会明显放大。测量对象仅为 Pending 读取（含 mutex）。
func BenchmarkChatRunnerPending(b *testing.B) {
	for _, chats := range []int{1, 4096} {
		b.Run(strconv.Itoa(chats), func(b *testing.B) {
			ctx := context.Background()
			gateStarted := make(chan struct{})
			releaseGate := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseGate) }) }
			s := NewChatRunnerSetWithOptions(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
				if e.Chat.ID == "gate" {
					close(gateStarted)
					<-releaseGate
				}
				return nil
			}), ChatRunnerOptions{Workers: 1, QueueSize: 4096}, nil)
			defer func() {
				release()
				_ = s.Close(context.Background())
			}()
			if err := s.Submit(ctx, chatEvent("gate", 1)); err != nil {
				b.Fatal(err)
			}
			<-gateStarted
			for i := 1; i < chats; i++ {
				if err := s.Submit(ctx, chatEvent("chat-"+strconv.Itoa(i), 1)); err != nil {
					b.Fatal(err)
				}
			}
			want := chats
			if got := s.Pending(); got != want {
				b.Fatalf("Pending = %d, want %d", got, want)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if s.Pending() != want {
					b.Fatal("unexpected pending count")
				}
			}
		})
	}
}
