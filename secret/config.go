package secret

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// 默认值与边界。
const (
	DefaultTimeout = 5 * time.Second
	MaxTimeout     = 30 * time.Second
	DefaultMaxSize = int64(1 << 20)
	MaxMaxSize     = int64(16 << 20)
)

// Config 是顶层 secrets 配置（schema 只增不改）。
type Config struct {
	// Timeout 是单次 provider 解析/健康检查的超时上限；默认 5s，最大 30s。
	Timeout string `yaml:"timeout"`
	// Providers 声明内置/外部 provider；env 始终可用，file 需要 dir。
	Providers ProvidersConfig `yaml:"providers"`
	// Encryption 是可选静态数据信封加密配置；默认关闭。
	Encryption EncryptionConfig `yaml:"encryption"`
}

// ProvidersConfig 是 provider 配置集合。
type ProvidersConfig struct {
	Env   EnvConfig   `yaml:"env"`
	File  FileConfig  `yaml:"file"`
	Vault VaultConfig `yaml:"vault"`
}

// EnvConfig 是内置环境变量 provider 的可选占位配置。
type EnvConfig struct{}

// FileConfig 是内置文件 provider 配置。
type FileConfig struct {
	// Dir 是密钥文件根目录；引用 name 必须是该目录下相对路径。
	Dir string `yaml:"dir"`
	// MaxBytes 是单个密钥文件上限；默认 1 MiB，最大 16 MiB。
	MaxBytes int64 `yaml:"max_bytes"`
}

// VaultConfig 是 Vault KV v2 / 通用 HTTP JSON provider 配置。
type VaultConfig struct {
	// URL 是 provider 根地址；只允许 https 或回环 http，URL 中禁止 userinfo。
	URL string `yaml:"url"`
	// Token 是 X-Vault-Token 认证值；支持 ${ENV} 与 secret 引用；不写入日志/错误。
	Token string `yaml:"token"`
	// HealthPath 是可选的健康检查路径（如 /v1/sys/health?standbyok=true）；空则探测根地址。
	HealthPath string `yaml:"health_path"`
	// MaxBytes 是响应读取上限；默认 1 MiB，最大 16 MiB。
	MaxBytes int64 `yaml:"max_bytes"`
}

// EncryptionConfig 是可选信封加密配置（默认关闭）。
type EncryptionConfig struct {
	Enabled     bool   `yaml:"enabled"`
	ActiveKeyID string `yaml:"active_key_id"`
	// Keys 是候选密钥；轮换期间保留旧 key id 以解密历史数据。
	Keys []EncryptionKeyConfig `yaml:"keys"`
	// EncryptState/EncryptAudit/EncryptBackups 为空时默认 true（仅在 Enabled 时生效）。
	EncryptState   *bool `yaml:"encrypt_state"`
	EncryptAudit   *bool `yaml:"encrypt_audit"`
	EncryptBackups *bool `yaml:"encrypt_backups"`
	// AllowLegacyPlaintext 为空时默认 true：可读取未加密的历史记录；新写入始终加密。
	AllowLegacyPlaintext *bool `yaml:"allow_legacy_plaintext"`
}

// EncryptionKeyConfig 是一把命中 key id 的密钥（base64/hex 原文或 secret 引用）。
type EncryptionKeyConfig struct {
	ID  string `yaml:"id"`
	Key string `yaml:"key"`
}

// EncryptsState 报告启用加密时是否保护状态存储。
func (c EncryptionConfig) EncryptsState() bool { return boolDefault(c.EncryptState, true) }

// EncryptsAudit 报告启用加密时是否保护审计记录。
func (c EncryptionConfig) EncryptsAudit() bool { return boolDefault(c.EncryptAudit, true) }

// EncryptsBackups 报告启用加密时是否保护备份记录。
func (c EncryptionConfig) EncryptsBackups() bool { return boolDefault(c.EncryptBackups, true) }

// AllowsLegacyPlaintext 报告是否接受未加密历史数据。
func (c EncryptionConfig) AllowsLegacyPlaintext() bool {
	return boolDefault(c.AllowLegacyPlaintext, true)
}

func boolDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

// TimeoutDuration 解析全局 provider 超时；空值返回默认值。
func (c Config) TimeoutDuration() (time.Duration, error) {
	raw := strings.TrimSpace(c.Timeout)
	if raw == "" {
		return DefaultTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: timeout: invalid duration", ErrInvalidProviderConfig)
	}
	if d <= 0 || d > MaxTimeout {
		return 0, fmt.Errorf("%w: timeout must be in (0, %s]", ErrInvalidProviderConfig, MaxTimeout)
	}
	return d, nil
}

// ValidateProviders 校验 provider 块的静态配置；不访问网络或文件内容。
func (c Config) ValidateProviders() error {
	if _, err := c.TimeoutDuration(); err != nil {
		return err
	}
	file := c.Providers.File
	if file.MaxBytes < 0 {
		return fmt.Errorf("%w: providers.file.max_bytes must be >= 0", ErrInvalidProviderConfig)
	}
	if file.MaxBytes > MaxMaxSize {
		return fmt.Errorf("%w: providers.file.max_bytes must be <= %d", ErrInvalidProviderConfig, MaxMaxSize)
	}
	if file.Dir != "" {
		// 仅静态检查：目录是否存在由 doctor/解析阶段检查。
		if strings.TrimSpace(file.Dir) == "" {
			return fmt.Errorf("%w: providers.file.dir must not be whitespace", ErrInvalidProviderConfig)
		}
	}
	vault := c.Providers.Vault
	if vault.MaxBytes < 0 || vault.MaxBytes > MaxMaxSize {
		return fmt.Errorf("%w: providers.vault.max_bytes must be in [0, %d]", ErrInvalidProviderConfig, MaxMaxSize)
	}
	if strings.TrimSpace(vault.URL) != "" {
		if err := validateProviderURL(vault.URL); err != nil {
			return fmt.Errorf("%w: providers.vault.url: %v", ErrInvalidProviderConfig, err)
		}
	}
	if hp := strings.TrimSpace(vault.HealthPath); hp != "" && !strings.HasPrefix(hp, "/") {
		return fmt.Errorf("%w: providers.vault.health_path must start with '/'", ErrInvalidProviderConfig)
	}
	return nil
}

func validateProviderURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return errors.New("invalid url")
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return errors.New("scheme and host are required")
	}
	if parsed.User != nil {
		return errors.New("url must not embed credentials; use token")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return nil
	case "http":
		host := parsed.Hostname()
		if strings.EqualFold(host, "localhost") {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return errors.New("http is only allowed for loopback hosts")
	default:
		return fmt.Errorf("unsupported scheme %q", parsed.Scheme)
	}
}

func positiveBytesLimit(value int64) (int64, error) {
	if value == 0 {
		return DefaultMaxSize, nil
	}
	if value < 0 || value > MaxMaxSize {
		return 0, fmt.Errorf("%w: max_bytes must be in [0, %d]", ErrInvalidProviderConfig, MaxMaxSize)
	}
	return value, nil
}

// 编译期确保 filepath 在 Windows 上仍可用于相对路径校验。
var _ = filepath.Separator
