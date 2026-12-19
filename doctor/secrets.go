package doctor

import (
	"context"
	"strings"
)

// checkSecrets 校验密钥 provider 配置/连通性、引用解析（缺失/过期）与加密密钥就绪。
//
// 离线模式不产生网络副作用：调用方投影的 SecretCheck 只验证本地 env/file 引用、
// 静态 provider 配置与本地加密密钥；外部 provider 连通性标记 skipped 并提示
// 使用 --online。报告不包含任何密钥值。
func (s *session) checkSecrets(ctx context.Context) Check {
	if s.cfg == nil {
		return unknownCheck("config is unavailable; cannot validate secrets")
	}
	if s.in.SecretCheck == nil {
		if !s.cfg.SecretConfigured {
			return skipCheck("no secret references, providers or encryption configured")
		}
		return unknownCheck("secret configuration is present but no secret inspector was provided")
	}
	result := s.in.SecretCheck(ctx, s.in.Online)
	details := map[string]any{
		"online":     s.in.Online,
		"encryption": encryptionDetails(result.Encryption),
	}
	var failures []string
	var pending []string
	var skippedProviders []string
	refRows := make([]any, 0, len(result.Refs))
	for _, ref := range result.Refs {
		row := map[string]any{
			"path":     ref.Path,
			"provider": ref.Provider,
			"name":     ref.Name,
			"local":    ref.Local,
		}
		if ref.Version != "" {
			row["version"] = ref.Version
		}
		switch {
		case ref.Pending:
			row["status"] = "pending"
			pending = append(pending, ref.Path)
		case ref.Error != "":
			row["status"] = "error"
			row["error"] = ref.Error
			failures = append(failures, ref.Path+": "+ref.Error)
		case ref.Resolved:
			row["status"] = "resolved"
		default:
			row["status"] = "unknown"
		}
		refRows = append(refRows, row)
	}
	if len(refRows) > 0 {
		details["refs"] = refRows
	}
	providerRows := make([]any, 0, len(result.Providers))
	for _, p := range result.Providers {
		row := map[string]any{
			"name":       p.Name,
			"local":      p.Local,
			"configured": p.Configured,
		}
		switch {
		case p.Skipped:
			row["status"] = "skipped"
			if p.SkipReason != "" {
				row["reason"] = p.SkipReason
			}
			skippedProviders = append(skippedProviders, p.Name)
		case p.Error != "":
			row["status"] = "error"
			row["error"] = p.Error
			failures = append(failures, "provider "+p.Name+": "+p.Error)
		case p.Checked && p.OK:
			row["status"] = "ok"
		default:
			row["status"] = "unknown"
		}
		providerRows = append(providerRows, row)
	}
	if len(providerRows) > 0 {
		details["providers"] = providerRows
	}
	enc := result.Encryption
	if enc.Enabled {
		switch {
		case enc.Pending && enc.Error == "external secret reference requires online check":
			pending = append(pending, "secrets.encryption.keys")
		case enc.Error != "":
			failures = append(failures, "secrets.encryption: "+enc.Error)
		case !enc.Ready:
			failures = append(failures, "secrets.encryption: encryption keys are not ready")
		}
	}
	if len(failures) > 0 {
		check := failCheck("secret validation failed: %s", strings.Join(failures, "; "))
		check.Hint = "fix the listed secret references/provider configuration; never place secret values in config"
		check.Details = details
		return check
	}
	if len(pending) > 0 || len(skippedProviders) > 0 {
		check := passCheck("secret configuration is valid; %d external check(s) skipped in offline mode", len(pending)+len(skippedProviders))
		check.Hint = "re-run with --online to validate external secret provider connectivity and values"
		details["pending"] = pending
		details["skipped_providers"] = skippedProviders
		check.Details = details
		return check
	}
	if enc.Enabled {
		check := passCheck("secrets ok: %d reference(s), %d provider(s); encryption ready (active_key_id=%s keys=%d)",
			len(result.Refs), len(result.Providers), enc.ActiveKeyID, len(enc.KeyIDs))
		check.Details = details
		return check
	}
	if len(result.Refs) == 0 && len(result.Providers) == 0 {
		return skipCheck("no secret references, providers or encryption configured")
	}
	check := passCheck("secrets ok: %d reference(s), %d provider(s)", len(result.Refs), len(result.Providers))
	check.Details = details
	return check
}

func encryptionDetails(enc SecretEncryptionCheck) map[string]any {
	out := map[string]any{
		"enabled":                enc.Enabled,
		"encrypt_state":          enc.EncryptState,
		"encrypt_audit":          enc.EncryptAudit,
		"encrypt_backups":        enc.EncryptBackups,
		"allow_legacy_plaintext": enc.AllowLegacyPlaintext,
		"ready":                  enc.Ready,
	}
	if enc.ActiveKeyID != "" {
		out["active_key_id"] = enc.ActiveKeyID
	}
	if len(enc.KeyIDs) > 0 {
		out["key_ids"] = append([]string(nil), enc.KeyIDs...)
	}
	if enc.Pending {
		out["pending"] = true
	}
	if enc.Error != "" {
		out["error"] = enc.Error
	}
	return out
}
