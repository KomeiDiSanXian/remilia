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

// BenchmarkProcessCommandReply 测量单命令命中并产出回复的引擎处理成本：
// 单个 goroutine，1 个命令 matcher、每迭代更新 seq/dedup key，测量
// Engine.Process 的上下文/路由/Reply 分配与延迟（b.ReportAllocs 关闭，沿用
// 辅助基准口径；分配数据以 BenchmarkParityReply 为准）。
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

// BenchmarkProcessManyCommands 测量多命令注册下的命中成本：单个 goroutine，
// 400 个命令 matcher 命中最后一个（/cmd399）并产出回复，测量命令索引查找、
// handler 调用与每事件分配（结果侧重延迟对比，分配口径见 BenchmarkParity）。
func BenchmarkProcessManyCommands(b *testing.B) {
	eng := New()
	for i := range 400 {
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
