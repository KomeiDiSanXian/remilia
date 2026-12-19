package runtime

import (
	"context"
	"errors"
	"testing"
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
