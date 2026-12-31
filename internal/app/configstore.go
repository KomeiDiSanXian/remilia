package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/control"
)

// ConfigWriteOps 可注入配置文件的读取/临时文件/重命名操作，用于确定性地测试
// 原子写入与失败回滚；nil 字段使用真实文件系统。
//
// BeforeRename 在每次 rename（备份、目标替换与回滚）之前调用；返回非 nil 会
// 中止该次替换并清理已写好的临时文件，便于测试提交前取消或重命名失败。
type ConfigWriteOps struct {
	ReadFile     func(string) ([]byte, error)
	Stat         func(string) (os.FileInfo, error)
	WriteTemp    func(dir, pattern string, data []byte, mode os.FileMode) (string, error)
	Rename       func(oldPath, newPath string) error
	Remove       func(path string) error
	BeforeRename func(tempPath, targetPath string) error
	// BeforeRenameCtx 可选：携带请求上下文的重命名前钩子（仅正向写入/备份，
	// 不用于回滚）；测试用它确定性地等待取消传播后再返回 ctx.Err()。
	BeforeRenameCtx func(ctx context.Context, tempPath, targetPath string) error
}

func (o ConfigWriteOps) normalized() ConfigWriteOps {
	if o.ReadFile == nil {
		o.ReadFile = os.ReadFile
	}
	if o.Stat == nil {
		o.Stat = os.Stat
	}
	if o.WriteTemp == nil {
		o.WriteTemp = defaultConfigWriteTemp
	}
	if o.Rename == nil {
		o.Rename = os.Rename
	}
	if o.Remove == nil {
		o.Remove = os.Remove
	}
	return o
}

// ConfigFileStore 负责把一份原始 YAML 配置原子持久化到配置路径。
//
// 语义（#452、#918）：
//   - 先执行 ParseConfig（schema/未知字段/枚举等）与 Validate（插件名/ConfigSchema）；
//     校验失败不读写磁盘；
//   - 先把上一份配置暂存为同目录临时备份（0600），不触碰现有 <Path>.bak；
//   - 通过同目录临时文件（fsync） + rename 替换目标文件，保留原文件权限位；
//   - 目标替换后调用 commit 应用运行期配置；commit 失败、提交前取消或应用失败时
//     用原内容原子回滚目标文件（原文件不存在则删除新文件），并丢弃暂存备份，
//     已有 <Path>.bak 保持逐字节不变；此前没有备份时仍保留上一份目标配置为 .bak；
//   - 只有目标替换且 commit 成功后才原子发布新备份到 <Path>.bak；
//   - 错误与差异均按敏感字段脱敏，不把配置内容/密钥写入错误文本。
//
// 并发串行化由调用方负责（configReloader 持有 applyMu）。
type ConfigFileStore struct {
	// Path 是配置文件路径；不支持任意其他路径。
	Path string
	// BackupPath 是上一次配置的备份路径；空时使用 Path+".bak"。
	BackupPath string
	// Parse 可替换解析函数，测试使用；默认 ParseConfig。
	Parse func([]byte) (*Config, error)
	// Validate 是 Parse 之后的附加校验（如插件 manifest 与 ConfigSchema）。
	Validate func(*Config) error
	// Classify 覆盖变更分类（如插件热重载能力、scheduler.jobs 热应用）；
	// 为空时保持 #440 之前的静态顶层段分类。
	Classify ConfigClassifier
	// ExpectedRevision 非空时要求当前配置文件摘要匹配（乐观并发令牌）；
	// "*" 表示只要目标存在即可匹配任意修订。
	ExpectedRevision string
	// Ops 可注入文件操作，仅测试使用。
	Ops ConfigWriteOps
}

// ConfigWriteMeta 是一次配置写入的脱敏元数据。
type ConfigWriteMeta struct {
	ChangedSections        []string
	HotAppliedSections     []string
	RestartRequired        []string
	RestartDiagnostics     []string
	AppliedPlugins         []string
	RestartRequiredPlugins []string
	Changes                []control.ConfigChange
}

// ConfigRollbackMeta 是一次配置回滚的脱敏元数据与修订信息。
type ConfigRollbackMeta struct {
	ConfigWriteMeta
	Revision         string
	PreviousRevision string
}

func (s *ConfigFileStore) classifier() ConfigClassifier {
	if s != nil && s.Classify != nil {
		return s.Classify
	}
	return LegacyConfigChangeClassification
}

func classifyForMeta(classification ConfigChangeClassification, changes []control.ConfigChange) ConfigWriteMeta {
	return ConfigWriteMeta{
		ChangedSections:        append([]string(nil), classification.ChangedSections...),
		HotAppliedSections:     append([]string(nil), classification.AppliedSections...),
		RestartRequired:        append([]string(nil), classification.RestartRequired...),
		RestartDiagnostics:     append([]string(nil), classification.RestartDiagnostics...),
		AppliedPlugins:         append([]string(nil), classification.AppliedPlugins...),
		RestartRequiredPlugins: append([]string(nil), classification.RestartRequiredPlugins...),
		Changes:                changes,
	}
}

// Write 校验并原子持久化 raw，然后调用 commit 应用运行期配置。
//
// commit 在目标文件已替换后调用；若 commit 返回错误，目标文件会回滚到写入前
// 的内容，错误按配置拒绝（409）返回。返回值中的 meta 在解析成功后即使后续失败
// 也会填充（用于审计摘要），失败时不得视为已持久化/已应用。
func (s *ConfigFileStore) Write(
	ctx context.Context,
	raw []byte,
	current *Config,
	commit func(previous, next *Config, meta ConfigWriteMeta) error,
) (ConfigWriteMeta, error) {
	if s == nil {
		return ConfigWriteMeta{}, control.Internalf("config writer is not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ConfigWriteMeta{}, fmt.Errorf("config write canceled: %w", err)
	}
	path := strings.TrimSpace(s.Path)
	if path == "" {
		return ConfigWriteMeta{}, control.Internalf("config write: path is required")
	}
	backupPath := strings.TrimSpace(s.BackupPath)
	if backupPath == "" {
		backupPath = path + ".bak"
	}
	if filepath.Clean(backupPath) == filepath.Clean(path) {
		return ConfigWriteMeta{}, control.Internalf("config write: backup path must differ from config path")
	}

	parse := s.Parse
	if parse == nil {
		parse = ParseConfig
	}
	ops := s.Ops.normalized()

	secrets := append([]string(nil), CollectConfigSecrets(current)...)
	secrets = append(secrets, CollectConfigSecretsFromYAML(raw)...)

	next, err := parse(raw)
	if err != nil {
		return ConfigWriteMeta{}, control.Conflictf("config rejected: %s", RedactSecrets(err.Error(), secrets))
	}
	if s.Validate != nil {
		if err := s.Validate(next); err != nil {
			secrets = append(secrets, CollectConfigSecrets(next)...)
			return ConfigWriteMeta{}, control.Conflictf("config rejected: %s", RedactSecrets(err.Error(), secrets))
		}
	}
	if err := ctx.Err(); err != nil {
		return ConfigWriteMeta{}, fmt.Errorf("config write canceled: %w", err)
	}

	original, exists, mode, err := readConfigOriginal(ops, path)
	if err != nil {
		return ConfigWriteMeta{}, control.Internalf("config write: %s",
			RedactSecrets("read config: "+err.Error(), secrets))
	}
	secrets = append(secrets, CollectConfigSecretsFromYAML(original)...)

	previous := current
	if previous == nil && exists {
		// 没有显式 Initial（例如测试或极早期调用）时，用磁盘上的旧文件作为
		// 运行时基线计算重启段/脱敏差异；解析失败时退回 next。
		if parsed, parseErr := parse(original); parseErr == nil {
			previous = parsed
		}
	}
	if previous == nil {
		previous = next
	}
	secrets = append(secrets, CollectConfigSecrets(previous)...)
	secrets = append(secrets, CollectConfigSecrets(next)...)

	classification := s.classifier()(previous, next)
	meta := classifyForMeta(classification, sanitizeConfigChanges(ConfigYAMLDiff(original, raw), secrets))
	expected := strings.TrimSpace(s.ExpectedRevision)
	if expected != "" && expected != "*" {
		if !exists {
			return meta, control.RevisionConflictf("configuration is missing; expected revision %s", expected)
		}
		actual := ConfigRevision(original)
		if actual != expected {
			return meta, control.RevisionConflictf("expected revision %s, current %s", expected, actual)
		}
	}
	if expected == "*" && !exists {
		return meta, control.RevisionConflictf("configuration is missing; wildcard If-Match requires an existing revision")
	}

	if err := ctx.Err(); err != nil {
		return meta, fmt.Errorf("config write canceled: %w", err)
	}

	// #918：暂存备份与目标，提交成功前不覆盖旧 .bak；任何失败/取消都保留旧 .bak
	// 原样（若此前没有 .bak，沿用既有契约保留上一份目标配置）。
	var (
		stagedBackup    string
		backupPending   bool
		oldBackupExists bool
	)
	if exists {
		info, statErr := ops.Stat(backupPath)
		switch {
		case statErr == nil:
			if info.IsDir() {
				return meta, control.Internalf("config write: %s",
					RedactSecrets("write backup: backup path is a directory", secrets))
			}
			oldBackupExists = true
		case !errors.Is(statErr, os.ErrNotExist):
			return meta, control.Internalf("config write: %s",
				RedactSecrets("write backup: stat backup: "+statErr.Error(), secrets))
		}
		temp, stageErr := stageConfigAtomic(ctx, ops, backupPath, original, 0o600, true)
		if stageErr != nil {
			if isContextError(stageErr) {
				return meta, fmt.Errorf("config write canceled: %w", stageErr)
			}
			return meta, control.Internalf("config write: %s",
				RedactSecrets("write backup: "+stageErr.Error(), secrets))
		}
		stagedBackup = temp
		backupPending = true
		defer func() {
			if backupPending && stagedBackup != "" {
				_ = ops.Remove(stagedBackup)
			}
		}()
	}
	abortBackup := func() error {
		if !backupPending {
			return nil
		}
		backupPending = false
		if oldBackupExists {
			_ = ops.Remove(stagedBackup)
			return nil
		}
		if err := ops.Rename(stagedBackup, backupPath); err != nil {
			_ = ops.Remove(stagedBackup)
			return err
		}
		syncConfigDir(filepath.Dir(backupPath))
		return nil
	}
	backupFailureResult := func(base error, backupErr error, canceled bool) error {
		if backupErr == nil {
			if canceled {
				return fmt.Errorf("config write canceled: %w", base)
			}
			return nil
		}
		backupDetail := RedactSecrets(backupErr.Error(), secrets)
		if canceled {
			return fmt.Errorf("config write canceled: %w; backup update failed: %s", base, backupDetail)
		}
		return control.Internalf("config write: %s; backup update failed: %s",
			RedactSecrets(base.Error(), secrets), backupDetail)
	}
	if err := ctx.Err(); err != nil {
		if abortErr := abortBackup(); abortErr != nil {
			return meta, backupFailureResult(err, abortErr, true)
		}
		return meta, fmt.Errorf("config write canceled: %w", err)
	}

	stagedTarget, stageErr := stageConfigAtomic(ctx, ops, path, raw, mode, true)
	if stageErr != nil {
		abortErr := abortBackup()
		if isContextError(stageErr) {
			if abortErr != nil {
				return meta, backupFailureResult(stageErr, abortErr, true)
			}
			return meta, fmt.Errorf("config write canceled: %w", stageErr)
		}
		detail := "replace config: " + stageErr.Error()
		if abortErr != nil {
			detail += "; backup update failed: " + abortErr.Error()
		}
		return meta, control.Internalf("config write: %s", RedactSecrets(detail, secrets))
	}
	targetPending := true
	defer func() {
		if targetPending && stagedTarget != "" {
			_ = ops.Remove(stagedTarget)
		}
	}()
	if err := ops.Rename(stagedTarget, path); err != nil {
		abortErr := abortBackup()
		if isContextError(err) {
			if abortErr != nil {
				return meta, backupFailureResult(err, abortErr, true)
			}
			return meta, fmt.Errorf("config write canceled: %w", err)
		}
		detail := "replace config: " + err.Error()
		if abortErr != nil {
			detail += "; backup update failed: " + abortErr.Error()
		}
		return meta, control.Internalf("config write: %s", RedactSecrets(detail, secrets))
	}
	targetPending = false
	syncConfigDir(filepath.Dir(path))
	if err := ctx.Err(); err != nil {
		rbErr := rollbackConfigFile(ops, path, original, exists, mode)
		abortErr := abortBackup()
		if rbErr != nil || abortErr != nil {
			detail := ""
			switch {
			case rbErr != nil && abortErr != nil:
				detail = "rollback failed: " + RedactSecrets(rbErr.Error(), secrets) +
					"; backup update failed: " + RedactSecrets(abortErr.Error(), secrets)
			case rbErr != nil:
				detail = "rollback failed: " + RedactSecrets(rbErr.Error(), secrets)
			default:
				detail = "backup update failed: " + RedactSecrets(abortErr.Error(), secrets)
			}
			return meta, control.Internalf("config write canceled but rollback failed: %s; backup at %s",
				detail, backupPath)
		}
		return meta, fmt.Errorf("config write canceled: %w", err)
	}

	if commit != nil {
		if commitErr := commit(previous, next, meta); commitErr != nil {
			rbErr := rollbackConfigFile(ops, path, original, exists, mode)
			abortErr := abortBackup()
			if rbErr != nil || abortErr != nil {
				detail := ""
				switch {
				case rbErr != nil && abortErr != nil:
					detail = "rollback failed: " + RedactSecrets(rbErr.Error(), secrets) +
						"; backup update failed: " + RedactSecrets(abortErr.Error(), secrets)
				case rbErr != nil:
					detail = "rollback failed: " + RedactSecrets(rbErr.Error(), secrets)
				default:
					detail = "rollback failed: backup update failed: " + RedactSecrets(abortErr.Error(), secrets)
				}
				return meta, control.Internalf("config write rejected: %s; %s; backup at %s",
					RedactSecrets(commitErr.Error(), secrets), detail, backupPath)
			}
			if isContextError(commitErr) {
				return meta, fmt.Errorf("config write canceled: %w", commitErr)
			}
			return meta, control.Conflictf("config rejected: apply: %s",
				RedactSecrets(commitErr.Error(), secrets))
		}
	}
	if backupPending {
		backupPending = false
		if err := ops.Rename(stagedBackup, backupPath); err != nil {
			_ = ops.Remove(stagedBackup)
			return meta, control.Internalf("config write: %s",
				RedactSecrets("publish backup: "+err.Error(), secrets))
		}
		syncConfigDir(filepath.Dir(backupPath))
	}
	return meta, nil
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// Rollback 校验并原子恢复 <Path>.bak（#555）。
//
// 语义：
//   - 备份不存在返回 NotFound（404）；读取失败或 I/O 失败返回 Internal；
//   - 备份先按 Parse + Validate 完整校验，任何失败都不修改磁盘；
//   - 目标文件与备份不同时，把回滚前（待恢复）的配置原子保存到 <Path>.bad，
//     供人工恢复/审计；随后原子替换目标文件并执行 commit；
//   - commit 或提交前取消失败时目标文件回滚到回滚前内容，并删除本次 .bad；
//   - 成功后保留 .bak（内容与恢复后的目标一致），因此重复回滚幂等且不会交换回
//     坏配置；返回的新/旧摘要供 API 与审计使用。
func (s *ConfigFileStore) Rollback(
	ctx context.Context,
	current *Config,
	commit func(previous, next *Config, raw []byte, meta ConfigWriteMeta) error,
) (ConfigRollbackMeta, error) {
	if s == nil {
		return ConfigRollbackMeta{}, control.Internalf("config store is not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ConfigRollbackMeta{}, fmt.Errorf("config rollback canceled: %w", err)
	}
	path := strings.TrimSpace(s.Path)
	if path == "" {
		return ConfigRollbackMeta{}, control.Internalf("config rollback: path is required")
	}
	backupPath := strings.TrimSpace(s.BackupPath)
	if backupPath == "" {
		backupPath = ConfigBackupPath(path)
	}
	if filepath.Clean(backupPath) == filepath.Clean(path) {
		return ConfigRollbackMeta{}, control.Internalf("config rollback: backup path must differ from config path")
	}

	parse := s.Parse
	if parse == nil {
		parse = ParseConfig
	}
	ops := s.Ops.normalized()
	secrets := append([]string(nil), CollectConfigSecrets(current)...)

	original, exists, mode, err := readConfigOriginal(ops, path)
	if err != nil {
		return ConfigRollbackMeta{}, control.Internalf("config rollback: %s",
			RedactSecrets("read current config: "+err.Error(), secrets))
	}
	secrets = append(secrets, CollectConfigSecretsFromYAML(original)...)

	backupRaw, err := ops.ReadFile(backupPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ConfigRollbackMeta{}, control.NotFoundf("config backup not found")
		}
		return ConfigRollbackMeta{}, control.Internalf("config rollback: %s",
			RedactSecrets("read backup: "+err.Error(), secrets))
	}
	secrets = append(secrets, CollectConfigSecretsFromYAML(backupRaw)...)
	if err := ctx.Err(); err != nil {
		return ConfigRollbackMeta{}, fmt.Errorf("config rollback canceled: %w", err)
	}

	next, err := parse(backupRaw)
	if err != nil {
		return ConfigRollbackMeta{}, control.Conflictf("config backup rejected: %s",
			RedactSecrets(err.Error(), secrets))
	}
	if s.Validate != nil {
		if err := s.Validate(next); err != nil {
			secrets = append(secrets, CollectConfigSecrets(next)...)
			return ConfigRollbackMeta{}, control.Conflictf("config backup rejected: %s",
				RedactSecrets(err.Error(), secrets))
		}
	}
	if err := ctx.Err(); err != nil {
		return ConfigRollbackMeta{}, fmt.Errorf("config rollback canceled: %w", err)
	}

	previous := current
	if previous == nil && exists {
		if parsed, parseErr := parse(original); parseErr == nil {
			previous = parsed
		}
	}
	if previous == nil {
		previous = next
	}
	secrets = append(secrets, CollectConfigSecrets(previous)...)
	secrets = append(secrets, CollectConfigSecrets(next)...)

	classification := s.classifier()(previous, next)
	meta := ConfigRollbackMeta{
		ConfigWriteMeta: classifyForMeta(classification,
			sanitizeConfigChanges(ConfigYAMLDiff(original, backupRaw), secrets)),
		Revision: ConfigRevision(backupRaw),
	}
	if exists {
		meta.PreviousRevision = ConfigRevision(original)
	}
	expected := strings.TrimSpace(s.ExpectedRevision)
	if expected != "" && expected != "*" {
		if !exists {
			return meta, control.RevisionConflictf("configuration is missing; expected revision %s", expected)
		}
		if meta.PreviousRevision != expected {
			return meta, control.RevisionConflictf("expected revision %s, current %s", expected, meta.PreviousRevision)
		}
	}
	if expected == "*" && !exists {
		return meta, control.RevisionConflictf("configuration is missing; wildcard If-Match requires an existing revision")
	}

	changed := !exists || !bytes.Equal(original, backupRaw)
	if err := ctx.Err(); err != nil {
		return meta, fmt.Errorf("config rollback canceled: %w", err)
	}
	savedFailed := false
	if changed && exists {
		failedPath := ConfigFailedBackupPath(path)
		if err := writeConfigAtomic(ctx, ops, failedPath, original, 0o600, true); err != nil {
			if isContextError(err) {
				return meta, fmt.Errorf("config rollback canceled: %w", err)
			}
			return meta, control.Internalf("config rollback: %s",
				RedactSecrets("save current config for recovery: "+err.Error(), secrets))
		}
		savedFailed = true
	}
	if err := ctx.Err(); err != nil {
		if savedFailed {
			_ = ops.Remove(ConfigFailedBackupPath(path))
		}
		return meta, fmt.Errorf("config rollback canceled: %w", err)
	}
	if changed {
		if err := writeConfigAtomic(ctx, ops, path, backupRaw, mode, true); err != nil {
			if savedFailed {
				_ = ops.Remove(ConfigFailedBackupPath(path))
			}
			if isContextError(err) {
				return meta, fmt.Errorf("config rollback canceled: %w", err)
			}
			return meta, control.Internalf("config rollback: %s",
				RedactSecrets("restore config: "+err.Error(), secrets))
		}
	}
	if err := ctx.Err(); err != nil {
		if rbErr := rollbackConfigFile(ops, path, original, exists, mode); rbErr != nil {
			return meta, control.Internalf("config rollback canceled but restore failed: %s",
				RedactSecrets(rbErr.Error(), secrets))
		}
		if savedFailed {
			_ = ops.Remove(ConfigFailedBackupPath(path))
		}
		return meta, fmt.Errorf("config rollback canceled: %w", err)
	}
	if commit != nil {
		if commitErr := commit(previous, next, backupRaw, meta.ConfigWriteMeta); commitErr != nil {
			if rbErr := rollbackConfigFile(ops, path, original, exists, mode); rbErr != nil {
				return meta, control.Internalf("config rollback rejected: %s; restore failed: %s",
					RedactSecrets(commitErr.Error(), secrets), RedactSecrets(rbErr.Error(), secrets))
			}
			if savedFailed {
				_ = ops.Remove(ConfigFailedBackupPath(path))
			}
			if isContextError(commitErr) {
				return meta, fmt.Errorf("config rollback canceled: %w", commitErr)
			}
			return meta, control.Conflictf("config rollback rejected: apply: %s",
				RedactSecrets(commitErr.Error(), secrets))
		}
	}
	return meta, nil
}

func readConfigOriginal(ops ConfigWriteOps, path string) ([]byte, bool, os.FileMode, error) {
	const defaultMode os.FileMode = 0o600
	info, err := ops.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, defaultMode, nil
		}
		return nil, false, defaultMode, err
	}
	if info.IsDir() {
		return nil, false, defaultMode, fmt.Errorf("config path is a directory")
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = defaultMode
	}
	raw, err := ops.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, mode, nil
		}
		return nil, false, mode, err
	}
	return raw, true, mode, nil
}

func stageConfigAtomic(ctx context.Context, ops ConfigWriteOps, target string, data []byte, mode os.FileMode, ctxHook bool) (string, error) {
	if mode == 0 {
		mode = 0o600
	}
	dir := filepath.Dir(target)
	pattern := "." + filepath.Base(target) + ".tmp-*"
	temp, err := ops.WriteTemp(dir, pattern, data, mode)
	if err != nil {
		return "", err
	}
	ready := false
	defer func() {
		if !ready && temp != "" {
			_ = ops.Remove(temp)
		}
	}()
	if ops.BeforeRename != nil {
		if err := ops.BeforeRename(temp, target); err != nil {
			return "", err
		}
	}
	if ctxHook && ops.BeforeRenameCtx != nil {
		if err := ops.BeforeRenameCtx(ctx, temp, target); err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	ready = true
	return temp, nil
}

func writeConfigAtomic(ctx context.Context, ops ConfigWriteOps, target string, data []byte, mode os.FileMode, ctxHook bool) error {
	temp, err := stageConfigAtomic(ctx, ops, target, data, mode, ctxHook)
	if err != nil {
		return err
	}
	if err := ops.Rename(temp, target); err != nil {
		_ = ops.Remove(temp)
		return err
	}
	syncConfigDir(filepath.Dir(target))
	return nil
}

func rollbackConfigFile(ops ConfigWriteOps, path string, original []byte, exists bool, mode os.FileMode) error {
	if exists {
		return writeConfigAtomic(context.Background(), ops, path, original, mode, false)
	}
	if err := ops.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func defaultConfigWriteTemp(dir, pattern string, data []byte, mode os.FileMode) (string, error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("create temp: %w", err)
	}
	name := file.Name()
	success := false
	defer func() {
		if !success {
			_ = file.Close()
			_ = os.Remove(name)
		}
	}()
	if err := file.Chmod(mode); err != nil {
		return "", fmt.Errorf("chmod temp: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		return "", fmt.Errorf("write temp: %w", err)
	}
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("sync temp: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("close temp: %w", err)
	}
	success = true
	return name, nil
}

// syncConfigDir 尽力同步目录项（rename 的持久化）；部分平台不支持目录 Sync，
// 因此忽略错误，不把一次成功的替换变成失败。
func syncConfigDir(dir string) {
	handle, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = handle.Sync()
	_ = handle.Close()
}
