package app

import (
	"context"
	"encoding/hex"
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
//
// #700：node ID 必须满足 ValidateNodeID 的规范格式（或为内部保留的自动回退
// ID），前缀直接拼接原始 ID，不做任何有损清洗，因此两个不同的合法 node ID
// 永远不会映射到同一个 @node/... 前缀。空/非法 node ID 直接报错，不再静默
// 回退到 "node-1" 或做字符替换。
func PluginStateScopePrefix(scope plugin.Scope, nodeID string) (string, error) {
	switch scope {
	case plugin.ScopeNode:
		if err := validateScopeNodeID(nodeID); err != nil {
			return "", err
		}
		return NodeScopePrefix + nodeID, nil
	case plugin.ScopeCluster:
		return ClusterScopePrefix, nil
	default:
		return "", fmt.Errorf("app: scope %q has no plugin state prefix", scope)
	}
}

const (
	// NodeIDMaxLength 是显式配置 node.id 允许的最大字节数（#700）。
	NodeIDMaxLength = 128
	// nodeAutoIDPrefix 是省略 node.id 时自动派生 ID 的保留前缀。
	// 显式 node.id 必须以 ASCII 字母/数字开头，因此不能占用该保留前缀。
	nodeAutoIDPrefix = "_auto-"
)

// ValidateNodeID 校验显式配置的 node.id（#700）。
//
// 合法 node.id 必须为 1-128 字节 ASCII：只含字母、数字、'.', '_'、'-'，
// 以字母或数字开头和结尾，且不包含 ".."。合法 ID 的字面值直接作为
// @node/<node.id> 前缀，不折叠大小写、不裁剪、不做字符替换；因此任意两个
// 不同的合法 node.id 都映射到不同的状态 namespace。'/', '@', 空白、Unicode、
// 首尾标点、空串等容易在旧版有损清洗中碰撞的输入会被明确拒绝。
func ValidateNodeID(nodeID string) error {
	if nodeID == "" {
		return errors.New("node.id is required (set a stable canonical node.id; omit it only to use the reserved automatic fallback)")
	}
	if len(nodeID) > NodeIDMaxLength {
		return fmt.Errorf("node.id is too long (%d bytes; max %d)", len(nodeID), NodeIDMaxLength)
	}
	if strings.Contains(nodeID, "..") {
		return fmt.Errorf("node.id %q must not contain \"..\"", nodeID)
	}
	if !isASCIIAlnum(nodeID[0]) || !isASCIIAlnum(nodeID[len(nodeID)-1]) {
		return fmt.Errorf("node.id %q must start and end with an ASCII letter or digit", nodeID)
	}
	for i := 0; i < len(nodeID); i++ {
		c := nodeID[i]
		if isASCIIAlnum(c) || c == '.' || c == '_' || c == '-' {
			continue
		}
		return fmt.Errorf("node.id %q contains unsupported character %q (allowed: ASCII letters, digits, '.', '_' or '-')", nodeID, c)
	}
	return nil
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// derivedNodeID 把自动回退主机名无损编码为保留 ID（#700）。
//
// 前缀固定以 '_' 开头，显式 ValidateNodeID 永不接受，因此自动回退 ID 不可能
// 与用户配置的合法 node.id 碰撞；hex 编码对主机名是单射且确定性的，重启后
// 会得到同一 ID。空主机名同样得到确定性的保留 ID。
func derivedNodeID(hostname string) string {
	return nodeAutoIDPrefix + hex.EncodeToString([]byte(hostname))
}

func validateAutoNodeID(nodeID string) error {
	if !strings.HasPrefix(nodeID, nodeAutoIDPrefix) {
		return fmt.Errorf("node.id %q is not a canonical node.id", nodeID)
	}
	payload := strings.TrimPrefix(nodeID, nodeAutoIDPrefix)
	if len(payload)%2 != 0 {
		return fmt.Errorf("node.id %q has an invalid automatic fallback encoding", nodeID)
	}
	for i := 0; i < len(payload); i++ {
		c := payload[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return fmt.Errorf("node.id %q has an invalid automatic fallback encoding", nodeID)
	}
	return nil
}

// validateScopeNodeID 接受显式合法 ID 或内部自动回退 ID；二者不可能互相碰撞。
func validateScopeNodeID(nodeID string) error {
	err := ValidateNodeID(nodeID)
	if err == nil {
		return nil
	}
	if validateAutoNodeID(nodeID) == nil {
		return nil
	}
	return err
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

// OpenPluginStateStores 打开 node 与 cluster 作用域的插件状态存储（#629/#700）。
//
// 两者共享底层后端但使用互不重叠的 namespace 前缀（@node/<nodeID> 与
// @cluster），并复用 cfg.State 后端、凭据与可选状态加密；返回的 close 关闭
// 底层共享资源。nodeID 在打开任何存储之前校验，非法/空/碰撞风险 ID 不会
// 创建目录或打开状态后端。
func OpenPluginStateStores(ctx context.Context, cfg *Config, nodeID string) (nodeStore, clusterStore state.Store, closeFn func() error, err error) {
	if cfg == nil {
		return nil, nil, nil, errors.New("config: nil config")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nodePrefix, err := PluginStateScopePrefix(plugin.ScopeNode, nodeID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("app: %w", err)
	}
	clusterPrefix, err := PluginStateScopePrefix(plugin.ScopeCluster, nodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	base, closeFn, err := OpenPluginScopeStore(ctx, cfg, PluginScopeStoreSpec{})
	if err != nil {
		return nil, nil, nil, err
	}
	return state.Scoped(base, nodePrefix), state.Scoped(base, clusterPrefix), closeFn, nil
}
