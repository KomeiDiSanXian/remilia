package plugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// ErrStateSchemaIncompatible 表示插件持久化状态的 schema 版本不兼容或无法迁移。
//
// 遇到未来版本或旧版本但未提供迁移钩子时返回该错误；Host/插件状态视图必须保留
// 原始字节而不是覆盖、删除或静默重置记录。
var ErrStateSchemaIncompatible = errors.New("plugin: state schema incompatible")

// ErrStateSchemaCorrupt 表示声明了 StateSchemaVersion > 0 的插件记录不是合法
// 的版本化 JSON 对象（JSON 损坏或 schema_version 非整数）。
var ErrStateSchemaCorrupt = errors.New("plugin: state schema corrupt")

// StateMigration 描述一次插件状态记录迁移请求（#649）。
type StateMigration struct {
	// Namespace 是插件上下文中的逻辑 namespace（未映射为物理前缀前）。
	Namespace string
	Key       string
	// FromVersion 是记录当前 schema_version；缺失字段的历史记录为 0。
	FromVersion int
	// ToVersion 是插件 Manifest.StateSchemaVersion 声明的目标版本。
	ToVersion int
	// Raw 是记录原始字节的副本；钩子不得依赖原地修改。
	Raw []byte
}

// StateMigrateFunc 把旧版本插件状态记录迁移到目标版本并返回新字节。
//
// 迁移结果必须是带 `"schema_version": ToVersion` 的 JSON 对象；返回错误或非法
// 结果时 Host 保留旧记录并返回 typed error。钩子应保持确定性、幂等，并由插件
// 自己负责版本内字段兼容；框架负责 CAS 写回与并发重试。
type StateMigrateFunc func(ctx context.Context, req StateMigration) ([]byte, error)

const maxStateMigrationAttempts = 16

// stateMigration 返回已注册插件的状态迁移钩子。
func (r *Registry) stateMigration(name string) StateMigrateFunc {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.migrations[name]
}

// inspectStateSchema 解析版本化 JSON 记录并返回 schema_version（缺失为 0）。
func inspectStateSchema(raw []byte) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return 0, errors.New("record must be a JSON object")
	}
	var probe map[string]jsonx.RawMessage
	if err := jsonx.Unmarshal(trimmed, &probe); err != nil {
		return 0, fmt.Errorf("decode record: %w", err)
	}
	rawVersion, ok := probe["schema_version"]
	if !ok {
		return 0, nil
	}
	text := strings.TrimSpace(string(rawVersion))
	if text == "" || text[0] == '"' || strings.ContainsAny(text, ".eE") {
		return 0, errors.New("schema_version must be an integer")
	}
	version, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("schema_version must be an integer: %w", err)
	}
	if version < 0 {
		return 0, errors.New("schema_version must be >= 0")
	}
	return version, nil
}

func validatePluginWriteSchema(bytesValue []byte, target int) error {
	version, err := inspectStateSchema(bytesValue)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStateSchemaCorrupt, err)
	}
	if version != target {
		return fmt.Errorf("%w: write schema_version %d, plugin target %d", ErrStateSchemaIncompatible, version, target)
	}
	return nil
}

const maxStateMutationRetries = 16

// guardExistingRecordVersion 校验已存在记录的 schema_version（#674）。
//
// StateSchemaVersion>0 的插件不得覆盖/删除未来版本记录（以及无法解析的损坏记录）：
// 现有记录版本高于目标版本时返回 typed ErrStateSchemaIncompatible，损坏时返回
// ErrStateSchemaCorrupt；调用方在返回错误前不执行任何写入，原始字节保持不变。
func (s *ownedStateStore) guardExistingRecordVersion(ctx context.Context, mappedNS, displayNS, key string, raw []byte) error {
	if s.schemaVersion <= 0 {
		return nil
	}
	version, err := inspectStateSchema(raw)
	if err != nil {
		return fmt.Errorf("%w: plugin %q record %s/%s: %v", ErrStateSchemaCorrupt, s.plugin, displayNS, key, err)
	}
	if version > s.schemaVersion {
		return fmt.Errorf("%w: plugin %q record %s/%s schema_version %d exceeds supported %d",
			ErrStateSchemaIncompatible, s.plugin, displayNS, key, version, s.schemaVersion)
	}
	_ = ctx
	_ = mappedNS
	return nil
}

// readExistingForMutation 读取现有记录并执行未来版本保护。返回 exists=false 表示
// key 不存在（允许创建/删除幂等成功）；其它存储错误原样返回。
func (s *ownedStateStore) readExistingForMutation(ctx context.Context, mappedNS, displayNS, key string) ([]byte, bool, error) {
	if s.schemaVersion <= 0 {
		return nil, false, nil
	}
	raw, err := s.base.Get(ctx, mappedNS, key)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if err := s.guardExistingRecordVersion(ctx, mappedNS, displayNS, key, raw); err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

// guardOldValueSchema 防止调用方把未来版本字节作为 CAS/DeleteIf 的 old 值：即使
// 现有记录尚未观测为未来版本，并发写入未来记录后旧值匹配也不得覆盖/删除它。
// 其它无法解析的 old 值保持原有“比较不匹配返回 false,nil”语义。
func (s *ownedStateStore) guardOldValueSchema(old []byte, mappedNS, displayNS, key string) error {
	if s.schemaVersion <= 0 || old == nil {
		return nil
	}
	version, err := inspectStateSchema(old)
	if err == nil && version > s.schemaVersion {
		return fmt.Errorf("%w: plugin %q record %s/%s old schema_version %d exceeds supported %d",
			ErrStateSchemaIncompatible, s.plugin, displayNS, key, version, s.schemaVersion)
	}
	_ = mappedNS
	return nil
}

// hydrate 在读取时校验插件状态 schema_version；旧版本通过迁移钩子升级并用 CAS
// 写回，未来版本/损坏记录返回 typed error 且不触碰原始字节。
func (s *ownedStateStore) hydrate(ctx context.Context, displayNS, mappedNS, key string, raw []byte) ([]byte, error) {
	if s.schemaVersion <= 0 {
		return raw, nil
	}
	version, err := inspectStateSchema(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: plugin %q record %s/%s: %v", ErrStateSchemaCorrupt, s.plugin, displayNS, key, err)
	}
	if version > s.schemaVersion {
		return nil, fmt.Errorf("%w: plugin %q record %s/%s schema_version %d exceeds supported %d",
			ErrStateSchemaIncompatible, s.plugin, displayNS, key, version, s.schemaVersion)
	}
	if version == s.schemaVersion {
		return raw, nil
	}
	if s.migrate == nil {
		return nil, fmt.Errorf("%w: plugin %q record %s/%s schema_version %d requires migration to %d but no MigrateState hook is registered",
			ErrStateSchemaIncompatible, s.plugin, displayNS, key, version, s.schemaVersion)
	}
	current := raw
	for range maxStateMigrationAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		currentVersion, inspectErr := inspectStateSchema(current)
		if inspectErr != nil {
			return nil, fmt.Errorf("%w: plugin %q record %s/%s: %v", ErrStateSchemaCorrupt, s.plugin, displayNS, key, inspectErr)
		}
		switch {
		case currentVersion > s.schemaVersion:
			return nil, fmt.Errorf("%w: plugin %q record %s/%s schema_version %d exceeds supported %d",
				ErrStateSchemaIncompatible, s.plugin, displayNS, key, currentVersion, s.schemaVersion)
		case currentVersion == s.schemaVersion:
			return current, nil
		}
		migrated, migrateErr := s.migrate(ctx, StateMigration{
			Namespace:   displayNS,
			Key:         key,
			FromVersion: currentVersion,
			ToVersion:   s.schemaVersion,
			Raw:         append([]byte(nil), current...),
		})
		if migrateErr != nil {
			return nil, fmt.Errorf("%w: migrate plugin %q record %s/%s from %d to %d: %v",
				ErrStateSchemaIncompatible, s.plugin, displayNS, key, currentVersion, s.schemaVersion, migrateErr)
		}
		migratedVersion, inspectErr := inspectStateSchema(migrated)
		if inspectErr != nil || migratedVersion != s.schemaVersion {
			reason := fmt.Sprintf("schema_version %d, want %d", migratedVersion, s.schemaVersion)
			if inspectErr != nil {
				reason = inspectErr.Error()
			}
			return nil, fmt.Errorf("%w: migration of plugin %q record %s/%s returned invalid result: %s",
				ErrStateSchemaIncompatible, s.plugin, displayNS, key, reason)
		}
		ok, casErr := s.base.CAS(ctx, mappedNS, key, current, migrated)
		if casErr != nil {
			return nil, casErr
		}
		if ok {
			return migrated, nil
		}
		reloaded, getErr := s.base.Get(ctx, mappedNS, key)
		if getErr != nil {
			return nil, getErr
		}
		current = reloaded
	}
	return nil, fmt.Errorf("%w: plugin %q record %s/%s migration contended for %d attempts",
		ErrStateSchemaIncompatible, s.plugin, displayNS, key, maxStateMigrationAttempts)
}
