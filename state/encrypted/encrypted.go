// Package encrypted 为任意 state.Store 提供可选的信封加密包装（#429）。
//
// 语义：
//   - Put/CAS 写入前用配置的 scope（通常为 account key）与 active key 加密；
//   - Get/List 解密并返回明文；历史未加密记录在允许时原样返回（兼容旧数据）；
//   - CAS/DeleteIf 比较明文值，但底层仍使用原始密文字节做原子比较，避免并发覆盖；
//   - 错误为类型化错误（envelope.ErrWrongKey/ErrCorrupt/ErrUnknownKey/ErrScopeMismatch 等）；
//   - 写入始终加密：即使配置允许历史明文读取，新值也不会以明文落盘。
package encrypted

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Config 是加密状态存储包装配置。
type Config struct {
	// Scope 是加密作用域（账号级隔离应使用 identity.AccountRef.Key()）。
	Scope string
	// Keyring 提供 active 与轮换期间保留的旧密钥。
	Keyring *envelope.Keyring
	// AllowLegacyPlaintext 为 true 时，读取未加密历史记录原样返回。
	AllowLegacyPlaintext bool
}

// Store 是 state.Store 的加密包装；同时实现 state.TTLCAS 与 state.CondDelete。
type Store struct {
	inner   state.Store
	keyring *envelope.Keyring
	scope   string
	allow   bool
}

// New 构造加密包装；inner/keyring/scope 必填。
func New(inner state.Store, cfg Config) (*Store, error) {
	if inner == nil {
		return nil, errors.New("state/encrypted: inner store is required")
	}
	if cfg.Keyring == nil {
		return nil, fmt.Errorf("%w: keyring is required", envelope.ErrNoKey)
	}
	if cfg.Scope == "" {
		return nil, fmt.Errorf("%w: scope is required", envelope.ErrScopeMismatch)
	}
	return &Store{
		inner:   inner,
		keyring: cfg.Keyring,
		scope:   cfg.Scope,
		allow:   cfg.AllowLegacyPlaintext,
	}, nil
}

// Inner 返回底层存储（用于迁移/诊断，不暴露明文处理逻辑）。
func (s *Store) Inner() state.Store {
	if s == nil {
		return nil
	}
	return s.inner
}

// Scope 返回加密作用域。
func (s *Store) Scope() string {
	if s == nil {
		return ""
	}
	return s.scope
}

// Keyring 返回当前 keyring。
func (s *Store) Keyring() *envelope.Keyring {
	if s == nil {
		return nil
	}
	return s.keyring
}

func (s *Store) seal(value []byte) ([]byte, error) {
	blob, err := s.keyring.Seal(s.scope, value)
	if err != nil {
		return nil, fmt.Errorf("state/encrypted: seal: %w", err)
	}
	return blob, nil
}

func (s *Store) open(blob []byte, allowLegacy bool) ([]byte, error) {
	if !envelope.IsSealed(blob) {
		if allowLegacy {
			return state.CloneValue(blob), nil
		}
		return nil, fmt.Errorf("%w: unencrypted record in scope %q", envelope.ErrPlaintext, s.scope)
	}
	plain, err := s.keyring.Open(s.scope, blob)
	if err != nil {
		return nil, fmt.Errorf("state/encrypted: open scope %q: %w", s.scope, err)
	}
	return state.CloneValue(plain), nil
}

// Get 实现 state.Store。
func (s *Store) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	if err := state.ValidateKey(namespace, key); err != nil {
		return nil, err
	}
	raw, err := s.inner.Get(ctx, namespace, key)
	if err != nil {
		return nil, err
	}
	return s.open(raw, s.allow)
}

// Put 实现 state.Store；始终写入密文。
func (s *Store) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if err := state.ValidateKey(namespace, key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sealed, err := s.seal(state.CloneValue(value))
	if err != nil {
		return err
	}
	return s.inner.Put(ctx, namespace, key, sealed, opts...)
}

// CAS 实现 state.Store：比较解密后的明文，底层 CAS 使用原始密文字节。
func (s *Store) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if err := state.ValidateKey(namespace, key); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	current, found, err := s.currentRaw(ctx, namespace, key)
	if err != nil {
		return false, err
	}
	matched, err := s.matches(old, found, current)
	if err != nil || !matched {
		return false, err
	}
	sealed, err := s.seal(state.CloneValue(new))
	if err != nil {
		return false, err
	}
	var oldRaw []byte
	if found {
		oldRaw = current
	}
	return s.inner.CAS(ctx, namespace, key, oldRaw, sealed)
}

// CASWithTTL 实现 state.TTLCAS：原子 CAS 并刷新 TTL，同时保留明文比较语义。
func (s *Store) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if err := state.ValidateKey(namespace, key); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	current, found, err := s.currentRaw(ctx, namespace, key)
	if err != nil {
		return false, err
	}
	matched, err := s.matches(old, found, current)
	if err != nil || !matched {
		return false, err
	}
	sealed, err := s.seal(state.CloneValue(new))
	if err != nil {
		return false, err
	}
	var oldRaw []byte
	if found {
		oldRaw = current
	}
	return state.CASWithTTL(ctx, s.inner, namespace, key, oldRaw, sealed, ttl)
}

// Delete 实现 state.Store。
func (s *Store) Delete(ctx context.Context, namespace, key string) error {
	if err := state.ValidateKey(namespace, key); err != nil {
		return err
	}
	return s.inner.Delete(ctx, namespace, key)
}

// DeleteIf 实现 state.CondDelete：比较明文，底层按原始密文字节条件删除。
func (s *Store) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	if err := state.ValidateKey(namespace, key); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	current, found, err := s.currentRaw(ctx, namespace, key)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	plain, err := s.open(current, s.allow)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(plain, old) {
		return false, nil
	}
	return state.DeleteIf(ctx, s.inner, namespace, key, current)
}

// List 实现 state.Store；逐项解密，任一密文损坏都返回类型化错误而不返回半成品。
func (s *Store) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	if err := state.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	items, err := s.inner.List(ctx, namespace, prefix, limit)
	if err != nil {
		return nil, err
	}
	out := make([]state.KV, len(items))
	for i, item := range items {
		plain, err := s.open(item.Value, s.allow)
		if err != nil {
			return nil, fmt.Errorf("state/encrypted: list %s/%s: %w", namespace, item.Key, err)
		}
		out[i] = state.KV{Key: item.Key, Value: plain}
	}
	return out, nil
}

func (s *Store) currentRaw(ctx context.Context, namespace, key string) ([]byte, bool, error) {
	raw, err := s.inner.Get(ctx, namespace, key)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return raw, true, nil
}

func (s *Store) matches(old []byte, found bool, current []byte) (bool, error) {
	if old == nil {
		return !found, nil
	}
	if !found {
		return false, nil
	}
	plain, err := s.open(current, s.allow)
	if err != nil {
		return false, err
	}
	return bytes.Equal(plain, old), nil
}

// ErrIncompleteMigration 表示 namespace 验证时仍存在未迁移到 active key 的记录。
var ErrIncompleteMigration = errors.New("state/encrypted: incomplete migration")

// MigrateOptions 控制迁移行为。
type MigrateOptions struct {
	// DryRun 为 true 时只扫描并验证可读性/统计待迁移数量，不写入任何记录。
	DryRun bool
}

// MigrateNamespace 将 namespace 内所有记录（历史明文或旧 key 密文）重加密为
// active key 下的密文；已使用 active key 的记录保持不变，重复执行幂等。
//
// 并发修改通过 CAS 检测：若某条记录在迁移期间被并发更新，则重新读取并在
// 有限次数内重试；仍冲突则返回错误，不覆盖新值。
func (s *Store) MigrateNamespace(ctx context.Context, namespace string) (Migrated, error) {
	return s.MigrateNamespaceWithOptions(ctx, namespace, MigrateOptions{})
}

// MigrateNamespaceWithOptions 是 MigrateNamespace 的可统计/预演版本。
//
// 记录级迁移使用 CAS 原地重加密，保留 key/namespace/TTL 与其它记录；
// 单条损坏/错误密钥返回类型化 envelope 错误且不覆盖该记录，已迁移的记录
// 保持完整，可从失败点继续重跑（恢复幂等）。
func (s *Store) MigrateNamespaceWithOptions(ctx context.Context, namespace string, opts MigrateOptions) (Migrated, error) {
	if s == nil || s.inner == nil {
		return Migrated{}, errors.New("state/encrypted: store is nil")
	}
	if err := state.ValidateNamespace(namespace); err != nil {
		return Migrated{}, err
	}
	keys, err := s.namespaceKeys(ctx, namespace)
	if err != nil {
		return Migrated{}, err
	}
	var result Migrated
	for _, key := range keys {
		result.Scanned++
		if err := ctx.Err(); err != nil {
			return result, err
		}
		outcome, err := s.migrateKey(ctx, namespace, key, opts.DryRun)
		if err != nil {
			return result, fmt.Errorf("state/encrypted: migrate %s/%s: %w", namespace, key, err)
		}
		switch outcome {
		case migrationAlreadyActive:
			result.AlreadyActive++
		case migrationLegacy:
			result.LegacyPlaintext++
			if opts.DryRun {
				result.WouldMigrate++
			} else {
				result.Migrated++
			}
		case migrationOldKey:
			if opts.DryRun {
				result.WouldMigrate++
			} else {
				result.Migrated++
			}
		case migrationVanished:
			result.Scanned--
		}
	}
	return result, nil
}

// Migrated 是迁移统计。
type Migrated struct {
	Scanned         int `json:"scanned"`
	Migrated        int `json:"migrated"`
	AlreadyActive   int `json:"already_active"`
	LegacyPlaintext int `json:"legacy_plaintext"`
	WouldMigrate    int `json:"would_migrate,omitempty"`
}

type migrationOutcome int

const (
	migrationAlreadyActive migrationOutcome = iota
	migrationLegacy
	migrationOldKey
	migrationVanished
)

// namespaceKeys 只读枚举 namespace 内的存活 key。
//
// 优先使用 state.Exporter（filestore/sqlite 的 ExportNamespace 不会顺带清理过期
// 记录），从而保证 dry-run 与 inspect 路径不修改底层文件；不支持 Exporter 的
// 自定义 store 回退到 List。
func (s *Store) namespaceKeys(ctx context.Context, namespace string) ([]string, error) {
	if exp, ok := s.inner.(state.Exporter); ok {
		entries, err := exp.ExportNamespace(ctx, namespace)
		if err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(entries))
		for _, item := range entries {
			keys = append(keys, item.Key)
		}
		return keys, nil
	}
	items, err := s.inner.List(ctx, namespace, "", 0)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}
	return keys, nil
}

func (s *Store) migrateKey(ctx context.Context, namespace, key string, dryRun bool) (migrationOutcome, error) {
	const maxAttempts = 4
	for range maxAttempts {
		if err := ctx.Err(); err != nil {
			return migrationAlreadyActive, err
		}
		raw, err := s.inner.Get(ctx, namespace, key)
		if err != nil {
			if errors.Is(err, state.ErrNotFound) {
				return migrationVanished, nil
			}
			return migrationAlreadyActive, err
		}
		if envelope.IsSealed(raw) {
			id, idErr := envelope.HeaderKeyID(raw)
			if idErr == nil && id == s.keyring.ActiveKeyID() {
				if _, err := s.keyring.Open(s.scope, raw); err == nil {
					return migrationAlreadyActive, nil
				}
			}
			// 旧 key 密文或损坏密文：先用当前 keyring 解密；损坏返回类型化错误。
			plain, err := s.keyring.Open(s.scope, raw)
			if err != nil {
				return migrationOldKey, fmt.Errorf("open existing ciphertext: %w", err)
			}
			if dryRun {
				return migrationOldKey, nil
			}
			sealed, err := s.seal(plain)
			if err != nil {
				return migrationOldKey, err
			}
			ok, err := s.inner.CAS(ctx, namespace, key, raw, sealed)
			if err != nil {
				return migrationOldKey, err
			}
			if ok {
				return migrationOldKey, nil
			}
			continue
		}
		// 历史明文：迁移路径允许读取以便加密。
		if dryRun {
			return migrationLegacy, nil
		}
		plain := state.CloneValue(raw)
		sealed, err := s.seal(plain)
		if err != nil {
			return migrationLegacy, err
		}
		ok, err := s.inner.CAS(ctx, namespace, key, raw, sealed)
		if err != nil {
			return migrationLegacy, err
		}
		if ok {
			return migrationLegacy, nil
		}
	}
	return migrationOldKey, errors.New("concurrent modification exceeded retry budget")
}

// VerifyNamespace 重新枚举并解密 namespace，确认所有存活记录都已使用 active
// key 加密且可解密，且不存在历史明文或旧 key 残留；返回验证的存活记录数。
func (s *Store) VerifyNamespace(ctx context.Context, namespace string) (int, error) {
	if s == nil || s.inner == nil {
		return 0, errors.New("state/encrypted: store is nil")
	}
	if err := state.ValidateNamespace(namespace); err != nil {
		return 0, err
	}
	exp, ok := s.inner.(state.Exporter)
	if !ok {
		return 0, fmt.Errorf("%w: %T does not implement state.Exporter", state.ErrUnsupportedOperation, s.inner)
	}
	rawEntries, err := exp.ExportNamespace(ctx, namespace)
	if err != nil {
		return 0, err
	}
	active := s.keyring.ActiveKeyID()
	for _, item := range rawEntries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !envelope.IsSealed(item.Value) {
			return 0, fmt.Errorf("%w: %w: %s/%s is still plaintext", ErrIncompleteMigration, envelope.ErrPlaintext, namespace, item.Key)
		}
		id, err := envelope.HeaderKeyID(item.Value)
		if err != nil {
			return 0, fmt.Errorf("state/encrypted: verify %s/%s: %w", namespace, item.Key, err)
		}
		if id != active {
			return 0, fmt.Errorf("%w: %s/%s is still encrypted with key %q (active %q)", ErrIncompleteMigration, namespace, item.Key, id, active)
		}
		if _, err := s.keyring.Open(s.scope, item.Value); err != nil {
			return 0, fmt.Errorf("state/encrypted: verify %s/%s: %w", namespace, item.Key, err)
		}
	}
	// 再通过加密包装导出，确认读取路径（公开 API）同样可用。
	exported, err := s.ExportNamespace(ctx, namespace)
	if err != nil {
		return 0, err
	}
	if len(exported) != len(rawEntries) {
		return 0, fmt.Errorf("%w: export count=%d raw count=%d", ErrIncompleteMigration, len(exported), len(rawEntries))
	}
	return len(rawEntries), nil
}

// 编译期接口断言。
var (
	_ state.Store      = (*Store)(nil)
	_ state.TTLCAS     = (*Store)(nil)
	_ state.CondDelete = (*Store)(nil)
)
