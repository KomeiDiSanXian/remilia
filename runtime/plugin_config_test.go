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
	lc := &reloadCapableLifecycle{}
	rt := &Runtime{cfg: Config{Lifecycle: lc}}
	raw := map[string]any{"version": 1}
	if err := rt.ReloadPluginConfig(context.Background(), "workflow", raw); err != nil {
		t.Fatalf("ReloadPluginConfig: %v", err)
	}
	if len(lc.calls) != 1 || lc.calls[0].name != "workflow" || lc.calls[0].raw["version"] != 1 {
		t.Fatalf("lifecycle calls = %+v", lc.calls)
	}
	lc.err = errors.New("reload rejected")
	if err := rt.ReloadPluginConfig(context.Background(), "workflow", raw); err == nil || err.Error() != "reload rejected" {
		t.Fatalf("error = %v", err)
	}
	plain := &Runtime{cfg: Config{Lifecycle: &fakeLifecycle{}}}
	if err := plain.ReloadPluginConfig(context.Background(), "workflow", raw); err != nil {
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
	lc := &schedulerReloadLifecycle{}
	rt := &Runtime{cfg: Config{Lifecycle: lc}}
	cfg := scheduler.ServiceConfig{Jobs: []scheduler.DeclarativeJob{{Name: "hb", Schedule: "@hourly"}}}
	if err := rt.ReloadSchedulerJobs(context.Background(), cfg); err != nil {
		t.Fatalf("ReloadSchedulerJobs: %v", err)
	}
	if len(lc.calls) != 1 || len(lc.calls[0].Jobs) != 1 || lc.calls[0].Jobs[0].Name != "hb" {
		t.Fatalf("lifecycle calls = %+v", lc.calls)
	}
	plain := &Runtime{cfg: Config{Lifecycle: &fakeLifecycle{}}}
	if err := plain.ReloadSchedulerJobs(context.Background(), cfg); err != nil {
		t.Fatalf("unsupported lifecycle should no-op: %v", err)
	}

	lcA, lcB := &schedulerReloadLifecycle{}, &schedulerReloadLifecycle{err: errors.New("account b rejected")}
	m := &AccountManager{prepared: map[string]*Runtime{
		"a": {cfg: Config{Lifecycle: lcA}},
		"b": {cfg: Config{Lifecycle: lcB}},
	}}
	err := m.ReloadSchedulerJobs(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "account b rejected") {
		t.Fatalf("AccountManager ReloadSchedulerJobs err = %v", err)
	}
	if len(lcA.calls) != 1 || len(lcB.calls) != 1 {
		t.Fatalf("multi-account calls = %d/%d, want 1/1", len(lcA.calls), len(lcB.calls))
	}
}
