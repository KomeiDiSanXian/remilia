package plugin

import (
	"context"
	"strconv"
	"testing"
)

func benchHostRegistry(b *testing.B, plugins int) *Registry {
	b.Helper()
	reg := NewRegistry()
	for i := range plugins {
		name := "p" + strconv.Itoa(i)
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest(name, ScopeNode),
				Setup:    func(*Context) (any, error) { return name, nil },
				Teardown: func(*Context) error { return nil },
			}
		}); err != nil {
			b.Fatal(err)
		}
	}
	return reg
}

// BenchmarkHostStartStop 测量 Host 生命周期编排开销：单个 goroutine，
// 分别注册 1 个与 8 个 ScopeNode 插件，每次迭代新建 Host 并执行完整的
// Setup/Activate/Start 与 Deactivate/Teardown/Stop，测量每个插件的
// 上下文构造、排序、实例管理与清理成本（不含插件业务逻辑）。
func BenchmarkHostStartStop(b *testing.B) {
	ctx := context.Background()
	for _, count := range []int{1, 8} {
		b.Run(strconv.Itoa(count)+"Plugins", func(b *testing.B) {
			reg := benchHostRegistry(b, count)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg})
				if err != nil {
					b.Fatal(err)
				}
				if err := h.Start(ctx); err != nil {
					b.Fatal(err)
				}
				if err := h.Stop(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkHostReloadInPlace 测量 Host 原地重载：单个 goroutine，1 个
// 插件带 Reload 钩子，每次迭代调用 ReloadPlugin，测量生命周期锁、代次/
// epoch 轮换、Bus 订阅清理与事件发布成本（不含业务重载逻辑）。
func BenchmarkHostReloadInPlace(b *testing.B) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("reloadable", ScopeNode),
			Setup:    func(*Context) (any, error) { return "v1", nil },
			Reload: func(prev any, _ *Context) (any, error) {
				return prev, nil
			},
		}
	}); err != nil {
		b.Fatal(err)
	}
	bus := NewBus()
	h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Bus: bus})
	if err != nil {
		b.Fatal(err)
	}
	if err := h.Start(ctx); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = h.Stop(context.Background()) })
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := h.ReloadPlugin(ctx, "reloadable"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBusPublish 测量插件事件总线同步投递：单个 goroutine，分别向
// 1 个与 8 个无操作订阅者发布事件，测量快照复制、关闭状态检查、顺序同步
// 调用与错误聚合成本。
func BenchmarkBusPublish(b *testing.B) {
	ctx := context.Background()
	for _, subs := range []int{1, 8} {
		b.Run(strconv.Itoa(subs)+"Subscribers", func(b *testing.B) {
			bus := NewBus()
			for range subs {
				bus.Subscribe("bench.event", func(context.Context, any) error { return nil })
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := bus.Publish(ctx, "bench.event", i); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
