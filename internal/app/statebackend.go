package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

// StateBackendSpec 覆盖账号状态后端选择与位置（供备份/恢复/迁移 CLI 使用，#428）。
//
// 字段为空时回退到 Config 的默认行为；Dir 是 file 的精确账号状态目录或
// sqlite 的精确数据库文件路径。
type StateBackendSpec struct {
	Backend  string
	Dir      string
	Addr     string
	Username string
	Password string
	Prefix   string
}

// WrapStateEncryption 按配置与账号作用域为任意 state.Store 套上信封加密包装。
//
// 生产运行时、备份/迁移和离线回放（#535）共用同一包装逻辑：启用
// secrets.encryption 且 encrypt_state 生效时返回 *encrypted.Store；已经包装过的
// store 原样返回，避免重复加密导致插件读到密文或二次封装。keyring 不可用时返回
// 明确错误，绝不降级为明文读取。
func WrapStateEncryption(cfg *Config, ac AccountConfig, store state.Store) (state.Store, error) {
	if cfg == nil || !cfg.EncryptsState() {
		return store, nil
	}
	if _, ok := store.(*encrypted.Store); ok {
		return store, nil
	}
	ring, err := cfg.EncryptionKeyring()
	if err != nil {
		return nil, err
	}
	wrapped, err := encrypted.New(store, encrypted.Config{
		Scope:                ac.AccountRef().Key(),
		Keyring:              ring,
		AllowLegacyPlaintext: cfg.Secrets.Encryption.AllowsLegacyPlaintext(),
	})
	if err != nil {
		return nil, err
	}
	return wrapped, nil
}

// OpenStateStore 按 spec 打开账号状态存储，并应用与 BuildState 相同的信封加密包装。
func OpenStateStore(ctx context.Context, cfg *Config, ac AccountConfig, spec StateBackendSpec) (state.Store, func() error, error) {
	if cfg == nil {
		return nil, nil, fmt.Errorf("config: nil config")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	backend := strings.ToLower(strings.TrimSpace(spec.Backend))
	if backend == "" {
		backend = strings.ToLower(strings.TrimSpace(cfg.State.Backend))
	}
	if backend == "" {
		backend = "memory"
	}
	var (
		store  state.Store
		closer = func() error { return nil }
	)
	switch backend {
	case "memory":
		store = state.NewMemory()
	case "file":
		dir := strings.TrimSpace(spec.Dir)
		if dir == "" {
			dir = ac.StateDir
		}
		s, err := filestore.Open(filestore.Config{Dir: dir, MaxEntries: cfg.State.MaxEntries})
		if err != nil {
			return nil, nil, err
		}
		store = s
	case "sqlite":
		path := strings.TrimSpace(spec.Dir)
		if path == "" {
			if cfg.State.Dir != "" {
				path = filepath.Join(cfg.State.Dir, ac.Tenant, ac.Platform, ac.Account, "state.db")
			} else {
				path = filepath.Join(ac.StateDir, "state.db")
			}
		}
		s, err := sqlitestore.Open(sqlitestore.Config{Path: path})
		if err != nil {
			return nil, nil, err
		}
		store = s
		closer = s.Close
	case "redis":
		addr := strings.TrimSpace(spec.Addr)
		if addr == "" {
			addr = cfg.State.Addr
		}
		if addr == "" {
			addr = cfg.HA.Spool.Addr
		}
		if addr == "" {
			addr = cfg.HA.Lease.Addr
		}
		if addr == "" {
			addr = cfg.HA.Outbox.Addr
		}
		// #536：默认与 spool/outbox/dedup/sent/identity 共用同一份 Redis 凭据；
		// spec 显式凭据（备份/迁移 CLI）仍优先。
		username, password := cfg.RedisCredentials()
		if spec.Username != "" || spec.Password != "" {
			username, password = spec.Username, spec.Password
		}
		prefix := strings.TrimSpace(spec.Prefix)
		if prefix == "" {
			prefix = "state:"
		}
		s, err := redisstore.Open(ctx, redisstore.Config{
			Addr:     addr,
			Username: username,
			Password: password,
			Prefix:   prefix,
		})
		if err != nil {
			return nil, nil, err
		}
		store = s
		closer = s.Close
	default:
		return nil, nil, fmt.Errorf("unsupported state backend %q", backend)
	}
	wrapped, err := WrapStateEncryption(cfg, ac, store)
	if err != nil {
		_ = closer()
		return nil, nil, err
	}
	return wrapped, closer, nil
}
