package app

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// 回归 #745：账号插件 Host 必须通过 Deps.Draining 收到可调用的
// ServiceDraining；nil 时不注入该 key。
func TestAccountHostServiceDrainingInjection745(t *testing.T) {
	dir := t.TempDir()
	cfg, ac := baseConfig(dir)
	capture := &serviceCapture{}
	var draining atomic.Bool
	rt, err := BuildRuntimeWithOptions(context.Background(), cfg, ac, Deps{
		Registry: captureRegistry(t, capture),
		Logger:   slog.Default(),
		Draining: draining.Load,
	}, RuntimeOptions{Outbox: &noopOutbox{}, State: state.NewMemory()})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})
	raw, ok := capture.services[plugin.ServiceDraining]
	if !ok {
		t.Fatal("account host did not receive plugin.ServiceDraining")
	}
	fn, ok := raw.(func() bool)
	if !ok {
		t.Fatalf("ServiceDraining type = %T, want func() bool", raw)
	}
	if fn() {
		t.Fatal("draining service = true before drain")
	}
	draining.Store(true)
	if !fn() {
		t.Fatal("draining service did not observe true state")
	}

	// nil Draining 时不注入（离线/测试行为保持）。
	services := Deps{}.services()
	if _, exists := services[plugin.ServiceDraining]; exists {
		t.Fatal("nil Draining must not inject ServiceDraining")
	}
	services = (Deps{Draining: draining.Load}).services()
	if got, ok := services[plugin.ServiceDraining].(func() bool); !ok || !got() {
		t.Fatalf("Deps.services ServiceDraining = %T, want func() bool true", services[plugin.ServiceDraining])
	}
}
