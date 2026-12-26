package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

type reloadCapableLifecycle struct {
	fakeLifecycle
	calls []struct {
		name string
		raw  map[string]any
	}
	err error
}

func (l *reloadCapableLifecycle) ReloadPluginConfig(_ context.Context, name string, raw map[string]any) error {
	l.calls = append(l.calls, struct {
		name string
		raw  map[string]any
	}{name: name, raw: raw})
	return l.err
}

func TestRuntimeReloadPluginConfigDelegatesToLifecycle(t *testing.T) {
	ctx := context.Background()
	lc := &reloadCapableLifecycle{}
	rt := &Runtime{cfg: Config{Lifecycle: lc}}
	// #764：未 Prepare 的 lifecycle 不可 reload。
	raw := map[string]any{"version": 1}
	if err := rt.ReloadPluginConfig(ctx, "workflow", raw); !errors.Is(err, ErrNotActive) {
		t.Fatalf("ReloadPluginConfig before Prepare = %v, want ErrNotActive", err)
	}
	if len(lc.calls) != 0 {
		t.Fatalf("lifecycle calls before Prepare = %+v", lc.calls)
	}
	if err := rt.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := rt.ReloadPluginConfig(ctx, "workflow", raw); err != nil {
		t.Fatalf("ReloadPluginConfig: %v", err)
	}
	if len(lc.calls) != 1 || lc.calls[0].name != "workflow" || lc.calls[0].raw["version"] != 1 {
		t.Fatalf("lifecycle calls = %+v", lc.calls)
	}
	lc.err = errors.New("reload rejected")
	if err := rt.ReloadPluginConfig(ctx, "workflow", raw); err == nil || err.Error() != "reload rejected" {
		t.Fatalf("error = %v", err)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := rt.ReloadPluginConfig(ctx, "workflow", raw); !errors.Is(err, ErrNotActive) {
		t.Fatalf("ReloadPluginConfig after Stop = %v, want ErrNotActive", err)
	}
	plain := &Runtime{cfg: Config{Lifecycle: &fakeLifecycle{}}}
	if err := plain.ReloadPluginConfig(ctx, "workflow", raw); err != nil {
		t.Fatalf("unsupported lifecycle should no-op: %v", err)
	}
}

type schedulerReloadLifecycle struct {
	fakeLifecycle
	calls []scheduler.ServiceConfig
	err   error
}

func (l *schedulerReloadLifecycle) ReloadSchedulerJobs(_ context.Context, cfg scheduler.ServiceConfig) error {
	l.calls = append(l.calls, cfg)
	return l.err
}

func TestRuntimeReloadSchedulerJobsDelegatesAndAccountManagerAggregates(t *testing.T) {
	ctx := context.Background()
	lc := &schedulerReloadLifecycle{}
	rt := &Runtime{cfg: Config{Lifecycle: lc}}
	if err := rt.ReloadSchedulerJobs(ctx, scheduler.ServiceConfig{Jobs: []scheduler.DeclarativeJob{{Name: "hb", Schedule: "@hourly"}}}); !errors.Is(err, ErrNotActive) {
		t.Fatalf("ReloadSchedulerJobs before Prepare = %v, want ErrNotActive", err)
	}
	if err := rt.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	cfg := scheduler.ServiceConfig{Jobs: []scheduler.DeclarativeJob{{Name: "hb", Schedule: "@hourly"}}}
	if err := rt.ReloadSchedulerJobs(ctx, cfg); err != nil {
		t.Fatalf("ReloadSchedulerJobs: %v", err)
	}
	if len(lc.calls) != 1 || len(lc.calls[0].Jobs) != 1 || lc.calls[0].Jobs[0].Name != "hb" {
		t.Fatalf("lifecycle calls = %+v", lc.calls)
	}
	plain := &Runtime{cfg: Config{Lifecycle: &fakeLifecycle{}}}
	if err := plain.ReloadSchedulerJobs(ctx, cfg); err != nil {
		t.Fatalf("unsupported lifecycle should no-op: %v", err)
	}

	lcA, lcB := &schedulerReloadLifecycle{}, &schedulerReloadLifecycle{err: errors.New("account b rejected")}
	rtA := &Runtime{cfg: Config{Lifecycle: lcA}}
	rtB := &Runtime{cfg: Config{Lifecycle: lcB}}
	if err := rtA.Prepare(ctx); err != nil {
		t.Fatalf("Prepare A: %v", err)
	}
	if err := rtB.Prepare(ctx); err != nil {
		t.Fatalf("Prepare B: %v", err)
	}
	m := &AccountManager{prepared: map[string]*Runtime{
		"a": rtA,
		"b": rtB,
	}}
	err := m.ReloadSchedulerJobs(ctx, cfg)
	if err == nil || !strings.Contains(err.Error(), "account b rejected") {
		t.Fatalf("AccountManager ReloadSchedulerJobs err = %v", err)
	}
	if len(lcA.calls) != 1 || len(lcB.calls) != 1 {
		t.Fatalf("multi-account calls = %d/%d, want 1/1", len(lcA.calls), len(lcB.calls))
	}
}
