package app

import (
	"bytes"
	"context"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	secretbackup "github.com/KomeiDiSanXian/remilia/v2/secret/backup"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

// BackupScope 返回账号备份的加密作用域。
func BackupScope(ac AccountConfig) string {
	return "backup:" + ac.AccountRef().Key()
}

// CreateStateBackup 读取账号状态指定 namespaces 并生成备份字节（#429）。
//
// secrets.encryption.enabled 且 encrypt_backups 启用时，每条记录使用账号级作用域
// 信封加密（带 key id）；否则写出兼容的未加密明文备份。
func CreateStateBackup(ctx context.Context, cfg *Config, ac AccountConfig, namespaces []string) ([]byte, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config: nil config")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var ring *envelope.Keyring
	if cfg.EncryptsBackups() {
		var err error
		ring, err = cfg.EncryptionKeyring()
		if err != nil {
			return nil, err
		}
	}
	store, closeStore, err := BuildState(ctx, cfg, ac)
	if err != nil {
		return nil, err
	}
	defer func() { _ = closeStore() }()
	stateRecords, err := backup.SnapshotState(ctx, store, namespaces)
	if err != nil {
		return nil, err
	}
	records := make([]secretbackup.Record, 0, len(stateRecords))
	for _, rec := range stateRecords {
		records = append(records, secretbackup.Record{Namespace: rec.Namespace, Key: rec.Key, Value: rec.Value})
	}
	var out bytes.Buffer
	if err := secretbackup.Encode(&out, BackupScope(ac), ring, records); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// RestoreStateBackup 解码备份并写回账号状态存储；加密备份必须使用同一账号
// 作用域与匹配 key id 的密钥（否则返回类型化 envelope 错误）。
func RestoreStateBackup(ctx context.Context, cfg *Config, ac AccountConfig, data []byte) (int, error) {
	if cfg == nil {
		return 0, fmt.Errorf("config: nil config")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var ring *envelope.Keyring
	allowLegacy := true
	if cfg.EncryptionEnabled() {
		var err error
		ring, err = cfg.EncryptionKeyring()
		if err != nil {
			return 0, err
		}
		allowLegacy = cfg.Secrets.Encryption.AllowsLegacyPlaintext() || !cfg.EncryptsBackups()
	}
	records, err := secretbackup.Decode(bytes.NewReader(data), BackupScope(ac), ring, allowLegacy)
	if err != nil {
		return 0, err
	}
	store, closeStore, err := BuildState(ctx, cfg, ac)
	if err != nil {
		return 0, err
	}
	defer func() { _ = closeStore() }()
	stateRecords := make([]backup.StateRecord, 0, len(records))
	for _, rec := range records {
		stateRecords = append(stateRecords, backup.StateRecord{Namespace: rec.Namespace, Key: rec.Key, Value: rec.Value})
	}
	if err := backup.RestoreState(ctx, store, stateRecords); err != nil {
		return 0, err
	}
	return len(records), nil
}
