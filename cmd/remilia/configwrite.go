package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// WriteConfig 实现 control.Config.ConfigWrite（#452）：校验、原子持久化配置
// 文件（临时文件 + fsync + rename，保留备份并在失败时回滚），然后通过现有
// 热加载路径应用可热加载子集并报告需要重启的段。
//
// 整个写入持有 applyMu，与轮询监听、ReloadNow 及并发写入串行化；校验失败或
// 应用失败都不会改变磁盘文件与运行期配置。
func (r *configReloader) WriteConfig(ctx context.Context, raw []byte) (control.ConfigWriteResult, error) {
	if r == nil {
		return control.ConfigWriteResult{}, control.Internalf("config writer is not available")
	}
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	r.mu.Lock()
	current := r.current
	r.mu.Unlock()

	store := &app.ConfigFileStore{
		Path:  r.path,
		Parse: r.parse,
	}
	if r.writeOps != nil {
		store.Ops = *r.writeOps
	}
	if r.validate != nil || r.writeValidate != nil {
		store.Validate = func(next *Config) error {
			if r.validate != nil {
				if err := r.validate(next); err != nil {
					return err
				}
			}
			if r.writeValidate != nil {
				if err := r.writeValidate(next); err != nil {
					return err
				}
			}
			return nil
		}
	}

	meta, err := store.Write(ctx, raw, current, func(previous, next *Config, meta app.ConfigWriteMeta) error {
		r.mu.Lock()
		applied := r.lastApplied
		r.mu.Unlock()
		if applied == nil || !bytes.Equal(raw, applied) {
			rollback, applyErr := r.applyRuntime(previous, next)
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
		r.accept(raw, next, append([]string(nil), meta.RestartRequired...), append([]string(nil), meta.RestartDiagnostics...))
		return nil
	})
	if err != nil {
		// ConfigFileStore 已按新旧配置敏感值脱敏；这里再用解析后的密钥值兜底。
		text := err.Error()
		var values []string
		if current != nil {
			values = append(values, current.SecretValues()...)
		}
		if redacted := secret.Redact(text, values...); redacted != text {
			err = errors.New(redacted)
		}
	}

	result := control.ConfigWriteResult{
		ChangedSections:    append([]string(nil), meta.ChangedSections...),
		AppliedSections:    append([]string(nil), meta.HotAppliedSections...),
		RestartRequired:    append([]string(nil), meta.RestartRequired...),
		RestartDiagnostics: append([]string(nil), meta.RestartDiagnostics...),
		Changes:            append([]control.ConfigChange(nil), meta.Changes...),
		Status:             r.Health(),
	}
	if err != nil {
		return result, err
	}
	result.Persisted = true
	result.Applied = true
	result.Status = r.Health()
	return result, nil
}
