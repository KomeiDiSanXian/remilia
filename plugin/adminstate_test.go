package plugin

import (
	"context"
	"testing"
)

// TestHostLoadedAndDisabled 覆盖 admin 写 API 使用的插件状态查询（#187）。
func TestHostLoadedAndDisabled(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("ping", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "ping", nil },
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	host, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if host.Loaded("ping") || host.Disabled("ping") {
		t.Fatal("plugin should be unloaded and enabled before Start")
	}
	ctx := context.Background()
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !host.Loaded("ping") || host.Disabled("ping") {
		t.Fatalf("loaded=%t disabled=%t after Start", host.Loaded("ping"), host.Disabled("ping"))
	}
	if err := host.DisablePlugin(ctx, "ping"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if host.Loaded("ping") || !host.Disabled("ping") {
		t.Fatalf("loaded=%t disabled=%t after Disable", host.Loaded("ping"), host.Disabled("ping"))
	}
	if err := host.EnablePlugin(ctx, "ping"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if !host.Loaded("ping") || host.Disabled("ping") {
		t.Fatalf("loaded=%t disabled=%t after Enable", host.Loaded("ping"), host.Disabled("ping"))
	}
	if host.Loaded("missing") || host.Disabled("missing") {
		t.Fatal("unknown plugin should report false")
	}
	var nilHost *Host
	if nilHost.Loaded("ping") || nilHost.Disabled("ping") {
		t.Fatal("nil host should report false")
	}
}
