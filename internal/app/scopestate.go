package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

// NodeStatePrefix 和 ClusterStatePrefix 是 node/cluster 插件状态的保留状态
// namespace 前缀（#629）。账号状态以 <tenant>/<platform>/<account>/ 开头，
// 因此与账号作用域天然隔离，也不会被账号级备份/恢复误处理。
const (
	NodeScopePrefix    = "@node/"
	ClusterScopePrefix = "@cluster"
)

// PluginStateScopePrefix 返回指定 scope 的状态 namespace 前缀。
//
// node scope 每个 node ID 独立（重启同节点恢复）；cluster scope 所有节点共享
// 同一前缀（leader failover 后新 leader 读取同一份状态与持久化调度作业）。
func PluginStateScopePrefix(scope plugin.Scope, nodeID string) (string, error) {
	switch scope {
	case plugin.ScopeNode:
		id := sanitizeScopeID(nodeID)
		if id == "" {
			id = "node-1"
		}
		return NodeScopePrefix + id, nil
	case plugin.ScopeCluster:
		return ClusterScopePrefix, nil
	default:
		return "", fmt.Errorf("app: scope %q has no plugin state prefix", scope)
	}
}

func sanitizeScopeID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_.")
	if out == "" {
		return ""
	}
	return out
}

// HasNonAccountPlugins 判断注册表中是否存在启用（未被 disabled）的 node/cluster
// 插件。
func HasNonAccountPlugins(registry *plugin.Registry, disabled map[string]bool) bool {
	if registry == nil {
		return false
	}
	for _, name := range registry.Names() {
		if disabled[name] {
			continue
		}
		m, ok := registry.Manifest(name)
		if !ok {
			continue
		}
		if m.Scope == plugin.ScopeNode || m.Scope == plugin.ScopeCluster {
			return true
		}
	}
	return false
}

// ValidatePluginScopeState 校验 node/cluster 插件状态配置（#629）。
//
// 存在启用的 node/cluster 插件时，memory 后端（进程内易失）与缺少 state.dir
// 的 file/sqlite 后端会在 --check/启动/doctor 被明确拒绝，避免静默丢失集群
// 状态或调度作业；没有任何 node/cluster 插件时保持既有配置兼容。
func ValidatePluginScopeState(cfg *Config, registry *plugin.Registry, disabled map[string]bool) error {
	if cfg == nil || !HasNonAccountPlugins(registry, disabled) {
		return nil
	}
	backend := strings.ToLower(strings.TrimSpace(cfg.State.Backend))
	if backend == "" {
		backend = "memory"
	}
	switch backend {
	case "memory":
		return errors.New("config: node/cluster scoped plugins require persistent state.backend (file|sqlite|redis), got memory")
	case "file", "sqlite":
		if strings.TrimSpace(cfg.State.Dir) == "" {
			return fmt.Errorf("config: node/cluster scoped plugins with state.backend=%s require state.dir so node/cluster state survives restart", backend)
		}
	case "redis":
		// 共享 Redis 后端天然跨节点共享 cluster 状态。
	default:
		return fmt.Errorf("config: unsupported state backend %q", backend)
	}
	return nil
}

// OpenPluginStateStores 打开 node 与 cluster 作用域的插件状态存储（#629）。
//
// 两者共享底层后端但使用互不重叠的 namespace 前缀（@node/<nodeID> 与
// @cluster），并复用 cfg.State 后端、凭据与可选状态加密；返回的 close 关闭
// 底层共享资源。
func OpenPluginStateStores(ctx context.Context, cfg *Config, nodeID string) (nodeStore, clusterStore state.Store, closeFn func() error, err error) {
	if cfg == nil {
		return nil, nil, nil, errors.New("config: nil config")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	closeFn = func() error { return nil }
	backend := strings.ToLower(strings.TrimSpace(cfg.State.Backend))
	if backend == "" {
		backend = "memory"
	}
	var base state.Store
	switch backend {
	case "memory":
		base = state.NewMemory()
	case "file":
		dir := strings.TrimSpace(cfg.State.Dir)
		if dir == "" {
			// 未配置 state.dir 且无 node/cluster 插件时保持既有启动兼容；校验
			// 函数会在真正使用 node/cluster 插件时拒绝该配置。
			base = state.NewMemory()
			break
		}
		s, openErr := filestore.Open(filestore.Config{
			Dir:        filepath.Join(dir, "plugin-scope"),
			MaxEntries: cfg.State.MaxEntries,
		})
		if openErr != nil {
			return nil, nil, nil, fmt.Errorf("node/cluster state: %w", openErr)
		}
		base = s
	case "sqlite":
		dir := strings.TrimSpace(cfg.State.Dir)
		if dir == "" {
			base = state.NewMemory()
			break
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, nil, nil, fmt.Errorf("node/cluster state dir: %w", err)
		}
		s, openErr := sqlitestore.Open(sqlitestore.Config{
			Path: filepath.Join(dir, "plugin-scope.db"),
		})
		if openErr != nil {
			return nil, nil, nil, fmt.Errorf("node/cluster state: %w", openErr)
		}
		base = s
		closeFn = s.Close
	case "redis":
		addr := strings.TrimSpace(cfg.State.Addr)
		if addr == "" {
			addr = cfg.HA.Spool.Addr
		}
		if addr == "" {
			addr = cfg.HA.Lease.Addr
		}
		if addr == "" {
			addr = cfg.HA.Outbox.Addr
		}
		username, password := cfg.RedisCredentials()
		s, openErr := redisstore.Open(ctx, redisstore.Config{
			Addr:     addr,
			Username: username,
			Password: password,
			Prefix:   "plugin-state:",
		})
		if openErr != nil {
			return nil, nil, nil, fmt.Errorf("node/cluster state: %w", openErr)
		}
		base = s
		closeFn = s.Close
	default:
		return nil, nil, nil, fmt.Errorf("unsupported state backend %q", backend)
	}
	if cfg.EncryptsState() {
		ring, keyErr := cfg.EncryptionKeyring()
		if keyErr != nil {
			_ = closeFn()
			return nil, nil, nil, keyErr
		}
		wrapped, wrapErr := encrypted.New(base, encrypted.Config{
			Scope:                "plugin-state",
			Keyring:              ring,
			AllowLegacyPlaintext: cfg.Secrets.Encryption.AllowsLegacyPlaintext(),
		})
		if wrapErr != nil {
			_ = closeFn()
			return nil, nil, nil, wrapErr
		}
		base = wrapped
	}
	nodePrefix, err := PluginStateScopePrefix(plugin.ScopeNode, nodeID)
	if err != nil {
		_ = closeFn()
		return nil, nil, nil, err
	}
	clusterPrefix, err := PluginStateScopePrefix(plugin.ScopeCluster, nodeID)
	if err != nil {
		_ = closeFn()
		return nil, nil, nil, err
	}
	return state.Scoped(base, nodePrefix), state.Scoped(base, clusterPrefix), closeFn, nil
}
