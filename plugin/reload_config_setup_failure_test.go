package plugin

import (
	"context"
	"errors"
	"testing"
)

// TestReloadPluginConfigSetupFailureRestoresOldConfig 回归（#526）：Setup 阶段失败（而非
// 静态校验失败）时，ReloadPluginConfig 回滚必须使用旧配置，而不是用导致失败的
// 新配置再次 Setup 把插件标记为 disabled。
func TestReloadPluginConfigSetupFailureRestoresOldConfig(t *testing.T) {
	type instance struct{ mode string }
	reg := NewRegistry()
	err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "demo-setup-fail", Version: "1.0.0",
				Scope: ScopeAccount, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			ConfigSchema: []ConfigField{{Key: "mode", Type: ConfigTypeString, Required: true}},
			Setup: func(pctx *Context) (any, error) {
				mode := pctx.Config["mode"].(string)
				if mode == "explode" {
					return nil, errors.New("demo-setup-fail: setup exploded")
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
		Config: map[string]map[string]any{"demo-setup-fail": {"mode": "one"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Stop(context.Background()) }()

	// Setup 失败会触发自动回滚并恢复旧配置；框架语义返回 nil（已恢复可用）。
	if err := host.ReloadPluginConfig(context.Background(), "demo-setup-fail", map[string]any{"mode": "explode"}); err != nil {
		t.Fatalf("ReloadPluginConfig with recoverable setup failure: %v", err)
	}
	inst, ok := host.Get("demo-setup-fail")
	if !ok {
		t.Fatal("plugin missing after setup failure rollback")
	}
	if got := inst.(*instance).mode; got != "one" {
		t.Fatalf("restored config mode = %q, want old config \"one\"", got)
	}
	if host.Disabled("demo-setup-fail") {
		t.Fatal("plugin marked disabled despite successful rollback")
	}
	// 回滚后仍可正常重载到新配置。
	if err := host.ReloadPluginConfig(context.Background(), "demo-setup-fail", map[string]any{"mode": "two"}); err != nil {
		t.Fatalf("ReloadPluginConfig after rollback: %v", err)
	}
	inst, _ = host.Get("demo-setup-fail")
	if got := inst.(*instance).mode; got != "two" {
		t.Fatalf("reloaded config mode = %q, want two", got)
	}
}
