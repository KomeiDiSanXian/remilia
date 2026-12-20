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

// 插件作用域（node/cluster）状态存储的位置与加密作用域（#677）。
const (
	// PluginScopeFileDirName 是 file 后端在 state.dir 下的目录名：
	// <state.dir>/plugin-scope。
	PluginScopeFileDirName = "plugin-scope"
	// PluginScopeSQLiteFileName 是 sqlite 后端在 state.dir 下的数据库文件名：
	// <state.dir>/plugin-scope.db。
	PluginScopeSQLiteFileName = "plugin-scope.db"
	// PluginScopeRedisPrefix 是 Redis 后端保存 node/cluster 插件状态的 key 前缀。
	PluginScopeRedisPrefix = "plugin-state:"
	// PluginScopeEncryptionScope 是 state/encrypted 包装插件作用域存储时绑定的 scope。
	PluginScopeEncryptionScope = "plugin-state"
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

// PluginScopeStoreSpec 定位插件作用域（node/cluster）基础状态存储（#677）。
//
// Backend 为空时使用 cfg.State.Backend；RootDir 对应 state.dir（CLI 迁移可用
// --from-dir/--to-dir 覆盖）；Path 非空时直接指定 file 目录或 sqlite 文件。
// Redis 的 Addr/Username/Password/Prefix 为空时沿用 cfg 的共享地址/凭据与
// PluginScopeRedisPrefix。
type PluginScopeStoreSpec struct {
	Backend  string
	RootDir  string
	Path     string
	Addr     string
	Username string
	Password string
	Prefix   string
}

func normalizePluginScopeBackend(cfg *Config, spec PluginScopeStoreSpec) string {
	backend := strings.ToLower(strings.TrimSpace(spec.Backend))
	if backend == "" && cfg != nil {
		backend = strings.ToLower(strings.TrimSpace(cfg.State.Backend))
	}
	if backend == "" {
		backend = "memory"
	}
	return backend
}

// PluginScopeArtifactPath 返回 file/sqlite 插件作用域存储的精确路径；未配置根目录
// 时返回空串（与 OpenPluginStateStores 的 memory 兼容行为一致）。
func PluginScopeArtifactPath(cfg *Config, spec PluginScopeStoreSpec) string {
	backend := normalizePluginScopeBackend(cfg, spec)
	switch backend {
	case "file", "sqlite":
	default:
		return ""
	}
	if path := strings.TrimSpace(spec.Path); path != "" {
		return path
	}
	root := strings.TrimSpace(spec.RootDir)
	if root == "" && cfg != nil {
		root = strings.TrimSpace(cfg.State.Dir)
	}
	if root == "" {
		return ""
	}
	if backend == "file" {
		return filepath.Join(root, PluginScopeFileDirName)
	}
	return filepath.Join(root, PluginScopeSQLiteFileName)
}

// PluginScopeRootDir 返回用于定位 file/sqlite 工件与 leftover 探测的根目录。
func PluginScopeRootDir(cfg *Config, spec PluginScopeStoreSpec) string {
	if root := strings.TrimSpace(spec.RootDir); root != "" {
		return root
	}
	if cfg != nil {
		return strings.TrimSpace(cfg.State.Dir)
	}
	return ""
}

// PluginScopeRedisPrefixOrDefault 返回 Redis 插件作用域前缀。
func PluginScopeRedisPrefixOrDefault(spec PluginScopeStoreSpec) string {
	if prefix := strings.TrimSpace(spec.Prefix); prefix != "" {
		return prefix
	}
	return PluginScopeRedisPrefix
}

func pluginScopeRedisAddr(cfg *Config, spec PluginScopeStoreSpec) string {
	if addr := strings.TrimSpace(spec.Addr); addr != "" {
		return addr
	}
	if cfg == nil {
		return ""
	}
	addr := strings.TrimSpace(cfg.State.Addr)
	if addr == "" {
		addr = strings.TrimSpace(cfg.HA.Spool.Addr)
	}
	if addr == "" {
		addr = strings.TrimSpace(cfg.HA.Lease.Addr)
	}
	if addr == "" {
		addr = strings.TrimSpace(cfg.HA.Outbox.Addr)
	}
	return addr
}

// OpenPluginScopeRawStore 打开插件作用域基础存储（不含 state/encrypted 包装）。
func OpenPluginScopeRawStore(ctx context.Context, cfg *Config, spec PluginScopeStoreSpec) (state.Store, func() error, error) {
	if cfg == nil {
		return nil, nil, errors.New("config: nil config")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	closeFn := func() error { return nil }
	backend := normalizePluginScopeBackend(cfg, spec)
	switch backend {
	case "memory":
		return state.NewMemory(), closeFn, nil
	case "file":
		path := PluginScopeArtifactPath(cfg, spec)
		if path == "" {
			return state.NewMemory(), closeFn, nil
		}
		s, err := filestore.Open(filestore.Config{Dir: path, MaxEntries: cfg.State.MaxEntries})
		if err != nil {
			return nil, nil, fmt.Errorf("node/cluster state: %w", err)
		}
		return s, closeFn, nil
	case "sqlite":
		path := PluginScopeArtifactPath(cfg, spec)
		if path == "" {
			return state.NewMemory(), closeFn, nil
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, nil, fmt.Errorf("node/cluster state dir: %w", err)
		}
		s, err := sqlitestore.Open(sqlitestore.Config{Path: path})
		if err != nil {
			return nil, nil, fmt.Errorf("node/cluster state: %w", err)
		}
		return s, s.Close, nil
	case "redis":
		username, password := cfg.RedisCredentials()
		if spec.Username != "" || spec.Password != "" {
			username, password = spec.Username, spec.Password
		}
		s, err := redisstore.Open(ctx, redisstore.Config{
			Addr:     pluginScopeRedisAddr(cfg, spec),
			Username: username,
			Password: password,
			Prefix:   PluginScopeRedisPrefixOrDefault(spec),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("node/cluster state: %w", err)
		}
		return s, s.Close, nil
	default:
		return nil, nil, fmt.Errorf("unsupported state backend %q", backend)
	}
}

// WrapPluginScopeEncryption 在配置启用 state 加密时包装插件作用域存储，
// scope 固定为 PluginScopeEncryptionScope（"plugin-state"）。
func WrapPluginScopeEncryption(cfg *Config, base state.Store) (state.Store, error) {
	if cfg == nil || !cfg.EncryptsState() {
		return base, nil
	}
	if _, ok := base.(*encrypted.Store); ok {
		return base, nil
	}
	ring, err := cfg.EncryptionKeyring()
	if err != nil {
		return nil, err
	}
	wrapped, err := encrypted.New(base, encrypted.Config{
		Scope:                PluginScopeEncryptionScope,
		Keyring:              ring,
		AllowLegacyPlaintext: cfg.Secrets.Encryption.AllowsLegacyPlaintext(),
	})
	if err != nil {
		return nil, err
	}
	return wrapped, nil
}

// OpenPluginScopeStore 打开插件作用域基础存储，并按 cfg.EncryptsState() 应用
// state/encrypted（Scope "plugin-state"）。返回的是未加 @node/@cluster 前缀的
// 基础存储，供迁移/重加密/备份/检查使用；运行时 Host 使用 OpenPluginStateStores。
func OpenPluginScopeStore(ctx context.Context, cfg *Config, spec PluginScopeStoreSpec) (state.Store, func() error, error) {
	base, closeFn, err := OpenPluginScopeRawStore(ctx, cfg, spec)
	if err != nil {
		return nil, nil, err
	}
	wrapped, err := WrapPluginScopeEncryption(cfg, base)
	if err != nil {
		_ = closeFn()
		return nil, nil, err
	}
	return wrapped, closeFn, nil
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
	base, closeFn, err := OpenPluginScopeStore(ctx, cfg, PluginScopeStoreSpec{})
	if err != nil {
		return nil, nil, nil, err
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
