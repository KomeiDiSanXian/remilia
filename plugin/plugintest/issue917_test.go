package plugintest_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/plugintest"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// #917：plugintest 必须与 Host 的 WASM scope/state 前缀一致，且每个事件只执行一次 guest。
func TestWASMScopeStateMappingAndSingleDispatch917(t *testing.T) {
	account := identity.AccountRef{Tenant: "tenant-917", Platform: "onebot", Account: "acct-917"}
	cases := []struct {
		name   string
		scope  plugin.Scope
		prefix string
	}{
		{name: "account", scope: plugin.ScopeAccount, prefix: "wasm/" + account.Key() + "/"},
		{name: "node", scope: plugin.ScopeNode, prefix: "wasm/"},
		{name: "cluster", scope: plugin.ScopeCluster, prefix: "wasm/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			name := "scope-" + tc.name
			path := filepath.Join(t.TempDir(), "plugin.wasm")
			if err := sdk.WriteModule(path, sdk.Module{
				Name:      name,
				HostCalls: []sdk.HostCall{sdk.StatePut("kv", "probe", "v")},
				Effects:   []sdk.Effect{sdk.TextEffect("pong")},
			}); err != nil {
				t.Fatalf("WriteModule: %v", err)
			}
			manifest := plugin.Manifest{
				APIVersion:   plugin.APIVersion,
				Name:         name,
				Version:      "1.0.0",
				Scope:        tc.scope,
				Source:       plugin.SourceWASM,
				Isolation:    plugin.IsolationSandbox,
				Capabilities: []plugin.Capability{plugin.CapabilityState},
			}
			factory, err := wasm.Factory(path, manifest, wasm.Options{})
			if err != nil {
				t.Fatalf("wasm.Factory: %v", err)
			}
			env := plugintest.New(t,
				plugintest.WithScope(tc.scope),
				plugintest.WithAccount(account),
			)
			if err := env.Register(factory); err != nil {
				t.Fatalf("Register: %v", err)
			}
			if err := env.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if err := env.SendGroupMessage("chat-917", "ping"); err != nil {
				t.Fatalf("SendGroupMessage: %v", err)
			}
			env.AssertReplies("pong")

			namespace := tc.prefix + name + "/kv"
			raw, err := env.State().Get(ctx, namespace, "probe")
			if err != nil || string(raw) != "v" {
				t.Fatalf("raw state %s/probe = (%q, %v), want v", namespace, raw, err)
			}
			if tc.scope != plugin.ScopeAccount {
				accountNamespace := "wasm/" + account.Key() + "/" + name + "/kv"
				if _, err := env.State().Get(ctx, accountNamespace, "probe"); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("node/cluster state unexpectedly written under account prefix %s: %v", accountNamespace, err)
				}
			}

			view := env.PluginState(name)
			got, err := view.Get(ctx, namespace, "probe")
			if err != nil || string(got) != "v" {
				t.Fatalf("PluginState.Get(%s) = (%q, %v), want v", namespace, got, err)
			}
			if err := view.Put(ctx, namespace, "written", []byte("ok")); err != nil {
				t.Fatalf("PluginState.Put(%s): %v", namespace, err)
			}
			raw, err = env.State().Get(ctx, namespace, "written")
			if err != nil || string(raw) != "ok" {
				t.Fatalf("raw state after PluginState.Put = (%q, %v), want ok", raw, err)
			}
			if _, err := view.Get(ctx, "kv", "probe"); !errors.Is(err, plugin.ErrStateNamespaceForbidden) {
				t.Fatalf("PluginState.Get(outside wasm prefix) = %v, want ErrStateNamespaceForbidden", err)
			}
		})
	}
}
