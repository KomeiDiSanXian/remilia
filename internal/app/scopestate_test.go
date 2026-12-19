package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func scopeTestRegistry(t *testing.T, namesToScopes map[string]plugin.Scope) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	for name, scope := range namesToScopes {
		err := reg.Register(func() *plugin.Descriptor {
			return &plugin.Descriptor{Manifest: plugin.Manifest{
				APIVersion: "v2", Name: name, Version: "1.0.0",
				Scope: scope, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			}}
		})
		if err != nil {
			t.Fatalf("Register %s: %v", name, err)
		}
	}
	return reg
}

func scopeTestConfig(backend, dir string) *Config {
	return &Config{
		Version: 1,
		Node:    NodeConfig{ID: "node-a"},
		State:   StateConfig{Backend: backend, Dir: dir},
		HA: HAConfig{
			Mode:    "process",
			Profile: "standard",
			Lease:   LeaseConfig{Backend: "memory"},
			Spool:   SpoolConfig{Backend: "wal"},
			Outbox:  OutboxConfig{Backend: "file"},
		},
	}
}

// TestValidatePluginScopeState629 验证存在 node/cluster 插件时易失状态配置被
// --check/doctor 同源校验明确拒绝，仅账号插件保持兼容。
func TestValidatePluginScopeState629(t *testing.T) {
	nodeReg := scopeTestRegistry(t, map[string]plugin.Scope{"nodeplug": plugin.ScopeNode})
	clusterReg := scopeTestRegistry(t, map[string]plugin.Scope{"clusterplug": plugin.ScopeCluster})
	accountReg := scopeTestRegistry(t, map[string]plugin.Scope{"acctplug": plugin.ScopeAccount})
	memoryCfg := scopeTestConfig("memory", "")
	if err := ValidatePluginScopeState(memoryCfg, accountReg, nil); err != nil {
		t.Fatalf("account-only memory config rejected: %v", err)
	}
	for name, reg := range map[string]*plugin.Registry{"node": nodeReg, "cluster": clusterReg} {
		if err := ValidatePluginScopeState(memoryCfg, reg, nil); err == nil || !strings.Contains(err.Error(), "persistent state.backend") {
			t.Fatalf("%s memory config = %v, want persistent backend error", name, err)
		}
		fileNoDir := scopeTestConfig("file", "")
		if err := ValidatePluginScopeState(fileNoDir, reg, nil); err == nil || !strings.Contains(err.Error(), "state.dir") {
			t.Fatalf("%s file without dir = %v, want state.dir error", name, err)
		}
		if err := ValidatePluginScopeState(scopeTestConfig("sqlite", ""), reg, nil); err == nil || !strings.Contains(err.Error(), "state.dir") {
			t.Fatalf("%s sqlite without dir = %v, want state.dir error", name, err)
		}
		if err := ValidatePluginScopeState(scopeTestConfig("file", t.TempDir()), reg, nil); err != nil {
			t.Fatalf("%s file with dir rejected: %v", name, err)
		}
		if err := ValidatePluginScopeState(scopeTestConfig("redis", ""), reg, nil); err != nil {
			t.Fatalf("%s redis rejected: %v", name, err)
		}
		disabled := map[string]bool{}
		for _, n := range reg.Names() {
			disabled[n] = true
		}
		if err := ValidatePluginScopeState(memoryCfg, reg, disabled); err != nil {
			t.Fatalf("%s disabled plugin still rejected memory config: %v", name, err)
		}
	}
}

// TestPluginScopeStoresPersistIsolateAndShare629 验证 node 状态按节点持久化、
// cluster 状态跨节点共享、node/cluster/account 前缀隔离（file/sqlite）。
func TestPluginScopeStoresPersistIsolateAndShare629(t *testing.T) {
	for _, backend := range []string{"file", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			cfg := scopeTestConfig(backend, filepath.Join(dir, "state"))
			nodeA, clusterA, closeA, err := OpenPluginStateStores(ctx, cfg, "node-a")
			if err != nil {
				t.Fatalf("OpenPluginStateStores A: %v", err)
			}
			if err := nodeA.Put(ctx, "plugin", "k", []byte("node-a-state")); err != nil {
				t.Fatalf("nodeA Put: %v", err)
			}
			if err := clusterA.Put(ctx, "plugin", "k", []byte("cluster-state")); err != nil {
				t.Fatalf("clusterA Put: %v", err)
			}
			if err := closeA(); err != nil {
				t.Fatalf("close A: %v", err)
			}
			// 模拟同一节点重启：node 状态恢复，cluster 状态共享。
			nodeA2, clusterA2, closeA2, err := OpenPluginStateStores(ctx, cfg, "node-a")
			if err != nil {
				t.Fatalf("reopen A: %v", err)
			}
			got, err := nodeA2.Get(ctx, "plugin", "k")
			if err != nil || string(got) != "node-a-state" {
				t.Fatalf("nodeA after restart = (%q, %v), want node-a-state", got, err)
			}
			got, err = clusterA2.Get(ctx, "plugin", "k")
			if err != nil || string(got) != "cluster-state" {
				t.Fatalf("clusterA after restart = (%q, %v), want cluster-state", got, err)
			}
			if err := closeA2(); err != nil {
				t.Fatalf("close A2: %v", err)
			}
			// 新节点 node-b：看不到 node-a 的 node 状态，但共享 cluster 状态。
			nodeB, clusterB, closeB, err := OpenPluginStateStores(ctx, cfg, "node-b")
			if err != nil {
				t.Fatalf("OpenPluginStateStores B: %v", err)
			}
			defer func() { _ = closeB() }()
			if _, err := nodeB.Get(ctx, "plugin", "k"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("node-b saw node-a state: (%q, %v)", got, err)
			}
			if err := nodeB.Put(ctx, "plugin", "k", []byte("node-b-state")); err != nil {
				t.Fatalf("nodeB Put: %v", err)
			}
			got, err = clusterB.Get(ctx, "plugin", "k")
			if err != nil || string(got) != "cluster-state" {
				t.Fatalf("node-b cluster state = (%q, %v), want shared cluster-state", got, err)
			}
		})
	}
}
