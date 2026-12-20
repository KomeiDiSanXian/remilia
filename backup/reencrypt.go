package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

// ReencryptOptions 控制备份归档重加密/预演行为。
type ReencryptOptions struct {
	// DryRun 为 true 时只校验/统计，不写临时归档也不替换原文件。
	DryRun bool
	// AllowLegacy 允许将明文组件（schema=0）重加密；false 时遇到明文组件失败。
	AllowLegacy bool
}

// ReencryptReport 是备份归档重加密/预演统计。
type ReencryptReport struct {
	Scanned         int `json:"scanned"`
	Migrated        int `json:"migrated"`
	AlreadyActive   int `json:"already_active"`
	LegacyPlaintext int `json:"legacy_plaintext"`
	WouldMigrate    int `json:"would_migrate,omitempty"`
	Verified        int `json:"verified"`
}

// ErrReencryptIncomplete 表示归档仍存在明文或非 active key 组件/记录。
var ErrReencryptIncomplete = errors.New("backup: reencryption incomplete")

// ReencryptFile 将归档中的所有状态/媒体记录重加密到 active key。
//
// 已完全由 active key 加密且 manifest 元数据一致的归档不重写（字节不变）；
// 需要迁移时解码/校验后在内存重组组件，同目录临时文件写出并在重命名前用
// active-key-only keyring 完整验证（禁止明文），任何失败保留原归档。
func ReencryptFile(ctx context.Context, path string, keyring *envelope.Keyring, opts ReencryptOptions) (ReencryptReport, error) {
	if strings.TrimSpace(path) == "" {
		return ReencryptReport{}, errors.New("backup: archive path is required")
	}
	if keyring == nil {
		return ReencryptReport{}, fmt.Errorf("%w: reencrypt archive requires keyring", envelope.ErrNoKey)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ReencryptReport{}, err
	}
	active := keyring.ActiveOnly()
	if active == nil {
		return ReencryptReport{}, fmt.Errorf("%w: keyring has no active key", envelope.ErrNoKey)
	}
	manifest, err := InspectFile(path)
	if err != nil {
		return ReencryptReport{}, err
	}
	var report ReencryptReport
	needsMigration := false
	hasPlaintext := false
	activeID := active.ActiveKeyID()
	for _, comp := range manifest.Components {
		report.Scanned += comp.Records
		if comp.Encryption == nil {
			needsMigration = true
			hasPlaintext = true
			report.LegacyPlaintext += comp.Records
			report.WouldMigrate += comp.Records
			continue
		}
		if len(comp.Encryption.KeyIDs) == 1 && comp.Encryption.KeyIDs[0] == activeID {
			report.AlreadyActive += comp.Records
			continue
		}
		needsMigration = true
		report.WouldMigrate += comp.Records
	}
	if hasPlaintext && !opts.AllowLegacy {
		return report, fmt.Errorf("%w: archive contains plaintext components and allow_legacy_plaintext is false", envelope.ErrPlaintext)
	}
	if !needsMigration {
		verified, err := VerifyFile(path, VerifyOptions{Keyring: active, RejectPlaintext: true})
		if err != nil {
			return report, err
		}
		report.WouldMigrate = 0
		report.Verified = totalReportRecords(verified)
		return report, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return report, ctxErr
	}
	archive, err := DecodeFile(path, VerifyOptions{Keyring: keyring})
	if err != nil {
		return report, err
	}
	if opts.DryRun {
		return report, nil
	}
	newManifest := CloneManifest(archive.Manifest)
	newManifest.Components = nil
	newManifest.Encryption = EncryptionSummary{}
	entries := make([]ArchiveEntry, 0, len(archive.Components))
	for _, dc := range archive.Components {
		comp := dc.Component
		scope := ""
		if comp.Encryption != nil {
			scope = comp.Encryption.Scope
		}
		if scope == "" {
			switch comp.Kind {
			case KindMedia:
				scope = MediaScope(comp.Account)
			case KindPluginScope:
				scope = PluginScopeScope()
			default:
				scope = AccountScope(comp.Account)
			}
		}
		newComp := comp
		newComp.Encryption = EncryptionMetadata(scope, keyring)
		var encode func(io.Writer) error
		switch comp.Kind {
		case KindMedia:
			newComp.Records = len(dc.MediaFiles)
			files := dc.MediaFiles
			encode = func(w io.Writer) error {
				return EncodeMediaFiles(ctx, w, scope, keyring, files)
			}
		default:
			newComp.Records = len(dc.StateRecords)
			records := dc.StateRecords
			encode = func(w io.Writer) error {
				return EncodeStateRecords(ctx, w, scope, keyring, records)
			}
		}
		entries = append(entries, ArchiveEntry{Component: newComp, Encode: encode})
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".reencrypt-*")
	if err != nil {
		return report, fmt.Errorf("backup: create reencrypt temp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := WriteArchive(tmp, newManifest, entries); err != nil {
		return report, err
	}
	if err := tmp.Sync(); err != nil {
		return report, fmt.Errorf("backup: sync reencrypted archive: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return report, fmt.Errorf("backup: close reencrypted archive: %w", err)
	}
	verified, err := VerifyFile(tmpName, VerifyOptions{Keyring: active, RejectPlaintext: true})
	if err != nil {
		return report, fmt.Errorf("backup: verify reencrypted archive: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return report, fmt.Errorf("backup: chmod reencrypted archive: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return report, fmt.Errorf("backup: replace reencrypted archive: %w", err)
	}
	cleanup = false
	report.Migrated = report.WouldMigrate
	report.WouldMigrate = 0
	report.Verified = totalReportRecords(verified)
	if report.Verified != report.Scanned {
		return report, fmt.Errorf("%w: verified records=%d want=%d", ErrReencryptIncomplete, report.Verified, report.Scanned)
	}
	return report, nil
}

func totalReportRecords(report VerifyReport) int {
	total := 0
	for _, comp := range report.Components {
		total += comp.Records
	}
	return total
}
