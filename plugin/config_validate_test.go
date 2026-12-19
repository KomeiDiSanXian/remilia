package plugin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func testAccountRef() identity.AccountRef {
	return identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
}

func TestValidateConfigHookRunsInCheckAndHostSetup(t *testing.T) {
	setupCalls := 0
	var mu sync.Mutex
	reg := NewRegistry()
	err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "demo", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			ConfigSchema: []ConfigField{
				{Key: "mode", Type: ConfigTypeString, Default: "safe"},
			},
			ValidateConfig: func(cfg map[string]any) error {
				if cfg["mode"] != "safe" {
					return errors.New("demo: mode must be safe")
				}
				return nil
			},
			Setup: func(*Context) (any, error) {
				mu.Lock()
				setupCalls++
				mu.Unlock()
				return struct{}{}, nil
			},
		}
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := reg.ValidatePluginConfigs(map[string]map[string]any{"demo": {}}); err != nil {
		t.Fatalf("default-filled valid config rejected: %v", err)
	}
	err = reg.ValidatePluginConfigs(map[string]map[string]any{"demo": {"mode": "unsafe"}})
	if err == nil || !strings.Contains(err.Error(), `plugin: config "demo": demo: mode must be safe`) {
		t.Fatalf("validate config error = %v", err)
	}
	// 未知字段仍由 ConfigSchema 先拒绝。
	err = reg.ValidatePluginConfigs(map[string]map[string]any{"demo": {"unknown": true}})
	if err == nil || !strings.Contains(err.Error(), "unknown config key") {
		t.Fatalf("unknown key error = %v", err)
	}

	account := testAccountRef()
	host, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Config: map[string]map[string]any{"demo": {"mode": "unsafe"}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Prepare(context.Background()); err == nil || !strings.Contains(err.Error(), "mode must be safe") {
		t.Fatalf("Host Prepare error = %v", err)
	}
	mu.Lock()
	calls := setupCalls
	mu.Unlock()
	if calls != 0 {
		t.Fatalf("Setup called despite ValidateConfig failure: %d", calls)
	}
}

func TestReloadPluginConfigHookPreservesOldInstanceOnFailureAndAppliesNew(t *testing.T) {
	type instance struct{ mode string }
	reg := NewRegistry()
	err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "demo-cfg", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			ConfigSchema: []ConfigField{{Key: "mode", Type: ConfigTypeString, Required: true}},
			ValidateConfig: func(cfg map[string]any) error {
				if cfg["mode"] == "bad" {
					return errors.New("demo-cfg: invalid mode")
				}
				return nil
			},
			Setup: func(pctx *Context) (any, error) {
				return &instance{mode: pctx.Config["mode"].(string)}, nil
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				mode := pctx.Config["mode"].(string)
				if prev.(*instance).mode == mode {
					return prev, nil
				}
				return &instance{mode: mode}, nil
			},
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	account := testAccountRef()
	host, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
		Config: map[string]map[string]any{"demo-cfg": {"mode": "one"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Stop(context.Background()) }()
	if err := host.ReloadPluginConfig(context.Background(), "demo-cfg", map[string]any{"mode": "bad"}); err == nil || !strings.Contains(err.Error(), "invalid mode") {
		t.Fatalf("invalid config reload error = %v", err)
	}
	inst, _ := host.Get("demo-cfg")
	if inst.(*instance).mode != "one" {
		t.Fatalf("old instance lost: %+v", inst)
	}
	if err := host.ReloadPluginConfig(context.Background(), "demo-cfg", map[string]any{"mode": "two"}); err != nil {
		t.Fatalf("valid config reload: %v", err)
	}
	inst, _ = host.Get("demo-cfg")
	if inst.(*instance).mode != "two" {
		t.Fatalf("new config not applied: %+v", inst)
	}
	if err := host.ReloadPluginConfig(context.Background(), "demo-cfg", map[string]any{"unknown": true}); err == nil || !strings.Contains(err.Error(), "unknown config key") {
		t.Fatalf("schema-invalid config reload error = %v", err)
	}
}

func TestInPlaceReloadValidatesFreshConfigAndKeepsOldOnFailure(t *testing.T) {
	type instance struct{ value string }
	configs := map[string]map[string]any{"demo": {"mode": "one"}}
	reg := NewRegistry()
	err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "demo", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			ConfigSchema: []ConfigField{{Key: "mode", Type: ConfigTypeString, Required: true}},
			ValidateConfig: func(cfg map[string]any) error {
				mode, _ := cfg["mode"].(string)
				if mode == "bad" {
					return errors.New("bad: unsupported mode")
				}
				return nil
			},
			Setup: func(pctx *Context) (any, error) {
				return &instance{value: pctx.Config["mode"].(string)}, nil
			},
			Reload: func(prev any, pctx *Context) (any, error) {
				old := prev.(*instance)
				if mode := pctx.Config["mode"].(string); mode != old.value {
					return &instance{value: mode}, nil
				}
				return prev, nil
			},
		}
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := testAccountRef()
	host, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg, Config: configs,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	inst, _ := host.Get("demo")
	if inst.(*instance).value != "one" {
		t.Fatalf("initial instance = %+v", inst)
	}
	configs["demo"] = map[string]any{"mode": "bad"}
	err = host.ReloadPlugin(context.Background(), "demo")
	if err == nil || !strings.Contains(err.Error(), "bad: unsupported mode") {
		t.Fatalf("invalid reload error = %v", err)
	}
	inst, _ = host.Get("demo")
	if inst.(*instance).value != "one" {
		t.Fatalf("old instance lost after failed reload: %+v", inst)
	}
	configs["demo"] = map[string]any{"mode": "two"}
	if err := host.ReloadPlugin(context.Background(), "demo"); err != nil {
		t.Fatalf("valid reload: %v", err)
	}
	inst, _ = host.Get("demo")
	if inst.(*instance).value != "two" {
		t.Fatalf("new config not applied on reload: %+v", inst)
	}
	if err := host.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
