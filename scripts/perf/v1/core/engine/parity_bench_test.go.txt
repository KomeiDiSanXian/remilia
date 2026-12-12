//go:build v1parity

package engine

// parity_bench_test.go 是 v1/v2 引擎热路径对照基准的 v1 侧实现。
// 与 v2 engine/parity_bench_test.go 的 BenchmarkParity* 场景逐项对应。
//
// 本文件只用于对照测量，不进入 v1 冻结分支。

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	ctxpkg "github.com/KomeiDiSanXian/remilia/core/context"
	"github.com/KomeiDiSanXian/remilia/infra/logger"
	"github.com/KomeiDiSanXian/remilia/platform"
)

func TestMain(m *testing.M) {
	logger.InitNop()
	os.Exit(m.Run())
}

func parityV1Ctx(text string) *ctxpkg.Context {
	evt := newTestPlatformEventWithContent(platform.EventKindGroupMessage, text)
	return ctxpkg.NewContextFromEvent(evt, nil)
}

func parityV1Noop(*ctxpkg.Context) error { return nil }

func buildParityV1(tb testing.TB, generic, commands int) *Engine {
	e := newEngineForTest(tb, WithNoBackgroundWorkers(), WithExecPoolDisabled())
	for i := 0; i < generic; i++ {
		m := e.On(string(platform.EventKindGroupMessage), func(*ctxpkg.Context) bool { return false })
		m.Source = "parity/gen/" + strconv.Itoa(i)
		m.Handle(parityV1Noop)
	}
	for i := 0; i < commands; i++ {
		m := e.OnCommand(string(platform.EventKindGroupMessage), "/cmd"+strconv.Itoa(i))
		m.Source = "parity/cmd/" + strconv.Itoa(i)
		m.Handle(parityV1Noop)
	}
	return e
}

func benchParityV1Process(b *testing.B, e *Engine, text string) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.ProcessEventSync(parityV1Ctx(text))
	}
}

func BenchmarkParityEmpty(b *testing.B) {
	e := newEngineForTest(b, WithNoBackgroundWorkers(), WithExecPoolDisabled())
	benchParityV1Process(b, e, "hello world")
}

func BenchmarkParityGeneric(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("%d/NoMatch", n), func(b *testing.B) {
			benchParityV1Process(b, buildParityV1(b, n, 0), "hello world")
		})
	}
}

func BenchmarkParityGenericAllMatch(b *testing.B) {
	for _, n := range []int{10, 100} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			e := newEngineForTest(b, WithNoBackgroundWorkers(), WithExecPoolDisabled())
			for i := 0; i < n; i++ {
				m := e.On(string(platform.EventKindGroupMessage), func(*ctxpkg.Context) bool { return true })
				m.Source = "parity/all/" + strconv.Itoa(i)
				m.Handle(parityV1Noop)
			}
			benchParityV1Process(b, e, "hello world")
		})
	}
}

func BenchmarkParityCommand(b *testing.B) {
	for _, n := range []int{1, 10, 100, 1000, 4000} {
		b.Run(fmt.Sprintf("%d/HitFirst", n), func(b *testing.B) {
			benchParityV1Process(b, buildParityV1(b, 0, n), "/cmd0 arg1 arg2")
		})
		b.Run(fmt.Sprintf("%d/HitLast", n), func(b *testing.B) {
			benchParityV1Process(b, buildParityV1(b, 0, n), "/cmd"+strconv.Itoa(n-1)+" arg1 arg2")
		})
		b.Run(fmt.Sprintf("%d/Miss", n), func(b *testing.B) {
			benchParityV1Process(b, buildParityV1(b, 0, n), "/unknown arg1 arg2")
		})
	}
}

func BenchmarkParityCommandWithGeneric(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("%d/HitLast", n), func(b *testing.B) {
			benchParityV1Process(b, buildParityV1(b, 20, n), "/cmd"+strconv.Itoa(n-1)+" arg1 arg2")
		})
	}
}

func BenchmarkParityMiddleware(b *testing.B) {
	for _, mws := range []int{0, 1, 5, 10} {
		b.Run(strconv.Itoa(mws), func(b *testing.B) {
			e := buildParityV1(b, 20, 100)
			for i := 0; i < mws; i++ {
				e.Use(func(next ctxpkg.Handler) ctxpkg.Handler {
					return func(c *ctxpkg.Context) error { return next(c) }
				})
			}
			benchParityV1Process(b, e, "/cmd99 arg1 arg2")
		})
	}
}

func BenchmarkParityRegex(b *testing.B) {
	e := buildParityV1(b, 20, 100)
	for i := 0; i < 10; i++ {
		m := e.On(string(platform.EventKindGroupMessage), ctxpkg.OnRegex(`^order-[0-9]+$`))
		m.Source = "parity/regex/" + strconv.Itoa(i)
		m.Handle(parityV1Noop)
	}
	benchParityV1Process(b, e, "/cmd99 arg1 arg2")
}

func BenchmarkParityBlock(b *testing.B) {
	e := newEngineForTest(b, WithNoBackgroundWorkers(), WithExecPoolDisabled())
	for i := 0; i < 100; i++ {
		m := e.On(string(platform.EventKindGroupMessage), func(*ctxpkg.Context) bool { return true })
		m.Source = "parity/block/" + strconv.Itoa(i)
		m.Handle(parityV1Noop)
	}
	m := e.OnCommand(string(platform.EventKindGroupMessage), "/never")
	m.Source = "parity/block/cmd"
	m.Handle(parityV1Noop)
	benchParityV1Process(b, e, "/cmd99 arg1 arg2")
}

func BenchmarkParityConcurrent(b *testing.B) {
	e := buildParityV1(b, 20, 100)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			e.ProcessEventSync(parityV1Ctx("/cmd99 arg1 arg2"))
		}
	})
}

func BenchmarkParityExtractCommand(b *testing.B) {
	s := "/cmd99 " + strings.Repeat("x", 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = extractCommand(s)
	}
}
