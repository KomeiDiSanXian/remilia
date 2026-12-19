package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

// MigrateOptions 控制备份记录文件的重加密/预演行为。
type MigrateOptions struct {
	// DryRun 为 true 时只校验/统计，不创建临时文件也不替换原文件。
	DryRun bool
}

// MigrateReport 是备份记录文件迁移/预演统计。
type MigrateReport struct {
	Scanned         int `json:"scanned"`
	Migrated        int `json:"migrated"`
	AlreadyActive   int `json:"already_active"`
	LegacyPlaintext int `json:"legacy_plaintext"`
	WouldMigrate    int `json:"would_migrate,omitempty"`
	Verified        int `json:"verified"`
}

// ErrMigrationIncomplete 表示备份文件仍存在明文或非 active key 记录。
var ErrMigrationIncomplete = errors.New("secret/backup: migration incomplete")

// MigrateFile 将 secret/backup JSONL 文件中的历史明文行与旧 key 密文行迁移到
// active key；已使用 active key 的行保持原字节，重复执行幂等。
//
// fallbackScope 用于没有密文头可推断作用域的历史明文行（为空时尝试从记录的
// namespace 前缀推导 backup:<tenant>/<platform>/<account>，或复用文件中唯一
// 的密文头作用域）。迁移写入同目录临时文件，并在重命名前使用 active-only
// keyring 回读验证；失败不会破坏原文件。
func MigrateFile(ctx context.Context, path string, keyring *envelope.Keyring, fallbackScope string, opts MigrateOptions) (MigrateReport, error) {
	if strings.TrimSpace(path) == "" {
		return MigrateReport{}, errors.New("secret/backup: path is required")
	}
	if keyring == nil {
		return MigrateReport{}, fmt.Errorf("%w: backup migration requires keyring", envelope.ErrNoKey)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MigrateReport{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return MigrateReport{}, fmt.Errorf("secret/backup: open: %w", err)
	}
	_, legacyScope, scanErr := discoverBackupScopes(file, fallbackScope)
	closeErr := file.Close()
	if scanErr != nil {
		return MigrateReport{}, scanErr
	}
	if closeErr != nil {
		return MigrateReport{}, fmt.Errorf("secret/backup: close: %w", closeErr)
	}

	file, err = os.Open(path)
	if err != nil {
		return MigrateReport{}, fmt.Errorf("secret/backup: open: %w", err)
	}
	defer func() { _ = file.Close() }()

	var (
		tmp     *os.File
		tmpName string
		closed  bool
	)
	cleanup := func() {
		if tmp != nil && !closed {
			_ = tmp.Close()
		}
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}
	if !opts.DryRun {
		tmp, err = os.CreateTemp(filepath.Dir(path), ".backup-migrate-*")
		if err != nil {
			return MigrateReport{}, fmt.Errorf("secret/backup: create migration temp: %w", err)
		}
		tmpName = tmp.Name()
		defer cleanup()
	}

	var report MigrateReport
	reader := bufio.NewReaderSize(file, 64<<10)
	lineNo := 0
	for {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		line, atEOF, readErr := readMigrationLine(reader)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && len(line) == 0 {
				break
			}
			return report, fmt.Errorf("secret/backup: line %d: %w", lineNo+1, readErr)
		}
		if len(line) == 0 && atEOF {
			break
		}
		lineNo++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if atEOF {
				break
			}
			continue
		}
		report.Scanned++
		var output []byte
		var probe struct {
			Schema int `json:"schema"`
		}
		if err := jsonx.Unmarshal(trimmed, &probe); err != nil {
			return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
		}
		switch probe.Schema {
		case SchemaEncrypted:
			var row sealedLine
			if err := jsonx.Unmarshal(trimmed, &row); err != nil || strings.TrimSpace(row.Sealed) == "" {
				return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			blob, err := base64.StdEncoding.DecodeString(row.Sealed)
			if err != nil {
				return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			scope, err := envelope.HeaderScope(blob)
			if err != nil {
				return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, err)
			}
			id, err := envelope.HeaderKeyID(blob)
			if err != nil {
				return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, err)
			}
			plain, err := keyring.Open(scope, blob)
			if err != nil {
				return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, err)
			}
			var rec plainRecord
			if err := jsonx.Unmarshal(plain, &rec); err != nil || rec.Namespace == "" || rec.Key == "" {
				return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			if _, err := base64.StdEncoding.DecodeString(rec.Value); err != nil {
				return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			if id == keyring.ActiveKeyID() {
				report.AlreadyActive++
				output = trimmed
			} else {
				report.WouldMigrate++
				if !opts.DryRun {
					sealed, err := keyring.Seal(scope, plain)
					if err != nil {
						return report, fmt.Errorf("secret/backup: line %d: re-encrypt: %w", lineNo, err)
					}
					encoded, err := jsonx.Marshal(sealedLine{Schema: SchemaEncrypted, Sealed: base64.StdEncoding.EncodeToString(sealed)})
					if err != nil {
						return report, fmt.Errorf("secret/backup: line %d: encode: %w", lineNo, err)
					}
					output = encoded
					report.Migrated++
				}
			}
		case SchemaLegacy:
			if legacyScope == "" {
				return report, fmt.Errorf("%w: backup scope is required for legacy plaintext line %d (provide --backup-scope or --account)", envelope.ErrScopeMismatch, lineNo)
			}
			var row legacyLine
			if err := jsonx.Unmarshal(trimmed, &row); err != nil || row.Namespace == "" || row.Key == "" {
				return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			value, err := base64.StdEncoding.DecodeString(row.Value)
			if err != nil {
				return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			report.LegacyPlaintext++
			report.WouldMigrate++
			if !opts.DryRun {
				plain, err := jsonx.Marshal(plainRecord{
					Namespace: row.Namespace,
					Key:       row.Key,
					Value:     base64.StdEncoding.EncodeToString(value),
				})
				if err != nil {
					return report, fmt.Errorf("secret/backup: line %d: encode: %w", lineNo, err)
				}
				sealed, err := keyring.Seal(legacyScope, plain)
				if err != nil {
					return report, fmt.Errorf("secret/backup: line %d: seal: %w", lineNo, err)
				}
				encoded, err := jsonx.Marshal(sealedLine{Schema: SchemaEncrypted, Sealed: base64.StdEncoding.EncodeToString(sealed)})
				if err != nil {
					return report, fmt.Errorf("secret/backup: line %d: encode: %w", lineNo, err)
				}
				output = encoded
				report.Migrated++
			}
		default:
			return report, fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
		}
		if !opts.DryRun {
			output = append(append([]byte(nil), output...), '\n')
			if _, err := tmp.Write(output); err != nil {
				return report, fmt.Errorf("secret/backup: write line %d: %w", lineNo, err)
			}
		}
		if atEOF {
			break
		}
	}
	if err := file.Close(); err != nil {
		return report, fmt.Errorf("secret/backup: close: %w", err)
	}
	if opts.DryRun {
		return report, nil
	}
	if report.Migrated == 0 {
		cleanup()
		tmp, tmpName = nil, ""
		verified, err := VerifyMigratedFile(ctx, path, keyring)
		if err != nil {
			return report, err
		}
		report.Verified = verified
		return report, nil
	}
	if err := tmp.Sync(); err != nil {
		return report, fmt.Errorf("secret/backup: sync migrated file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		closed = true
		return report, fmt.Errorf("secret/backup: close migrated file: %w", err)
	}
	closed = true
	verified, err := VerifyMigratedFile(ctx, tmpName, keyring)
	if err != nil {
		return report, err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return report, fmt.Errorf("secret/backup: chmod migrated file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return report, fmt.Errorf("secret/backup: replace migrated file: %w", err)
	}
	tmpName = ""
	report.Verified = verified
	return report, nil
}

// VerifyMigratedFile 使用 active-key-only keyring 回读备份文件，确认所有行
// 都是 active key 密文且可解码；返回验证行数。
func VerifyMigratedFile(ctx context.Context, path string, keyring *envelope.Keyring) (int, error) {
	if keyring == nil {
		return 0, fmt.Errorf("%w: verify requires keyring", envelope.ErrNoKey)
	}
	active := keyring.ActiveOnly()
	if active == nil {
		return 0, fmt.Errorf("%w: keyring has no active key", envelope.ErrNoKey)
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("secret/backup: verify open: %w", err)
	}
	defer func() { _ = file.Close() }()
	if ctx == nil {
		ctx = context.Background()
	}
	reader := bufio.NewReaderSize(file, 64<<10)
	verified := 0
	lineNo := 0
	for {
		if err := ctx.Err(); err != nil {
			return verified, err
		}
		line, atEOF, readErr := readMigrationLine(reader)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && len(line) == 0 {
				break
			}
			return verified, fmt.Errorf("secret/backup: verify line %d: %w", lineNo+1, readErr)
		}
		if len(line) == 0 && atEOF {
			break
		}
		lineNo++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if atEOF {
				break
			}
			continue
		}
		var probe struct {
			Schema int `json:"schema"`
		}
		if err := jsonx.Unmarshal(trimmed, &probe); err != nil {
			return verified, fmt.Errorf("secret/backup: verify line %d: %w", lineNo, envelope.ErrCorrupt)
		}
		if probe.Schema != SchemaEncrypted {
			return verified, fmt.Errorf("%w: line %d is not encrypted", ErrMigrationIncomplete, lineNo)
		}
		var row sealedLine
		if err := jsonx.Unmarshal(trimmed, &row); err != nil || strings.TrimSpace(row.Sealed) == "" {
			return verified, fmt.Errorf("secret/backup: verify line %d: %w", lineNo, envelope.ErrCorrupt)
		}
		blob, err := base64.StdEncoding.DecodeString(row.Sealed)
		if err != nil {
			return verified, fmt.Errorf("secret/backup: verify line %d: %w", lineNo, envelope.ErrCorrupt)
		}
		scope, err := envelope.HeaderScope(blob)
		if err != nil {
			return verified, fmt.Errorf("secret/backup: verify line %d: %w", lineNo, err)
		}
		id, err := envelope.HeaderKeyID(blob)
		if err != nil {
			return verified, fmt.Errorf("secret/backup: verify line %d: %w", lineNo, err)
		}
		if id != active.ActiveKeyID() {
			return verified, fmt.Errorf("%w: line %d uses key %q (active %q)", ErrMigrationIncomplete, lineNo, id, active.ActiveKeyID())
		}
		plain, err := active.Open(scope, blob)
		if err != nil {
			return verified, fmt.Errorf("secret/backup: verify line %d: %w", lineNo, err)
		}
		var rec plainRecord
		if err := jsonx.Unmarshal(plain, &rec); err != nil || rec.Namespace == "" || rec.Key == "" {
			return verified, fmt.Errorf("secret/backup: verify line %d: %w", lineNo, envelope.ErrCorrupt)
		}
		if _, err := base64.StdEncoding.DecodeString(rec.Value); err != nil {
			return verified, fmt.Errorf("secret/backup: verify line %d: %w", lineNo, envelope.ErrCorrupt)
		}
		verified++
		if atEOF {
			break
		}
	}
	return verified, nil
}

func discoverBackupScopes(r io.Reader, fallbackScope string) (map[string]struct{}, string, error) {
	fallback := strings.TrimSpace(fallbackScope)
	scopes := make(map[string]struct{})
	var firstLegacyNamespace string
	lineNo := 0
	reader := bufio.NewReaderSize(r, 64<<10)
	for {
		line, atEOF, err := readMigrationLine(reader)
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) == 0 {
				break
			}
			return nil, "", fmt.Errorf("secret/backup: line %d: %w", lineNo+1, err)
		}
		if len(line) == 0 && atEOF {
			break
		}
		lineNo++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if atEOF {
				break
			}
			continue
		}
		var probe struct {
			Schema int `json:"schema"`
		}
		if err := jsonx.Unmarshal(trimmed, &probe); err != nil {
			return nil, "", fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
		}
		switch probe.Schema {
		case SchemaEncrypted:
			var row sealedLine
			if err := jsonx.Unmarshal(trimmed, &row); err != nil || strings.TrimSpace(row.Sealed) == "" {
				return nil, "", fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			blob, err := base64.StdEncoding.DecodeString(row.Sealed)
			if err != nil {
				return nil, "", fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
			}
			scope, err := envelope.HeaderScope(blob)
			if err != nil {
				return nil, "", fmt.Errorf("secret/backup: line %d: %w", lineNo, err)
			}
			scopes[scope] = struct{}{}
		case SchemaLegacy:
			if firstLegacyNamespace == "" {
				var row legacyLine
				if err := jsonx.Unmarshal(trimmed, &row); err == nil {
					firstLegacyNamespace = row.Namespace
				}
			}
		default:
			return nil, "", fmt.Errorf("secret/backup: line %d: %w", lineNo, envelope.ErrCorrupt)
		}
		if atEOF {
			break
		}
	}
	legacyScope := fallback
	if legacyScope == "" {
		if len(scopes) == 1 {
			for scope := range scopes {
				legacyScope = scope
			}
		} else if inferred := scopeFromNamespace(firstLegacyNamespace); inferred != "" {
			legacyScope = inferred
		}
	}
	return scopes, legacyScope, nil
}

func scopeFromNamespace(namespace string) string {
	parts := strings.Split(namespace, "/")
	if len(parts) < 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return ""
	}
	return "backup:" + parts[0] + "/" + parts[1] + "/" + parts[2]
}

func readMigrationLine(br *bufio.Reader) ([]byte, bool, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > MaxLineBytes {
			return nil, false, fmt.Errorf("%w: backup line exceeds %d bytes", envelope.ErrCorrupt, MaxLineBytes)
		}
		switch {
		case err == nil:
			return buf, false, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return buf, true, nil
		default:
			return nil, false, err
		}
	}
}
