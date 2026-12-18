package plugin

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestHostSoakConcurrentReloadDisableEnable 覆盖插件生命周期并发压力：
// 8 个 goroutine 在同一 Host 上交错执行 ReloadPlugin/DisablePlugin/EnablePlugin，
// 使用显式 barrier 同时开始；并发期间跨任务竞态由 -race 捕获。结束后恢复
// 启用并发布事件/路由事件，断言只保留 1 个有效订阅与 handler（旧代订阅被清理，
// 无重复 matcher/总线泄漏）。
func TestHostSoakConcurrentReloadDisableEnable(t *testing.T) {
	leaktest.Check(t)
	ctx := context.Background()
	reg := NewRegistry()
	var setups, teardowns, pluginHits, busHits atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("p", ScopeNode),
			Setup: func(pctx *Context) (any, error) {
				setups.Add(1)
				if pctx.Engine != nil {
					pctx.Engine.OnCommand(event.KindGroupMessage, "hit").ID("p/hit").Handle(func(*engine.Context) error {
						pluginHits.Add(1)
						return nil
					})
				}
				if pctx.Bus != nil {
					pctx.Bus.Subscribe("p.event", func(context.Context, any) error {
						busHits.Add(1)
						return nil
					})
				}
				return "p-instance", nil
			},
			Teardown: func(*Context) error {
				teardowns.Add(1)
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	bus := NewBus()
	h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, Engine: eng, Bus: bus})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	const (
		workers = 8
		ops     = 12
	)
	start := make(chan struct{})
	var mu sync.Mutex
	var unexpected []string
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			<-start
			for i := range ops {
				var err error
				switch (w + i) % 3 {
				case 0:
					err = h.ReloadPlugin(ctx, "p")
				case 1:
					err = h.DisablePlugin(ctx, "p")
				case 2:
					err = h.EnablePlugin(ctx, "p")
				}
				if err != nil {
					msg := err.Error()
					if !strings.Contains(msg, "disabled") && !strings.Contains(msg, "not loaded") {
						mu.Lock()
						unexpected = append(unexpected, msg)
						mu.Unlock()
					}
				}
			}
		})
	}
	close(start)
	wg.Wait()
	if len(unexpected) != 0 {
		t.Fatalf("unexpected lifecycle errors: %v", unexpected)
	}
	if err := h.EnablePlugin(ctx, "p"); err != nil {
		t.Fatalf("final EnablePlugin: %v", err)
	}
	if _, ok := h.Get("p"); !ok {
		t.Fatal("plugin missing after concurrent lifecycle soak")
	}

	// 构造只匹配当前 p/hit 的事件；若旧代 matcher 未清理会重复触发。
	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/hit"}},
	}
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got := pluginHits.Load(); got != 1 {
		t.Fatalf("plugin handler hits = %d, want 1 (leaked duplicate matcher?)", got)
	}
	if err := bus.Publish(ctx, "p.event", nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if got := busHits.Load(); got != 1 {
		t.Fatalf("plugin bus hits = %d, want 1 (leaked old subscription?)", got)
	}
	if setups.Load() == 0 || teardowns.Load() == 0 {
		t.Fatalf("lifecycle counters setups=%d teardowns=%d, want >0", setups.Load(), teardowns.Load())
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
