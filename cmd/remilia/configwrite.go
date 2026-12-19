package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

func classificationFromWriteMeta(meta app.ConfigWriteMeta) app.ConfigChangeClassification {
	return app.ConfigChangeClassification{
		ChangedSections:        append([]string(nil), meta.ChangedSections...),
		AppliedSections:        append([]string(nil), meta.HotAppliedSections...),
		RestartRequired:        append([]string(nil), meta.RestartRequired...),
		RestartDiagnostics:     append([]string(nil), meta.RestartDiagnostics...),
		AppliedPlugins:         append([]string(nil), meta.AppliedPlugins...),
		RestartRequiredPlugins: append([]string(nil), meta.RestartRequiredPlugins...),
	}
}

func (r *configReloader) newConfigStore(expectedRevision string) *app.ConfigFileStore {
	store := &app.ConfigFileStore{
		Path:             r.path,
		Parse:            r.parse,
		Validate:         r.validateForWrite,
		Classify:         r.classifyChanges,
		ExpectedRevision: strings.TrimSpace(expectedRevision),
	}
	if r.validate == nil && r.writeValidate == nil {
		store.Validate = nil
	}
	if r.writeOps != nil {
		store.Ops = *r.writeOps
	}
	return store
}

// WriteConfig 实现 control.Config.ConfigWrite（#452）：校验、原子持久化配置
// 文件（临时文件 + fsync + rename，保留备份并在失败时回滚），然后通过现有
// 热加载路径应用可热加载子集并报告需要重启的段。
//
// 整个写入持有 applyMu，与轮询监听、ReloadNow 及并发写入串行化；校验失败或
// 应用失败都不会改变磁盘文件与运行期配置。
func (r *configReloader) WriteConfig(ctx context.Context, raw []byte) (control.ConfigWriteResult, error) {
	return r.WriteConfigConditional(ctx, raw, "")
}

// WriteConfigConditional 是带 If-Match 修订校验的配置写入（#555）。
func (r *configReloader) WriteConfigConditional(ctx context.Context, raw []byte, expectedRevision string) (control.ConfigWriteResult, error) {
	if r == nil {
		return control.ConfigWriteResult{}, control.Internalf("config writer is not available")
	}
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	current := r.current
	r.mu.Unlock()

	store := r.newConfigStore(expectedRevision)
	meta, err := store.Write(ctx, raw, current, func(previous, next *Config, meta app.ConfigWriteMeta) error {
		r.mu.Lock()
		applied := r.lastApplied
		r.mu.Unlock()
		if applied == nil || !bytes.Equal(raw, applied) {
			rollback, applyErr := r.applyRuntime(ctx, previous, next)
			if applyErr != nil {
				return applyErr
			}
			if r.applyConfig != nil {
				if applyErr := r.applyConfig(previous, next); applyErr != nil {
					if rbErr := runRollback(rollback); rbErr != nil {
						return fmt.Errorf("apply secrets: %w (rollback failed: %v)", applyErr, rbErr)
					}
					return applyErr
				}
			}
		}
		r.mu.Lock()
		r.lastAttempt = time.Now().UTC()
		r.readError = ""
		r.mu.Unlock()
		r.accept(raw, next, classificationFromWriteMeta(meta))
		return nil
	})
	if err != nil {
		// ConfigFileStore 已按新旧配置敏感值脱敏；这里再用当前配置密钥值兜底。
		text := err.Error()
		secrets := append([]string(nil), app.CollectConfigSecrets(current)...)
		if current != nil {
			secrets = append(secrets, current.SecretValues()...)
		}
		secrets = append(secrets, app.CollectConfigSecretsFromYAML(raw)...)
		if redacted := secret.Redact(text, secrets...); redacted != text {
			err = errors.New(redacted)
		}
	}

	result := control.ConfigWriteResult{
		ChangedSections:        append([]string(nil), meta.ChangedSections...),
		AppliedSections:        append([]string(nil), meta.HotAppliedSections...),
		AppliedPlugins:         append([]string(nil), meta.AppliedPlugins...),
		RestartRequired:        append([]string(nil), meta.RestartRequired...),
		RestartRequiredPlugins: append([]string(nil), meta.RestartRequiredPlugins...),
		RestartDiagnostics:     append([]string(nil), meta.RestartDiagnostics...),
		Changes:                append([]control.ConfigChange(nil), meta.Changes...),
		Status:                 r.Health(),
	}
	if err != nil {
		return result, err
	}
	result.Persisted = true
	result.Applied = true
	result.Revision = app.ConfigRevision(raw)
	result.Status = r.Health()
	return result, nil
}

// ReadConfig 实现 control.Config.ConfigRead（#555）：返回脱敏磁盘快照、摘要、
// secret-ref 元数据与最近重载状态；不触达/修改运行期配置。
func (r *configReloader) ReadConfig(ctx context.Context) (control.ConfigReadResult, error) {
	if r == nil {
		return control.ConfigReadResult{}, control.Internalf("config reader is not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return control.ConfigReadResult{}, err
	}
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return control.ConfigReadResult{}, err
	}
	r.mu.Lock()
	current := r.current
	r.mu.Unlock()
	raw, err := r.readFile(r.path)
	if err != nil {
		secrets := app.CollectConfigSecrets(current)
		return control.ConfigReadResult{}, control.Internalf("config read: %s",
			secret.Redact(err.Error(), secrets...))
	}
	secrets := app.CollectAllConfigSecrets(raw, current)
	result := control.ConfigReadResult{
		Revision:   app.ConfigRevision(raw),
		SecretRefs: secretRefViews(current),
		Status:     r.Health(),
	}
	yamlText, redactErr := app.RedactConfigYAML(raw, current.SecretValues()...)
	if redactErr != nil {
		result.ParseError = secret.Redact(redactErr.Error(), secrets...)
	} else {
		result.ConfigYAML = yamlText
	}
	status := result.Status
	result.AppliedSections = append([]string(nil), status.AppliedSections...)
	result.AppliedPlugins = append([]string(nil), status.AppliedPlugins...)
	result.RestartRequired = append([]string(nil), status.RestartRequired...)
	result.RestartRequiredPlugins = append([]string(nil), status.RestartRequiredPlugins...)
	result.RestartDiagnostics = append([]string(nil), status.RestartDiagnostics...)
	if rev, ok := app.ReadConfigBackupRevision(r.path); ok {
		result.BackupAvailable = true
		result.BackupRevision = rev
	}
	return result, nil
}

func secretRefViews(cfg *Config) []control.ConfigSecretRef {
	refs := app.ConfigSecretRefViews(cfg)
	if len(refs) == 0 {
		return nil
	}
	out := make([]control.ConfigSecretRef, 0, len(refs))
	for _, ref := range refs {
		out = append(out, control.ConfigSecretRef{
			Path: ref.Path, Provider: ref.Provider, Name: ref.Name, Version: ref.Version,
			Resolved: ref.Resolved, Pending: ref.Pending, Local: ref.Local,
		})
	}
	return out
}

// ValidateConfig 实现 control.Config.ConfigValidate（#555）：完整解析/校验并
// 计算与当前持久化/已应用配置的差异与重启分类，不持久化、不触达运行期。
func (r *configReloader) ValidateConfig(ctx context.Context, raw []byte, expectedRevision string) (control.ConfigValidateResult, error) {
	if r == nil {
		return control.ConfigValidateResult{}, control.Internalf("config validator is not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return control.ConfigValidateResult{}, err
	}
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return control.ConfigValidateResult{}, err
	}
	r.mu.Lock()
	current := r.current
	r.mu.Unlock()
	currentRaw, err := r.readFile(r.path)
	if err != nil {
		secrets := app.CollectConfigSecrets(current)
		return control.ConfigValidateResult{}, control.Internalf("config validate: %s",
			secret.Redact(err.Error(), secrets...))
	}
	revision := app.ConfigRevision(currentRaw)
	expectedRevision = strings.TrimSpace(expectedRevision)
	if expectedRevision != "" && expectedRevision != "*" && expectedRevision != revision {
		return control.ConfigValidateResult{Revision: revision},
			control.RevisionConflictf("expected revision %s, current %s", expectedRevision, revision)
	}
	if expectedRevision == "*" && len(currentRaw) == 0 {
		return control.ConfigValidateResult{Revision: revision},
			control.RevisionConflictf("configuration is empty")
	}

	secrets := app.CollectAllConfigSecrets(raw, current)
	secrets = append(secrets, app.CollectConfigSecretsFromYAML(currentRaw)...)
	next, err := r.parse(raw)
	if err != nil {
		return control.ConfigValidateResult{Revision: revision},
			control.Conflictf("config rejected: %s", secret.Redact(err.Error(), secrets...))
	}
	if err := r.validateForWrite(next); err != nil {
		secrets = append(secrets, app.CollectConfigSecrets(next)...)
		secrets = append(secrets, next.SecretValues()...)
		return control.ConfigValidateResult{Revision: revision},
			control.Conflictf("config rejected: %s", secret.Redact(err.Error(), secrets...))
	}
	if err := ctx.Err(); err != nil {
		return control.ConfigValidateResult{Revision: revision}, err
	}
	classification := r.classifyChanges(current, next)
	changes := app.SanitizeConfigChanges(app.ConfigYAMLDiff(currentRaw, raw), secrets)
	return control.ConfigValidateResult{
		Valid:                  true,
		Revision:               revision,
		ChangedSections:        append([]string(nil), classification.ChangedSections...),
		AppliedSections:        append([]string(nil), classification.AppliedSections...),
		AppliedPlugins:         append([]string(nil), classification.AppliedPlugins...),
		RestartRequired:        append([]string(nil), classification.RestartRequired...),
		RestartRequiredPlugins: append([]string(nil), classification.RestartRequiredPlugins...),
		RestartDiagnostics:     append([]string(nil), classification.RestartDiagnostics...),
		Changes:                changes,
	}, nil
}

// RollbackConfig 实现 control.Config.ConfigRollback（#555）：校验并原子恢复
// <config>.bak，随后通过同一热加载路径应用并记录审计/健康状态。
func (r *configReloader) RollbackConfig(ctx context.Context, expectedRevision string) (control.ConfigRollbackResult, error) {
	if r == nil {
		return control.ConfigRollbackResult{}, control.Internalf("config rollback is not available")
	}
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	current := r.current
	r.mu.Unlock()

	store := r.newConfigStore(expectedRevision)
	meta, err := store.Rollback(ctx, current, func(previous, next *Config, raw []byte, meta app.ConfigWriteMeta) error {
		r.mu.Lock()
		applied := r.lastApplied
		r.mu.Unlock()
		if applied == nil || !bytes.Equal(raw, applied) {
			if applyErr := r.applyChanges(ctx, previous, next); applyErr != nil {
				return applyErr
			}
		}
		r.mu.Lock()
		r.lastAttempt = time.Now().UTC()
		r.readError = ""
		r.mu.Unlock()
		r.accept(raw, next, classificationFromWriteMeta(meta))
		return nil
	})
	if err != nil {
		text := err.Error()
		secrets := append([]string(nil), app.CollectConfigSecrets(current)...)
		if current != nil {
			secrets = append(secrets, current.SecretValues()...)
		}
		if redacted := secret.Redact(text, secrets...); redacted != text {
			err = errors.New(redacted)
		}
	}
	writeResult := control.ConfigWriteResult{
		ChangedSections:        append([]string(nil), meta.ChangedSections...),
		AppliedSections:        append([]string(nil), meta.HotAppliedSections...),
		AppliedPlugins:         append([]string(nil), meta.AppliedPlugins...),
		RestartRequired:        append([]string(nil), meta.RestartRequired...),
		RestartRequiredPlugins: append([]string(nil), meta.RestartRequiredPlugins...),
		RestartDiagnostics:     append([]string(nil), meta.RestartDiagnostics...),
		Changes:                append([]control.ConfigChange(nil), meta.Changes...),
		Revision:               meta.Revision,
		Status:                 r.Health(),
	}
	result := control.ConfigRollbackResult{
		ConfigWriteResult: writeResult,
		PreviousRevision:  meta.PreviousRevision,
	}
	if err != nil {
		return result, err
	}
	result.Persisted = true
	result.Applied = true
	result.Status = r.Health()
	return result, nil
}
