package app

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/secret"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

// SecretRefStatus 是单条密钥引用的诊断状态（不含值）。
type SecretRefStatus struct {
	Path     string `json:"path"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
	Local    bool   `json:"local"`
	Resolved bool   `json:"resolved"`
	Pending  bool   `json:"pending,omitempty"`
	Error    string `json:"error,omitempty"`
}

// SecretProviderStatus 是 provider 连通性/配置诊断状态。
type SecretProviderStatus struct {
	Name       string `json:"name"`
	Local      bool   `json:"local"`
	Configured bool   `json:"configured"`
	Checked    bool   `json:"checked"`
	OK         bool   `json:"ok"`
	Skipped    bool   `json:"skipped,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
	Error      string `json:"error,omitempty"`
}

// EncryptionStatus 是信封加密配置/密钥就绪状态（不含密钥材料）。
type EncryptionStatus struct {
	Enabled              bool     `json:"enabled"`
	ActiveKeyID          string   `json:"active_key_id,omitempty"`
	KeyIDs               []string `json:"key_ids,omitempty"`
	EncryptState         bool     `json:"encrypt_state"`
	EncryptAudit         bool     `json:"encrypt_audit"`
	EncryptBackups       bool     `json:"encrypt_backups"`
	AllowLegacyPlaintext bool     `json:"allow_legacy_plaintext"`
	Ready                bool     `json:"ready"`
	Pending              bool     `json:"pending,omitempty"`
	Error                string   `json:"error,omitempty"`
}

// SecretStatusReport 是 doctor 使用的密钥/加密诊断投影。
type SecretStatusReport struct {
	Refs       []SecretRefStatus      `json:"refs,omitempty"`
	Providers  []SecretProviderStatus `json:"providers,omitempty"`
	Encryption EncryptionStatus       `json:"encryption"`
}

// SecretStatus 在给定网络策略下检查密钥引用、provider 配置/连通性与加密密钥就绪。
//
// online=false 时不调用任何外部 provider（无网络副作用），但仍验证本地 env/file
// 引用缺失/过期与静态配置；online=true 时按配置超时执行外部解析与健康检查。
func (c *Config) SecretStatus(ctx context.Context, online bool) SecretStatusReport {
	if c == nil {
		return SecretStatusReport{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var report SecretStatusReport
	enc := c.Secrets.Encryption
	report.Encryption = EncryptionStatus{
		Enabled:              enc.Enabled,
		ActiveKeyID:          c.effectiveActiveKeyID(),
		EncryptState:         enc.EncryptsState(),
		EncryptAudit:         enc.EncryptsAudit(),
		EncryptBackups:       enc.EncryptsBackups(),
		AllowLegacyPlaintext: enc.AllowsLegacyPlaintext(),
	}
	resolver, err := secret.NewResolver(c.Secrets, secret.ResolverOptions{Offline: !online})
	if err != nil {
		report.Encryption.Error = secret.Redact(err.Error(), c.SecretValues()...)
		return report
	}
	resolvedByPath := make(map[string]string)
	referenced := make(map[string]bool)
	refs := c.SecretRefs()
	for _, info := range refs {
		referenced[info.Provider] = true
		row := SecretRefStatus{
			Path:     info.Path,
			Provider: info.Provider,
			Name:     info.Name,
			Version:  info.Version,
			Local:    resolver.IsLocal(info.Provider),
		}
		if !online && !row.Local {
			row.Pending = true
			report.Refs = append(report.Refs, row)
			continue
		}
		ref := secret.Ref{Provider: info.Provider, Name: info.Name, Version: info.Version}
		value, resolveErr := resolver.ResolveRef(ctx, ref)
		if resolveErr != nil {
			row.Error = secret.Redact(resolveErr.Error(), c.SecretValues()...)
		} else {
			row.Resolved = true
			resolvedByPath[info.Path] = value.Value
		}
		report.Refs = append(report.Refs, row)
	}
	// provider 检查：包含被引用的 provider 与显式配置的 provider。
	providerNames := map[string]bool{"env": true}
	if strings.TrimSpace(c.Secrets.Providers.File.Dir) != "" || referenced["file"] {
		providerNames["file"] = true
	}
	if strings.TrimSpace(c.Secrets.Providers.Vault.URL) != "" || referenced["vault"] {
		providerNames["vault"] = true
	}
	names := make([]string, 0, len(providerNames))
	for name := range providerNames {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		row := SecretProviderStatus{Name: name, Local: resolver.IsLocal(name), Configured: true}
		if !online && !row.Local {
			row.Skipped = true
			row.SkipReason = "offline mode: external provider connectivity is not checked"
		} else {
			checkErr := resolver.CheckProvider(ctx, name)
			row.Checked = true
			row.OK = checkErr == nil
			if checkErr != nil {
				row.Error = secret.Redact(checkErr.Error(), c.SecretValues()...)
			}
		}
		report.Providers = append(report.Providers, row)
	}
	// 加密密钥就绪：解析本地/在线密钥引用后尝试解码；不暴露密钥文本。
	seen := make(map[string]struct{}, len(enc.Keys))
	var problems []string
	pending := false
	allDecoded := true
	for i, key := range enc.Keys {
		id := strings.TrimSpace(key.ID)
		report.Encryption.KeyIDs = append(report.Encryption.KeyIDs, id)
		if id == "" {
			problems = append(problems, "encryption key id is required")
			allDecoded = false
			continue
		}
		if _, dup := seen[id]; dup {
			problems = append(problems, "duplicate encryption key id "+id)
			allDecoded = false
			continue
		}
		seen[id] = struct{}{}
		path := "secrets.encryption.keys[" + itoa(i) + "].key"
		material := strings.TrimSpace(key.Key)
		if secret.IsRefCandidate(material) {
			if value, ok := resolvedByPath[path]; ok {
				material = strings.TrimSpace(value)
			} else {
				pending = true
				allDecoded = false
				continue
			}
		}
		if material == "" {
			problems = append(problems, path+": key is required")
			allDecoded = false
			continue
		}
		if _, err := envelope.DecodeKey(material); err != nil {
			problems = append(problems, path+": "+err.Error())
			allDecoded = false
		}
	}
	if enc.Enabled {
		active := c.effectiveActiveKeyID()
		if active == "" {
			problems = append(problems, "secrets.encryption.active_key_id is required")
		} else if _, ok := seen[active]; !ok {
			problems = append(problems, "secrets.encryption.active_key_id is not present in keys")
		}
		if len(enc.Keys) == 0 {
			problems = append(problems, "secrets.encryption.enabled requires at least one encryption key")
		}
		report.Encryption.Pending = pending
		if len(problems) > 0 {
			report.Encryption.Error = secret.Redact(strings.Join(problems, "; "), c.SecretValues()...)
		} else if pending {
			report.Encryption.Error = "external secret reference requires online check"
		} else {
			report.Encryption.Ready = allDecoded
		}
	} else if len(problems) > 0 {
		report.Encryption.Error = secret.Redact(strings.Join(problems, "; "), c.SecretValues()...)
	}
	return report
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// ErrSecretsNotConfigured 用于报告无密钥配置的辅助哨兵。
var ErrSecretsNotConfigured = errors.New("config: secrets are not configured")

// CheckSecretsConfigured 报告配置中是否存在密钥引用、provider 或加密设置。
//
// secrets.timeout 只是调优参数：只设置 timeout 不应让 doctor 追加 secrets 检查，
// 否则默认配置示例也会出现空的 secrets 行，违背 SECRETS.md 的说明。
func (c *Config) CheckSecretsConfigured() error {
	if c == nil {
		return ErrSecretsNotConfigured
	}
	if len(c.SecretRefs()) > 0 || c.Secrets.Encryption.Enabled ||
		c.Secrets.Providers.File.Dir != "" || c.Secrets.Providers.Vault.URL != "" ||
		c.Secrets.Providers.Vault.Token != "" {
		return nil
	}
	return ErrSecretsNotConfigured
}
