package wasm

import (
	"context"
	"io"
	"log/slog"
	"testing"
)

// BenchmarkWASMHandle 测量单次 WASM 插件事件调用：单个 goroutine，预加载
// echo fixture（guest alloc/handle 返回 1 条文本效果），每次迭代调用 Handle
// 并校验返回 1 条效果，测量参数 JSON 编码、wazero 调用、响应读取/解码与
// Effect 构造的端到端成本（不含模块编译/实例化）。
func BenchmarkWASMHandle(b *testing.B) {
	path := writeFixture(b, fixtureOptions{})
	p, err := New(context.Background(), path, testManifest("echo"), Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = p.Close() })
	ctx := context.Background()
	ev := testEvent()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		effects, err := p.Handle(ctx, ev)
		if err != nil {
			b.Fatal(err)
		}
		if len(effects) != 1 {
			b.Fatalf("effects = %d, want 1", len(effects))
		}
	}
}
