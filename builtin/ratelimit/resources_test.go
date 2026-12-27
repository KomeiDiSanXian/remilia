package ratelimit

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestPurgeResourcesDescriptorLifecycle 验证 New() 描述的 Setup 只注册 worker（standby 不运行），
// Activate 启动、Deactivate 停止并停 ticker，Teardown/Close 关闭且幂等。
func TestPurgeResourcesDescriptorLifecycle(t *testing.T) {
	d := New()
	pctx := &plugin.Context{
		Ctx:        context.Background(),
		PluginName: "ratelimit",
		Engine:     engine.New(),
		State:      state.NewMemory(),
		Config:     map[string]any{"per_minute": 30, "ban_after": 0, "purge_interval": "1h"},
	}
	inst, err := d.Setup(pctx)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	p := inst.(*Plugin)
	if p.resources == nil {
		t.Fatal("Setup did not create plugin.Resources scope")
	}
	if got := p.resources.Running(); got != 0 {
		t.Fatalf("standby Running() = %d, want 0", got)
	}
	ticker := newManualPurgeTicker()
	p.newTicker = ticker.source
	purged := make(chan struct{}, 1)
	p.onPurge = func() { purged <- struct{}{} }

	if err := d.Activate(pctx); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if got := p.resources.Running(); got != 1 {
		t.Fatalf("active Running() = %d, want 1", got)
	}
	ticker.Tick()
	select {
	case <-purged:
	case <-time.After(5 * time.Second):
		t.Fatal("purge worker did not process tick after Activate")
	}

	if err := d.Deactivate(pctx); err != nil {
		t.Fatalf("Deactivate: %v", err)
	}
	if got := p.resources.Running(); got != 0 {
		t.Fatalf("Running() after Deactivate = %d, want 0", got)
	}
	select {
	case <-ticker.Stopped():
	case <-time.After(5 * time.Second):
		t.Fatal("ticker not stopped after Deactivate")
	}

	if err := d.Teardown(pctx); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := p.startPurge(context.Background()); !errors.Is(err, plugin.ErrResourcesClosed) {
		t.Fatalf("startPurge after Close = %v, want ErrResourcesClosed", err)
	}
}

// TestPurgeManualStartCompatibility 验证直接构造 Plugin 并调用 startPurge 的旧测试路径仍工作，
// Close 后 ticker 停止且重复 Close 幂等。
func TestPurgeManualStartCompatibility(t *testing.T) {
	ticker := newManualPurgeTicker()
	p := &Plugin{
		cfg:        config{purgeInterval: time.Hour},
		now:        time.Now,
		newTicker:  ticker.source,
		windows:    make(map[string][]time.Time),
		cmdWindows: make(map[string][]time.Time),
		warned:     make(map[string]time.Time),
		violations: make(map[string]int),
	}
	purged := make(chan struct{}, 1)
	p.onPurge = func() { purged <- struct{}{} }
	if err := p.startPurge(context.Background()); err != nil {
		t.Fatalf("startPurge: %v", err)
	}
	ticker.Tick()
	select {
	case <-purged:
	case <-time.After(5 * time.Second):
		t.Fatal("manual purge worker did not process tick")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case <-ticker.Stopped():
	case <-time.After(5 * time.Second):
		t.Fatal("ticker not stopped after Close")
	}
}
