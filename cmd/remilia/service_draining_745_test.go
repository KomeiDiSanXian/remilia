package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// 回归 #745：cmd/remilia 的 runtime builder 将 drain 查询函数注入账号 Host。
func TestBuildRuntimePropagatesServiceDraining745(t *testing.T) {
	dir := t.TempDir()
	cfg, ac := cleanupRuntimeConfig(dir)
	var draining atomic.Bool
	captured := make(chan map[string]any, 1)
	registry := plugin.NewRegistry()
	if err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "drainprobe745", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				captured <- pctx.Services
				return nil, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	rt, err := buildRuntime(context.Background(), cfg, ac, registry, nil, slog.Default(), nil, nil, nil, plugin.VersionInfo{}, nil, nil, nil, nil, nil, draining.Load)
	if err != nil {
		t.Fatalf("buildRuntime: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})
	services := <-captured
	fn, ok := services[plugin.ServiceDraining].(func() bool)
	if !ok {
		t.Fatalf("account host ServiceDraining = %T, want func() bool", services[plugin.ServiceDraining])
	}
	if fn() {
		t.Fatal("draining service = true before drain")
	}
	draining.Store(true)
	if !fn() {
		t.Fatal("draining service did not observe drain state")
	}
}
