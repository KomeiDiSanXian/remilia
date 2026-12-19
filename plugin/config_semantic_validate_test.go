package plugin

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
)

func TestValidateConfigHookSharedByCheckAndStartup(t *testing.T) {
	sentinel := errors.New("semantic validation failed")
	calls := 0
	factory := func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "semantic", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			ConfigSchema: []ConfigField{
				{Key: "mode", Type: ConfigTypeString, Default: "default"},
			},
			ValidateConfig: func(raw map[string]any) error {
				calls++
				if raw["mode"] == "bad" {
					return sentinel
				}
				return nil
			},
			Setup: func(*Context) (any, error) { return "ok", nil },
		}
	}
	reg := NewRegistry()
	if err := reg.Register(factory); err != nil {
		t.Fatalf("Register: %v", err)
	}
	configs := map[string]map[string]any{"semantic": {"mode": "bad"}}
	checkErr := reg.ValidatePluginConfigs(configs)
	if !errors.Is(checkErr, sentinel) || !strings.Contains(checkErr.Error(), `plugin: config "semantic"`) {
		t.Fatalf("ValidatePluginConfigs error = %v, want sentinel wrapped with plugin name", checkErr)
	}

	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(), Config: configs,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	startErr := h.Start(context.Background())
	if startErr == nil || !errors.Is(startErr, sentinel) {
		t.Fatalf("Start error = %v, want sentinel", startErr)
	}
	if checkErr.Error() != startErr.Error() {
		t.Fatalf("--check error %q != startup error %q", checkErr, startErr)
	}

	// 合法配置通过并保留 schema 默认值。
	goodCfg := map[string]map[string]any{"semantic": {}}
	if err := reg.ValidatePluginConfigs(goodCfg); err != nil {
		t.Fatalf("ValidatePluginConfigs valid: %v", err)
	}
	hGood, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(), Config: goodCfg,
	})
	if err != nil {
		t.Fatalf("NewHost valid: %v", err)
	}
	if err := hGood.Start(context.Background()); err != nil {
		t.Fatalf("Start valid: %v", err)
	}
	t.Cleanup(func() { _ = hGood.Stop(context.Background()) })
	if calls < 2 {
		t.Fatalf("ValidateConfig calls = %d, want both --check and startup paths", calls)
	}
}

func TestValidateConfigHookWithoutSchema(t *testing.T) {
	reg := NewRegistry()
	called := false
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "semantic-only", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			ValidateConfig: func(raw map[string]any) error {
				called = true
				if raw["flag"] == false {
					return errors.New("flag must be true")
				}
				return nil
			},
			Setup: func(*Context) (any, error) { return "ok", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	configs := map[string]map[string]any{"semantic-only": {"flag": false}}
	if err := reg.ValidatePluginConfigs(configs); err == nil || !called {
		t.Fatalf("ValidatePluginConfigs = %v called=%v", err, called)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(), Config: configs,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "flag must be true") {
		t.Fatalf("Start = %v", err)
	}
}
