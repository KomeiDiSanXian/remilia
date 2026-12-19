package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// cliAuditPath 解析运维 CLI 写操作审计日志路径：显式覆盖 > admin.audit_path > data/admin-audit.jsonl。
func cliAuditPath(cfg *app.Config, override string) string {
	path := strings.TrimSpace(override)
	if path == "" && cfg != nil {
		path = strings.TrimSpace(cfg.Admin.AuditPath)
	}
	if path == "" {
		path = filepath.Join("data", "admin-audit.jsonl")
	}
	return path
}

// appendCLIAudit 追加运维 CLI 审计事件；启用 encrypt_audit 时使用信封加密写入。
// 事件中的错误文本会先按配置 SecretValues 脱敏，绝不写入密钥材料。
func appendCLIAudit(cfg *app.Config, pathOverride string, events ...control.AuditEvent) error {
	if len(events) == 0 {
		return nil
	}
	path := cliAuditPath(cfg, pathOverride)
	var (
		log *control.FileAuditLog
		err error
	)
	if cfg != nil && cfg.EncryptsAudit() {
		ring, keyErr := cfg.EncryptionKeyring()
		if keyErr != nil {
			return fmt.Errorf("open audit log keyring: %w", keyErr)
		}
		log, err = control.OpenEncryptedFileAuditLog(path, ring, "audit")
		if err != nil {
			return fmt.Errorf("open encrypted audit log: %w", err)
		}
	} else {
		log, err = control.OpenFileAuditLog(path)
		if err != nil {
			return fmt.Errorf("open audit log: %w", err)
		}
	}
	defer func() { _ = log.Close() }()
	now := time.Now().UTC()
	var errs []error
	for _, event := range events {
		if event.At.IsZero() {
			event.At = now
		}
		if cfg != nil {
			event.Error = secret.Redact(event.Error, cfg.SecretValues()...)
		}
		if err := log.Append(event); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
