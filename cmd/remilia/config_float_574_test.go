package main

import (
	"math"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestCheckRejectsNonFiniteFloatPluginConfig574 验证 #574：--check/启动共用
// ValidatePluginConfigs 对 YAML 解析出的 ConfigTypeFloat NaN/±Inf 一致拒绝。
func TestCheckRejectsNonFiniteFloatPluginConfig574(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "float574", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			ConfigSchema: []plugin.ConfigField{
				{Key: "ratio", Type: plugin.ConfigTypeFloat, Min: new(float64(0)), Max: new(float64(1))},
			},
			Setup: func(*plugin.Context) (any, error) { return "ok", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	for _, tc := range []struct {
		name  string
		value string
		check func(float64) bool
	}{
		{name: "nan", value: ".nan", check: func(v float64) bool { return math.IsNaN(v) }},
		{name: "pos_inf", value: ".inf", check: func(v float64) bool { return math.IsInf(v, 1) }},
		{name: "neg_inf", value: "-.inf", check: func(v float64) bool { return math.IsInf(v, -1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfig(writeConfig(t, "plugins:\n  float574:\n    ratio: "+tc.value+"\n"+base))
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			if raw, ok := cfg.Plugins["float574"]["ratio"].(float64); !ok || !tc.check(raw) {
				t.Fatalf("YAML ratio = %#v, want non-finite float for %s", cfg.Plugins["float574"]["ratio"], tc.name)
			}
			checkErr := reg.ValidatePluginConfigs(cfg.Plugins)
			if checkErr == nil || !strings.Contains(checkErr.Error(), `plugin: config "float574"`) || !strings.Contains(checkErr.Error(), "expected float") {
				t.Fatalf("--check error = %v, want expected float rejection", checkErr)
			}
			account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
			h, err := plugin.NewHost(plugin.HostConfig{
				Scope:    plugin.ScopeAccount,
				Account:  &account,
				Registry: reg,
				Engine:   engine.New(),
				Config:   cfg.Plugins,
			})
			if err != nil {
				t.Fatalf("NewHost: %v", err)
			}
			startErr := h.Start(t.Context())
			if startErr == nil || startErr.Error() != checkErr.Error() {
				t.Fatalf("startup error = %v, check error = %v, want identical rejection", startErr, checkErr)
			}
		})
	}
}
