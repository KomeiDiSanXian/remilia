package app

import (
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
// 语义（#452）：
//   - 先执行 ParseConfig（schema/未知字段/枚举等）与 Validate（插件名/ConfigSchema）；
//     校验失败不读写磁盘；
//   - 备份上一份配置到 <Path>.bak（0600，原子替换）；
//   - 通过同目录临时文件（fsync） + rename 替换目标文件，保留原文件权限位；
//   - 目标替换后调用 commit 应用运行期配置；commit 失败、提交前取消或应用失败时
//     用原内容原子回滚目标文件（原文件不存在则删除新文件）；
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
	// Ops 可注入文件操作，仅测试使用。
	Ops ConfigWriteOps
}

// ConfigWriteMeta 是一次配置写入的脱敏元数据。
type ConfigWriteMeta struct {
	ChangedSections    []string
	HotAppliedSections []string
	RestartRequired    []string
	RestartDiagnostics []string
	Changes            []control.ConfigChange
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

	meta := ConfigWriteMeta{
		ChangedSections:    ChangedConfigSections(previous, next),
		HotAppliedSections: HotAppliedConfigSections(previous, next),
		RestartRequired:    RestartRequiredConfigSections(previous, next),
		RestartDiagnostics: RestartRequiredDiagnostics(previous, next),
		Changes:            ConfigYAMLDiff(original, raw),
	}
	meta.Changes = sanitizeConfigChanges(meta.Changes, secrets)

	if err := ctx.Err(); err != nil {
		return meta, fmt.Errorf("config write canceled: %w", err)
	}
	if exists {
		if err := writeConfigAtomic(ctx, ops, backupPath, original, 0o600, true); err != nil {
			if isContextError(err) {
				return meta, fmt.Errorf("config write canceled: %w", err)
			}
			return meta, control.Internalf("config write: %s",
				RedactSecrets("write backup: "+err.Error(), secrets))
		}
	}
	if err := ctx.Err(); err != nil {
		return meta, fmt.Errorf("config write canceled: %w", err)
	}
	if err := writeConfigAtomic(ctx, ops, path, raw, mode, true); err != nil {
		if isContextError(err) {
			return meta, fmt.Errorf("config write canceled: %w", err)
		}
		return meta, control.Internalf("config write: %s",
			RedactSecrets("replace config: "+err.Error(), secrets))
	}
	if err := ctx.Err(); err != nil {
		if rbErr := rollbackConfigFile(ops, path, original, exists, mode); rbErr != nil {
			return meta, control.Internalf("config write canceled but rollback failed: %s; backup at %s",
				RedactSecrets(rbErr.Error(), secrets), backupPath)
		}
		return meta, fmt.Errorf("config write canceled: %w", err)
	}

	if commit != nil {
		if commitErr := commit(previous, next, meta); commitErr != nil {
			if rbErr := rollbackConfigFile(ops, path, original, exists, mode); rbErr != nil {
				return meta, control.Internalf("config write rejected: %s; rollback failed: %s; backup at %s",
					RedactSecrets(commitErr.Error(), secrets),
					RedactSecrets(rbErr.Error(), secrets),
					backupPath)
			}
			if isContextError(commitErr) {
				return meta, fmt.Errorf("config write canceled: %w", commitErr)
			}
			return meta, control.Conflictf("config rejected: apply: %s",
				RedactSecrets(commitErr.Error(), secrets))
		}
	}
	return meta, nil
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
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

func writeConfigAtomic(ctx context.Context, ops ConfigWriteOps, target string, data []byte, mode os.FileMode, ctxHook bool) error {
	if mode == 0 {
		mode = 0o600
	}
	dir := filepath.Dir(target)
	pattern := "." + filepath.Base(target) + ".tmp-*"
	temp, err := ops.WriteTemp(dir, pattern, data, mode)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup && temp != "" {
			_ = ops.Remove(temp)
		}
	}()
	if ops.BeforeRename != nil {
		if err := ops.BeforeRename(temp, target); err != nil {
			return err
		}
	}
	if ctxHook && ops.BeforeRenameCtx != nil {
		if err := ops.BeforeRenameCtx(ctx, temp, target); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := ops.Rename(temp, target); err != nil {
		return err
	}
	cleanup = false
	syncConfigDir(dir)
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
