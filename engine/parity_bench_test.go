package engine

// parity_bench_test.go 是 v1/v2 引擎热路径对照基准的 v2 侧实现。
//
// 场景与 v1 侧（core/engine/parity_bench_test.go）逐项同名、同注册数量、
// 同消息内容、同命中位置，用于判断迁移后是否出现 CPU/分配回归。
//
// 运行：
//
//	go test ./engine -run '^$' -bench 'BenchmarkParity' -benchmem -count=5
//
// 负载、并发与测量对象：除 BenchmarkParityConcurrent（b.RunParallel，按
// GOMAXPROCS 并发读同一 Engine）外均为单 goroutine；每次迭代测量一次
// Engine.Process（注册/首次索引/空事件/命中回复等各自注明的对象），
// 使用 b.ReportAllocs 记录每事件分配与字节数。
//
// 注意：不要在 -race 下采集对照数据；race 会显著放大分配与锁成本。

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type parityNopEmitter struct{}

func (parityNopEmitter) Emit(context.Context, effect.Effect) error { return nil }

func parityEvent(text string) event.Event {
	return event.Event{
		ID:       "event-parity",
		DedupKey: "dedup-parity",
		Kind:     event.KindGroupMessage,
		Seq:      1,
		Chat:     event.Chat{ID: "chat-1"},
		Tenant:   "t",
		Platform: "p",
		Account:  "a",
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func parityNoop(*Context) error { return nil }

// buildParity 注册 generic 个普通 matcher（false 前缀）与 commands 个互不相同的命令。
func buildParity(generic, commands int) *Engine {
	e := New()
	for i := range generic {
		e.On(event.KindGroupMessage, func(*Context) bool { return false }).
			ID("parity/gen/" + strconv.Itoa(i)).
			Handle(parityNoop)
	}
	for i := range commands {
		e.OnCommand(event.KindGroupMessage, "cmd"+strconv.Itoa(i)).
			ID("parity/cmd/" + strconv.Itoa(i)).
			Handle(parityNoop)
	}
	return e
}

func benchParityProcess(b *testing.B, e *Engine, text string) {
	b.Helper()
	ctx := WithEmitter(context.Background(), parityNopEmitter{})
	ev := parityEvent(text)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := e.Process(ctx, ev); err != nil {
			b.Fatalf("Process: %v", err)
		}
	}
}

// BenchmarkParityRegister 测量注册阶段的成本，覆盖插件启动时批量注册命令。
func BenchmarkParityRegister(b *testing.B) {
	for _, n := range []int{100, 1000, 4000} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				e := New()
				for j := range n {
					e.OnCommand(event.KindGroupMessage, "cmd"+strconv.Itoa(j)).
						ID("register/" + strconv.Itoa(j)).
						Handle(parityNoop)
				}
			}
		})
	}
}

// BenchmarkParityFirstProcess 测量冷启动后首次路由的索引构建成本。
func BenchmarkParityFirstProcess(b *testing.B) {
	for _, n := range []int{100, 1000, 4000} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			ctx := WithEmitter(context.Background(), parityNopEmitter{})
			ev := parityEvent("/cmd" + strconv.Itoa(n-1) + " arg")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				e := buildParity(0, n)
				if err := e.Process(ctx, ev); err != nil {
					b.Fatalf("Process: %v", err)
				}
			}
		})
	}
}

// BenchmarkParityEmpty 测量零 matcher 的固定开销（上下文、缓存、框架层）。
func BenchmarkParityEmpty(b *testing.B) {
	benchParityProcess(b, New(), "hello world")
}

// BenchmarkParityGeneric 测量非命令 matcher 的候选枚举与规则求值。
func BenchmarkParityGeneric(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("%d/NoMatch", n), func(b *testing.B) {
			benchParityProcess(b, buildParity(n, 0), "hello world")
		})
	}
}

// BenchmarkParityGenericAllMatch 测量所有 matcher 命中并执行 handler 的路径。
func BenchmarkParityGenericAllMatch(b *testing.B) {
	for _, n := range []int{10, 100} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			e := New()
			for i := range n {
				e.On(event.KindGroupMessage, func(*Context) bool { return true }).
					ID("parity/all/" + strconv.Itoa(i)).
					Handle(parityNoop)
			}
			benchParityProcess(b, e, "hello world")
		})
	}
}

// BenchmarkParityCommand 覆盖互不相同的命令数量与命中位置。
// 这是 v1 commandIndex 与 v2 线性扫描差异最敏感的场景。
func BenchmarkParityCommand(b *testing.B) {
	for _, n := range []int{1, 10, 100, 1000, 4000} {
		b.Run(fmt.Sprintf("%d/HitFirst", n), func(b *testing.B) {
			benchParityProcess(b, buildParity(0, n), "/cmd0 arg1 arg2")
		})
		b.Run(fmt.Sprintf("%d/HitLast", n), func(b *testing.B) {
			benchParityProcess(b, buildParity(0, n), "/cmd"+strconv.Itoa(n-1)+" arg1 arg2")
		})
		b.Run(fmt.Sprintf("%d/Miss", n), func(b *testing.B) {
			benchParityProcess(b, buildParity(0, n), "/unknown arg1 arg2")
		})
	}
}

// BenchmarkParityCommandWithGeneric 模拟真实机器人：20 个非命令 matcher
// 与 N 个命令共存，命令命中。
func BenchmarkParityCommandWithGeneric(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("%d/HitLast", n), func(b *testing.B) {
			benchParityProcess(b, buildParity(20, n), "/cmd"+strconv.Itoa(n-1)+" arg1 arg2")
		})
	}
}

// BenchmarkParityMiddleware 测量全局中间件叠加在命令命中路径上的成本。
func BenchmarkParityMiddleware(b *testing.B) {
	for _, mws := range []int{0, 1, 5, 10} {
		b.Run(strconv.Itoa(mws), func(b *testing.B) {
			e := buildParity(20, 100)
			for range mws {
				e.Use(func(next Handler) Handler {
					return func(c *Context) error { return next(c) }
				})
			}
			benchParityProcess(b, e, "/cmd99 arg1 arg2")
		})
	}
}

// BenchmarkParityRegex 测量正则 matcher 与命令 matcher 共存时的路径。
func BenchmarkParityRegex(b *testing.B) {
	e := buildParity(20, 100)
	for i := range 10 {
		e.OnRegex(event.KindGroupMessage, `^order-[0-9]+$`).
			ID("parity/regex/" + strconv.Itoa(i)).
			Handle(parityNoop)
	}
	benchParityProcess(b, e, "/cmd99 arg1 arg2")
}

// BenchmarkParityBlock 测量 Block 提前终止的收益（命令位于最后，前面 100 个
// 普通 matcher 全部命中并阻断时应显著低于全量扫描）。
func BenchmarkParityBlock(b *testing.B) {
	e := New()
	for i := range 100 {
		e.On(event.KindGroupMessage, func(*Context) bool { return true }).
			ID("parity/block/" + strconv.Itoa(i)).
			Handle(parityNoop)
	}
	e.OnCommand(event.KindGroupMessage, "never").
		ID("parity/block/cmd").
		Handle(parityNoop)
	// 前 100 个 matcher 未设置 Block，这里只测量执行 100 次 handler 的基线。
	benchParityProcess(b, e, "/cmd99 arg1 arg2")
}

// BenchmarkParityReply 测量命令命中并产出回复 effect 的端到端 CPU 路径。
func BenchmarkParityReply(b *testing.B) {
	e := New()
	e.OnCommand(event.KindGroupMessage, "ping").ID("parity/ping").
		Handle(func(c *Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
		})
	benchParityProcess(b, e, "/ping")
}

// BenchmarkParityConcurrent 测量多 goroutine 并发读取同一引擎的扩展性。
func BenchmarkParityConcurrent(b *testing.B) {
	e := buildParity(20, 100)
	ctx := WithEmitter(context.Background(), parityNopEmitter{})
	ev := parityEvent("/cmd99 arg1 arg2")
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := e.Process(ctx, ev); err != nil {
				b.Fatalf("Process: %v", err)
			}
		}
	})
}

// BenchmarkParityEventCommand 隔离 event.Command 的解析成本（v2 每个 Process
// 都会重新拼接文本并取首 token）。
func BenchmarkParityEventCommand(b *testing.B) {
	ev := parityEvent("/cmd99 " + strings.Repeat("x", 64))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = event.Command(ev)
	}
}
