package app

// 回归 #700：node.id 严格规范校验与无损 node 作用域前缀，防止不同节点
// 共享 @node/... 状态；覆盖碰撞示例、边界/非法 ID、自动回退与多后端隔离。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func parseNodeIDConfig(t *testing.T, nodeBlock string) (*Config, error) {
	t.Helper()
	body := "version: 1\n" + nodeBlock + `accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	return ParseConfig([]byte(body))
}

// TestPluginStateScopePrefixRejectsCollisionProneNodeIDs700 验证 #700 的
// 原始碰撞示例全部被明确拒绝或映射为互不相同的前缀；安全 ID 的既有布局
// 保持逐字不变。
func TestPluginStateScopePrefixRejectsCollisionProneNodeIDs700(t *testing.T) {
	safeIDs := []string{
		"node-a",
		"node-1",
		"node_a",
		"node.v1",
		"Node-A",
		"123e4567-e89b-12d3-a456-426614174000",
	}
	seenPrefix := make(map[string]string, len(safeIDs))
	for _, id := range safeIDs {
		if err := ValidateNodeID(id); err != nil {
			t.Fatalf("ValidateNodeID(%q) = %v, want nil", id, err)
		}
		got, err := PluginStateScopePrefix(plugin.ScopeNode, id)
		if err != nil {
			t.Fatalf("PluginStateScopePrefix(node, %q) error: %v", id, err)
		}
		want := NodeScopePrefix + id
		if got != want {
			t.Fatalf("PluginStateScopePrefix(node, %q) = %q, want unchanged literal %q", id, got, want)
		}
		if prev, dup := seenPrefix[got]; dup {
			t.Fatalf("distinct safe IDs %q and %q mapped to same prefix %q", prev, id, got)
		}
		seenPrefix[got] = id
	}

	invalidIDs := []string{
		"",
		" ",
		"   ",
		" node-a",
		"node-a ",
		"node a",
		"node\ta",
		"node\na",
		"node/a",
		"node\\a",
		"node:a",
		"/",
		"///",
		"@@@",
		"@node/x",
		"_node_x",
		"a.",
		".a",
		"node_a_",
		"_node_a",
		"-node",
		"node-",
		"node..a",
		"..",
		"节点",
		"node-é",
		"node\x00a",
		strings.Repeat("a", NodeIDMaxLength+1),
	}
	for _, id := range invalidIDs {
		err := ValidateNodeID(id)
		if err == nil || !strings.Contains(err.Error(), "node.id") {
			t.Fatalf("ValidateNodeID(%.40q) = %v, want actionable node.id error", id, err)
		}
		got, err := PluginStateScopePrefix(plugin.ScopeNode, id)
		if err == nil || got != "" || !strings.Contains(err.Error(), "node.id") {
			t.Fatalf("PluginStateScopePrefix(node, %.40q) = (%q, %v), want rejection", id, got, err)
		}
	}

	// #700 报告的四组碰撞：碰撞输入必须被拒绝，合法一侧保持原前缀，绝不共享。
	collisions := []struct {
		invalid string
		valid   string
	}{
		{"node/a", "node_a"},
		{"a.", "a"},
		{"@node/x", "node_x"},
		{"_node_x", "node_x"},
		{"///", "node-1"},
		{"", "node-1"},
		{"   ", "node-1"},
	}
	for _, tc := range collisions {
		if _, err := PluginStateScopePrefix(plugin.ScopeNode, tc.invalid); err == nil {
			t.Fatalf("collision-prone node id %q was accepted", tc.invalid)
		}
		got, err := PluginStateScopePrefix(plugin.ScopeNode, tc.valid)
		if err != nil {
			t.Fatalf("valid node id %q rejected: %v", tc.valid, err)
		}
		if got != NodeScopePrefix+tc.valid {
			t.Fatalf("valid node id %q prefix = %q, want %q", tc.valid, got, NodeScopePrefix+tc.valid)
		}
	}

	if got, err := PluginStateScopePrefix(plugin.ScopeCluster, ""); err != nil || got != ClusterScopePrefix {
		t.Fatalf("cluster prefix = (%q, %v), want unchanged %q", got, err, ClusterScopePrefix)
	}
}

// TestDerivedNodeIDFallbackIsDeterministicAndNonColliding700 验证空/主机名
// 自动回退使用保留命名空间，确定且不会与显式 node.id（包括 node-1）碰撞；
// 显式空值与显式保留 ID 在配置校验阶段被拒绝。
func TestDerivedNodeIDFallbackIsDeterministicAndNonColliding700(t *testing.T) {
	first := derivedNodeID("host-a")
	repeated := derivedNodeID("host-a")
	if first != repeated || first != derivedNodeID("host-a") {
		t.Fatalf("derived node id not deterministic: %q vs %q", first, repeated)
	}
	uniqueIDs := []string{
		first,
		derivedNodeID("host/a"),
		derivedNodeID("host-a."),
		derivedNodeID(""),
		derivedNodeID("node-1"),
	}
	seen := make(map[string]string, len(uniqueIDs))
	for i, id := range uniqueIDs {
		if !strings.HasPrefix(id, nodeAutoIDPrefix) {
			t.Fatalf("derived node id %q lacks reserved prefix %q", id, nodeAutoIDPrefix)
		}
		if err := ValidateNodeID(id); err == nil {
			t.Fatalf("derived reserved node id %q accepted as explicit configured id", id)
		}
		if err := validateAutoNodeID(id); err != nil {
			t.Fatalf("derived node id %q failed reserved validation: %v", id, err)
		}
		prefix, err := PluginStateScopePrefix(plugin.ScopeNode, id)
		if err != nil || prefix != NodeScopePrefix+id {
			t.Fatalf("derived prefix for %q = (%q, %v)", id, prefix, err)
		}
		if prev, dup := seen[prefix]; dup {
			t.Fatalf("derived node ids %q and %q (index %d) collided at %q", prev, id, i, prefix)
		}
		seen[prefix] = id
		if prefix == NodeScopePrefix+"node-1" {
			t.Fatalf("derived fallback collided with explicit node-1 prefix")
		}
	}

	// 省略 node.id 的配置使用确定性保留回退 ID；重复解析得到同一前缀。
	cfg, err := parseNodeIDConfig(t, "")
	if err != nil {
		t.Fatalf("ParseConfig without node.id: %v", err)
	}
	if !strings.HasPrefix(cfg.Node.ID, nodeAutoIDPrefix) {
		t.Fatalf("omitted node.id fallback = %q, want reserved %q prefix", cfg.Node.ID, nodeAutoIDPrefix)
	}
	prefix, err := PluginStateScopePrefix(plugin.ScopeNode, cfg.Node.ID)
	if err != nil {
		t.Fatalf("fallback prefix error: %v", err)
	}
	if prefix == NodeScopePrefix+"node-1" || !strings.HasPrefix(prefix, NodeScopePrefix+nodeAutoIDPrefix) {
		t.Fatalf("fallback prefix = %q, want reserved non-node-1 prefix", prefix)
	}
	cfgAgain, err := parseNodeIDConfig(t, "")
	if err != nil || cfgAgain.Node.ID != cfg.Node.ID {
		t.Fatalf("repeated ParseConfig fallback = %q (err=%v), want %q", cfgAgain.Node.ID, err, cfg.Node.ID)
	}

	// 显式配置保留自动 ID 或空值必须被拒绝，而不是与自动回退共享命名空间。
	explicitReserved := fmt.Sprintf("node:\n  id: %q\n", cfg.Node.ID)
	if _, err := parseNodeIDConfig(t, explicitReserved); err == nil || !strings.Contains(err.Error(), "node.id") {
		t.Fatalf("explicit reserved auto id accepted or wrong error: %v", err)
	}
	for _, block := range []string{
		"node: {id: \"\"}\n",
		"node:\n  id: \"\"\n",
		"node:\n  id: null\n",
		"node:\n  id: \"   \"\n",
	} {
		if _, err := parseNodeIDConfig(t, block); err == nil || !strings.Contains(err.Error(), "node.id") {
			t.Fatalf("explicit empty/whitespace node.id block %q error = %v, want node.id rejection", block, err)
		}
	}
}

// TestConfigValidateNodeIDSafeAndInvalidMatrix700 覆盖配置解析/validate 的
// node.id 规范：合法 ID 保留字面无损布局，全部碰撞/边界/非法输入在打开任何
// 状态之前失败并给出可操作字段错误。
func TestConfigValidateNodeIDSafeAndInvalidMatrix700(t *testing.T) {
	for _, tc := range []struct {
		id     string
		prefix string
	}{
		{"node-a", "@node/node-a"},
		{"node-1", "@node/node-1"},
		{"node_a", "@node/node_a"},
		{"node.v1", "@node/node.v1"},
		{"Node-A", "@node/Node-A"},
		{"550e8400-e29b-41d4-a716-446655440000", "@node/550e8400-e29b-41d4-a716-446655440000"},
	} {
		cfg, err := parseNodeIDConfig(t, fmt.Sprintf("node:\n  id: %q\n", tc.id))
		if err != nil {
			t.Fatalf("ParseConfig node.id %q rejected: %v", tc.id, err)
		}
		if cfg.Node.ID != tc.id {
			t.Fatalf("cfg.Node.ID = %q, want exact %q (no trimming/folding)", cfg.Node.ID, tc.id)
		}
		got, err := PluginStateScopePrefix(plugin.ScopeNode, cfg.Node.ID)
		if err != nil || got != tc.prefix {
			t.Fatalf("prefix(%q) = (%q, %v), want %q", tc.id, got, err, tc.prefix)
		}
	}

	invalid := []string{
		"", " ", " node-a", "node-a ", "node a",
		"node/a", "node\\a", "node:a", "///", "@node/x", "_node_x",
		"a.", ".a", "node_a_", "node-", "node..a", "节点", "node-é",
		"node\x00a", strings.Repeat("b", NodeIDMaxLength+1),
	}
	for _, id := range invalid {
		_, err := parseNodeIDConfig(t, fmt.Sprintf("node:\n  id: %q\n", id))
		if err == nil {
			t.Fatalf("ParseConfig accepted invalid node.id %.60q", id)
		}
		if !strings.Contains(err.Error(), "node.id") || !strings.Contains(err.Error(), "config:") {
			t.Fatalf("ParseConfig invalid node.id %.60q error = %v, want config: node.id actionable error", id, err)
		}
	}
}

// TestOpenPluginStateStoresIsolatesNodesAndSchedulers700 验证两个不同的合法
// node ID 在 memory/file/sqlite 上打开后插件状态与持久化 scheduler 记录互不
// 串读/覆盖，重启后各自恢复；非法碰撞 ID 在打开状态前被拒绝。
func TestOpenPluginStateStoresIsolatesNodesAndSchedulers700(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	for _, backend := range []string{"memory", "file", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			if backend == "memory" {
				stateDir = ""
			}
			cfg := scopeTestConfig(backend, stateDir)

			// 非法/碰撞风险 ID 必须在打开任何后端/创建目录之前失败。
			invalidCfg := scopeTestConfig(backend, filepath.Join(root, "invalid-state"))
			if backend == "memory" {
				invalidCfg.State.Dir = ""
			}
			nodeStore, clusterStore, closeFn, err := OpenPluginStateStores(ctx, invalidCfg, "node/a")
			if err == nil || !strings.Contains(err.Error(), "node.id") {
				if closeFn != nil {
					_ = closeFn()
				}
				t.Fatalf("OpenPluginStateStores(node/a) = (nodeStore=%t clusterStore=%t closeFn=%t err=%v), want node.id error",
					nodeStore != nil, clusterStore != nil, closeFn != nil, err)
			}
			if backend != "memory" {
				if _, statErr := os.Stat(invalidCfg.State.Dir); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("invalid node id opened/created state dir %s: stat err=%v", invalidCfg.State.Dir, statErr)
				}
			}

			// node-a 写入插件状态与持久化 scheduler 作业。
			nodeA, clusterA, closeA, err := OpenPluginStateStores(ctx, cfg, "node-a")
			if err != nil {
				t.Fatalf("OpenPluginStateStores node-a: %v", err)
			}
			if err := nodeA.Put(ctx, "plugin", "k", []byte("secret-from-node-a")); err != nil {
				_ = closeA()
				t.Fatalf("node-a plugin Put: %v", err)
			}
			if err := clusterA.Put(ctx, "plugin", "shared", []byte("cluster-shared")); err != nil {
				_ = closeA()
				t.Fatalf("cluster Put: %v", err)
			}
			schedA := scheduler.New(
				scheduler.WithClock(func() time.Time { return fixedNow }),
				scheduler.WithState(nodeA),
				scheduler.WithNamespace("scheduler"),
			)
			if err := schedA.Every("job-a", time.Hour, func(context.Context) error { return nil }); err != nil {
				_ = closeA()
				t.Fatalf("schedule job-a: %v", err)
			}
			if st, ok := schedA.Status("job-a"); !ok || st.Name != "job-a" {
				_ = closeA()
				t.Fatalf("job-a status before close = (%+v, %v)", st, ok)
			}
			if err := closeA(); err != nil {
				t.Fatalf("close node-a: %v", err)
			}

			// node_b 使用不同合法 ID：读不到 node-a 的插件或 scheduler 记录。
			nodeB, clusterB, closeB, err := OpenPluginStateStores(ctx, cfg, "node_b")
			if err != nil {
				t.Fatalf("OpenPluginStateStores node_b: %v", err)
			}
			if got, err := nodeB.Get(ctx, "plugin", "k"); !errors.Is(err, state.ErrNotFound) {
				_ = closeB()
				t.Fatalf("node_b cross-read node-a plugin value = (%q, %v), want ErrNotFound", got, err)
			}
			if backend == "memory" {
				if got, err := clusterB.Get(ctx, "plugin", "shared"); !errors.Is(err, state.ErrNotFound) {
					_ = closeB()
					t.Fatalf("fresh memory cluster store saw stale value = (%q, %v), want ErrNotFound", got, err)
				}
			} else if got, err := clusterB.Get(ctx, "plugin", "shared"); err != nil || string(got) != "cluster-shared" {
				_ = closeB()
				t.Fatalf("node_b cluster shared state = (%q, %v), want cluster-shared", got, err)
			}
			schedB := scheduler.New(
				scheduler.WithClock(func() time.Time { return fixedNow }),
				scheduler.WithState(nodeB),
				scheduler.WithNamespace("scheduler"),
			)
			if st, ok := schedB.Status("job-a"); ok {
				_ = closeB()
				t.Fatalf("node_b cross-read node-a scheduler job: %+v", st)
			}
			if err := nodeB.Put(ctx, "plugin", "k", []byte("secret-from-node-b")); err != nil {
				_ = closeB()
				t.Fatalf("node_b plugin Put: %v", err)
			}
			if err := schedB.Every("job-b", time.Hour, func(context.Context) error { return nil }); err != nil {
				_ = closeB()
				t.Fatalf("schedule job-b: %v", err)
			}
			if err := closeB(); err != nil {
				t.Fatalf("close node_b: %v", err)
			}

			if backend == "memory" {
				// memory 后端每次 Open 独立；再开 node-a 不会串读 node_b。
				reopenedA, _, closeReopenedA, err := OpenPluginStateStores(ctx, cfg, "node-a")
				if err != nil {
					t.Fatalf("reopen memory node-a: %v", err)
				}
				defer func() { _ = closeReopenedA() }()
				if got, err := reopenedA.Get(ctx, "plugin", "k"); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("fresh memory node-a saw stale value = (%q, %v), want ErrNotFound", got, err)
				}
				return
			}

			// 持久后端重启恢复：node-a 仍读自己的值/作业，绝不能读到 node_b 的；
			// 反向亦然。
			reopenedA, _, closeReopenedA, err := OpenPluginStateStores(ctx, cfg, "node-a")
			if err != nil {
				t.Fatalf("reopen node-a: %v", err)
			}
			got, err := reopenedA.Get(ctx, "plugin", "k")
			if err != nil || string(got) != "secret-from-node-a" {
				_ = closeReopenedA()
				t.Fatalf("reopened node-a value = (%q, %v), want secret-from-node-a", got, err)
			}
			schedA2 := scheduler.New(
				scheduler.WithClock(func() time.Time { return fixedNow }),
				scheduler.WithState(reopenedA),
				scheduler.WithNamespace("scheduler"),
			)
			if st, ok := schedA2.Status("job-a"); !ok || st.Name != "job-a" {
				_ = closeReopenedA()
				t.Fatalf("reopened node-a job-a = (%+v, %v), want present", st, ok)
			}
			if st, ok := schedA2.Status("job-b"); ok {
				_ = closeReopenedA()
				t.Fatalf("reopened node-a cross-read node_b job-b: %+v", st)
			}
			if err := closeReopenedA(); err != nil {
				t.Fatalf("close reopened node-a: %v", err)
			}

			reopenedB, _, closeReopenedB, err := OpenPluginStateStores(ctx, cfg, "node_b")
			if err != nil {
				t.Fatalf("reopen node_b: %v", err)
			}
			got, err = reopenedB.Get(ctx, "plugin", "k")
			if err != nil || string(got) != "secret-from-node-b" {
				_ = closeReopenedB()
				t.Fatalf("reopened node_b value = (%q, %v), want secret-from-node-b", got, err)
			}
			schedB2 := scheduler.New(
				scheduler.WithClock(func() time.Time { return fixedNow }),
				scheduler.WithState(reopenedB),
				scheduler.WithNamespace("scheduler"),
			)
			if st, ok := schedB2.Status("job-b"); !ok || st.Name != "job-b" {
				_ = closeReopenedB()
				t.Fatalf("reopened node_b job-b = (%+v, %v), want present", st, ok)
			}
			if st, ok := schedB2.Status("job-a"); ok {
				_ = closeReopenedB()
				t.Fatalf("reopened node_b cross-read node_a job-a: %+v", st)
			}
			if err := closeReopenedB(); err != nil {
				t.Fatalf("close reopened node_b: %v", err)
			}

			// 底层 namespace 逐字使用两个真实合法 ID，不存在的旧清洗前缀不得出现。
			raw, closeRaw, err := OpenPluginScopeStore(ctx, cfg, PluginScopeStoreSpec{})
			if err != nil {
				t.Fatalf("OpenPluginScopeStore: %v", err)
			}
			defer func() { _ = closeRaw() }()
			exp, ok := raw.(state.Exporter)
			if !ok {
				t.Fatalf("raw store %T does not implement state.Exporter", raw)
			}
			namespaces, err := exp.ListNamespaces(ctx)
			if err != nil {
				t.Fatalf("ListNamespaces: %v", err)
			}
			joined := strings.Join(namespaces, "\n")
			for _, want := range []string{
				"@node/node-a/plugin",
				"@node/node-a/scheduler",
				"@node/node_b/plugin",
				"@node/node_b/scheduler",
			} {
				if !strings.Contains(joined, want) {
					t.Fatalf("stored namespaces missing %q: %v", want, namespaces)
				}
			}
			for _, ns := range namespaces {
				if strings.Contains(ns, "@node/node_a/") {
					t.Fatalf("unexpected sanitized legacy namespace %q in stored namespaces %v", ns, namespaces)
				}
			}
		})
	}
}

// TestPluginStateStoresRedisIsolationEnvGated700 是 #700 的 Redis 环境门控
// 组件测试：本地未设置 REDIS_URL 时显式 skip，不记为通过；CI service 设置
// REDIS_URL 后验证两个不同合法 node ID 的插件/scheduler 记录隔离与重启恢复。
func TestPluginStateStoresRedisIsolationEnvGated700(t *testing.T) {
	rawURL := os.Getenv("REDIS_URL")
	if rawURL == "" {
		t.Skip("REDIS_URL not set; skipping Redis node plugin-scope isolation test (env-gated)")
	}
	opt, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatalf("parse REDIS_URL: %v", err)
	}
	client := redis.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = client.Ping(pingCtx).Err()
	pingCancel()
	if err != nil {
		t.Fatalf("Ping REDIS_URL: %v", err)
	}

	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	suffix := hex.EncodeToString(nonce[:])
	nodeA := "n700-a-" + suffix
	nodeB := "n700-b-" + suffix
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := client.Keys(cleanupCtx, "plugin-state:*"+suffix+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
	})

	cfg := scopeTestConfig("redis", "")
	cfg.State.Addr = opt.Addr
	cfg.HA.Spool.Username = opt.Username
	cfg.HA.Spool.Password = opt.Password
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)

	openA, _, closeA, err := OpenPluginStateStores(ctx, cfg, nodeA)
	if err != nil {
		t.Fatalf("OpenPluginStateStores A: %v", err)
	}
	if err := openA.Put(ctx, "plugin", "k-"+suffix, []byte("redis-secret-a")); err != nil {
		_ = closeA()
		t.Fatalf("Redis node A Put: %v", err)
	}
	schedA := scheduler.New(
		scheduler.WithClock(func() time.Time { return fixedNow }),
		scheduler.WithState(openA),
		scheduler.WithNamespace("scheduler"),
	)
	if err := schedA.Every("job-a-"+suffix, time.Hour, func(context.Context) error { return nil }); err != nil {
		_ = closeA()
		t.Fatalf("Redis schedule job-a: %v", err)
	}
	if err := closeA(); err != nil {
		t.Fatalf("close Redis node A: %v", err)
	}

	openB, _, closeB, err := OpenPluginStateStores(ctx, cfg, nodeB)
	if err != nil {
		t.Fatalf("OpenPluginStateStores B: %v", err)
	}
	if got, err := openB.Get(ctx, "plugin", "k-"+suffix); !errors.Is(err, state.ErrNotFound) {
		_ = closeB()
		t.Fatalf("Redis node B cross-read node A plugin value = (%q, %v), want ErrNotFound", got, err)
	}
	schedB := scheduler.New(
		scheduler.WithClock(func() time.Time { return fixedNow }),
		scheduler.WithState(openB),
		scheduler.WithNamespace("scheduler"),
	)
	if st, ok := schedB.Status("job-a-" + suffix); ok {
		_ = closeB()
		t.Fatalf("Redis node B cross-read node A scheduler job: %+v", st)
	}
	if err := openB.Put(ctx, "plugin", "k-"+suffix, []byte("redis-secret-b")); err != nil {
		_ = closeB()
		t.Fatalf("Redis node B Put: %v", err)
	}
	if err := schedB.Every("job-b-"+suffix, time.Hour, func(context.Context) error { return nil }); err != nil {
		_ = closeB()
		t.Fatalf("Redis schedule job-b: %v", err)
	}
	if err := closeB(); err != nil {
		t.Fatalf("close Redis node B: %v", err)
	}

	reopenA, _, closeReopenA, err := OpenPluginStateStores(ctx, cfg, nodeA)
	if err != nil {
		t.Fatalf("reopen Redis node A: %v", err)
	}
	got, err := reopenA.Get(ctx, "plugin", "k-"+suffix)
	if err != nil || string(got) != "redis-secret-a" {
		_ = closeReopenA()
		t.Fatalf("reopened Redis node A value = (%q, %v), want redis-secret-a", got, err)
	}
	schedA2 := scheduler.New(
		scheduler.WithClock(func() time.Time { return fixedNow }),
		scheduler.WithState(reopenA),
		scheduler.WithNamespace("scheduler"),
	)
	if st, ok := schedA2.Status("job-a-" + suffix); !ok || st.Name != "job-a-"+suffix {
		_ = closeReopenA()
		t.Fatalf("reopened Redis node A job-a = (%+v, %v), want present", st, ok)
	}
	if st, ok := schedA2.Status("job-b-" + suffix); ok {
		_ = closeReopenA()
		t.Fatalf("reopened Redis node A cross-read node B job-b: %+v", st)
	}
	if err := closeReopenA(); err != nil {
		t.Fatalf("close reopened Redis node A: %v", err)
	}

	reopenB, _, closeReopenB, err := OpenPluginStateStores(ctx, cfg, nodeB)
	if err != nil {
		t.Fatalf("reopen Redis node B: %v", err)
	}
	got, err = reopenB.Get(ctx, "plugin", "k-"+suffix)
	if err != nil || string(got) != "redis-secret-b" {
		_ = closeReopenB()
		t.Fatalf("reopened Redis node B value = (%q, %v), want redis-secret-b", got, err)
	}
	schedB2 := scheduler.New(
		scheduler.WithClock(func() time.Time { return fixedNow }),
		scheduler.WithState(reopenB),
		scheduler.WithNamespace("scheduler"),
	)
	if st, ok := schedB2.Status("job-b-" + suffix); !ok || st.Name != "job-b-"+suffix {
		_ = closeReopenB()
		t.Fatalf("reopened Redis node B job-b = (%+v, %v), want present", st, ok)
	}
	if st, ok := schedB2.Status("job-a-" + suffix); ok {
		_ = closeReopenB()
		t.Fatalf("reopened Redis node B cross-read node A job-a: %+v", st)
	}
	if err := closeReopenB(); err != nil {
		t.Fatalf("close reopened Redis node B: %v", err)
	}
}
