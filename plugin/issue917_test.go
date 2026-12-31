package plugin_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func issue917Manifest(name string) plugin.Manifest {
	return plugin.Manifest{
		APIVersion: plugin.APIVersion,
		Name:       name,
		Version:    "1.0.0",
		Scope:      plugin.ScopeAccount,
		Source:     plugin.SourceNative,
		Isolation:  plugin.IsolationInProc,
	}
}

// #917：public ValidateConfig 与 DiagnoseConfig 必须接受 Host 配置层保留键并继续拒绝未知键。
func TestValidateConfigAndDiagnoseAcceptHostReservedKeys917(t *testing.T) {
	schema := []plugin.ConfigField{
		{Key: "mode", Type: plugin.ConfigTypeString, Default: "safe"},
	}
	reserved := plugin.HostReservedConfigKeys()
	if !reserved["enabled"] {
		t.Fatalf("HostReservedConfigKeys() = %v, want enabled", reserved)
	}
	reserved["injected"] = true
	if plugin.HostReservedConfigKeys()["injected"] {
		t.Fatal("HostReservedConfigKeys returned a shared mutable map")
	}

	got, err := plugin.ValidateConfig(schema, map[string]any{"enabled": false})
	if err != nil {
		t.Fatalf("ValidateConfig(enabled): %v", err)
	}
	if got["mode"] != "safe" || got["enabled"] != false {
		t.Fatalf("ValidateConfig result = %#v, want mode=safe enabled=false", got)
	}
	if _, err := plugin.ValidateConfig(schema, map[string]any{"enabled": false, "unknown_key": true}); err == nil ||
		!strings.Contains(err.Error(), `unknown config key(s) "unknown_key"`) {
		t.Fatalf("ValidateConfig(unknown) = %v, want unknown config key error", err)
	}

	desc := &plugin.Descriptor{Manifest: issue917Manifest("diag917"), ConfigSchema: schema}
	if diags := plugin.DiagnoseConfig(desc, map[string]any{"enabled": false}); len(diags) != 0 {
		t.Fatalf("DiagnoseConfig(enabled) = %+v, want none", diags)
	}
	if diags := plugin.DiagnoseConfig(desc, map[string]any{"mode": "fast", "enabled": true}); len(diags) != 0 {
		t.Fatalf("DiagnoseConfig(mode+enabled) = %+v, want none", diags)
	}
	if diags := plugin.DiagnoseConfig(desc, map[string]any{"unknown_key": true}); len(diags) != 1 ||
		!strings.Contains(diags[0].Reason, "unknown config key") {
		t.Fatalf("DiagnoseConfig(unknown) = %+v, want unknown config key diagnostic", diags)
	}
}

// #917：ValidatePluginConfigs 必须覆盖已注册但未配置的插件（必填/默认值/校验钩子与 Host 一致）。
func TestValidatePluginConfigsValidatesRegisteredPluginsWithoutEntries917(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: issue917Manifest("required917"),
			ConfigSchema: []plugin.ConfigField{
				{Key: "token", Type: plugin.ConfigTypeString, Required: true},
			},
		}
	}); err != nil {
		t.Fatalf("Register(required917): %v", err)
	}
	for name, configs := range map[string]map[string]map[string]any{
		"nil configs":   nil,
		"empty configs": {},
	} {
		t.Run(name, func(t *testing.T) {
			err := reg.ValidatePluginConfigs(configs)
			if err == nil || !strings.Contains(err.Error(), `plugin: config "required917"`) ||
				!strings.Contains(err.Error(), `required config key "token" is missing`) {
				t.Fatalf("ValidatePluginConfigs(%s) = %v, want missing required error", name, err)
			}
		})
	}
	if err := reg.ValidatePluginConfigs(map[string]map[string]any{
		"required917": {"token": "abc", "enabled": false},
	}); err != nil {
		t.Fatalf("ValidatePluginConfigs(valid with enabled) = %v", err)
	}
	if err := reg.ValidatePluginConfigs(map[string]map[string]any{
		"required917": {"token": "abc", "bogus": true},
	}); err == nil || !strings.Contains(err.Error(), "unknown config key") {
		t.Fatalf("ValidatePluginConfigs(unknown) = %v, want unknown config key error", err)
	}

	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	startErr := host.Start(context.Background())
	checkErr := reg.ValidatePluginConfigs(nil)
	if startErr == nil || checkErr == nil || checkErr.Error() != startErr.Error() {
		t.Fatalf("ValidatePluginConfigs error %v != Host Start error %v", checkErr, startErr)
	}
	_ = host.Stop(context.Background())

	// 注册插件缺少配置条目时，ConfigSchema 默认值与 ValidateConfig 钩子仍必须执行。
	hookReg := plugin.NewRegistry()
	hookCalls := 0
	var seen map[string]any
	if err := hookReg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: issue917Manifest("defaulted917"),
			ConfigSchema: []plugin.ConfigField{
				{Key: "mode", Type: plugin.ConfigTypeString, Default: "safe"},
			},
			ValidateConfig: func(cfg map[string]any) error {
				hookCalls++
				seen = cfg
				if cfg["mode"] != "safe" {
					return errors.New("default mode not applied")
				}
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register(defaulted917): %v", err)
	}
	if err := hookReg.ValidatePluginConfigs(nil); err != nil {
		t.Fatalf("ValidatePluginConfigs(defaulted absent) = %v", err)
	}
	if hookCalls != 1 || seen["mode"] != "safe" {
		t.Fatalf("ValidateConfig hook calls=%d seen=%#v, want one call with default mode=safe", hookCalls, seen)
	}

	// 只声明 ValidateConfig 钩子、无 ConfigSchema 的插件同样在缺少条目时被校验。
	validatorReg := plugin.NewRegistry()
	validatorCalls := 0
	if err := validatorReg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: issue917Manifest("validator917"),
			ValidateConfig: func(map[string]any) error {
				validatorCalls++
				return errors.New("validator917: flag is required")
			},
		}
	}); err != nil {
		t.Fatalf("Register(validator917): %v", err)
	}
	if err := validatorReg.ValidatePluginConfigs(nil); err == nil ||
		!strings.Contains(err.Error(), `plugin: config "validator917"`) ||
		!strings.Contains(err.Error(), "flag is required") ||
		validatorCalls != 1 {
		t.Fatalf("ValidatePluginConfigs(validator absent) = %v calls=%d", err, validatorCalls)
	}
}
