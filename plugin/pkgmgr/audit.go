package pkgmgr

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// appendAudit 追加一条 JSONL 审计记录（0600），文本再次脱敏。
func (m *Manager) appendAudit(rec AuditRecord) error {
	if m == nil {
		return errors.New("plugin pkgmgr: nil manager")
	}
	rec.Schema = 1
	if rec.At == "" {
		rec.At = formatTime(m.now())
	}
	rec.Error = m.redact(rec.Error)
	data, err := jsonx.Marshal(rec)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: encode audit: %w", err)
	}
	data = append(data, '\n')
	dir := m.cfg.StateDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("plugin pkgmgr: create audit dir: %w", err)
	}
	f, err := os.OpenFile(auditPath(dir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: open audit log: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("plugin pkgmgr: write audit log: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("plugin pkgmgr: sync audit log: %w", err)
	}
	return nil
}

// redact 对错误/日志文本应用所有已知 secret 与凭据形态脱敏。
func (m *Manager) redact(text string) string {
	if m == nil {
		return RedactString(text)
	}
	return RedactString(text, m.secrets...)
}

// redactError 保留 err 的包装链与 errors.Is 分类，同时确保 secret 不出现。
func (m *Manager) redactError(err error) error {
	if err == nil {
		return nil
	}
	redacted := m.redact(err.Error())
	if redacted == err.Error() {
		return err
	}
	return &redactedError{msg: redacted, cause: err}
}

func (m *Manager) readConfigRaw() ([]byte, error) {
	path := strings.TrimSpace(m.configPath)
	if path == "" {
		return nil, fmt.Errorf("%w: config path is required", ErrInvalidConfig)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("plugin pkgmgr: config %s does not exist: %w", path, err)
		}
		return nil, fmt.Errorf("plugin pkgmgr: read config %s: %w", path, err)
	}
	return data, nil
}

func (m *Manager) validateConfigBytes(raw []byte) error {
	if m.validateConfig != nil {
		return m.validateConfig(raw)
	}
	if _, err := parseExternalPlugins(raw); err != nil {
		return err
	}
	return nil
}
