// Package pkgmgr 提供 v2 外部插件的包管理与注册表索引（#427）。
//
// 包管理器复用 #239 的 plugin.lock / ed25519 签名 / 信任策略：安装、更新、
// 回滚与移除都通过事务日志原子提交，任何校验或写入失败都保留既有制品、
// 配置与 lockfile。注册表索引是版本化 JSON（schema=1），支持私有本地目录与
// HTTPS 源；凭据只从环境变量读取，错误与审计不包含密钥值。
package pkgmgr

import (
	"errors"
	"fmt"
	"strings"
	"time"

	core "github.com/KomeiDiSanXian/remilia/v2/plugin/core"
)

// 默认配置值。
const (
	// DefaultInstallDir 是外部插件活动制品的默认目录（位于 gitignore 的 data/ 下）。
	DefaultInstallDir = "data/v2/plugins"
	// DefaultStateDir 是包管理器元数据、备份与事务日志的默认目录。
	DefaultStateDir = "data/v2/plugins/.state"
	// DefaultChannel 是默认发布通道。
	DefaultChannel = "stable"
	// DefaultRetries 是传输失败后的默认额外重试次数（配置示例推荐 2）。
	DefaultRetries = 0
	// DefaultTimeout 是单次 HTTP 请求超时。
	DefaultTimeout = 15 * time.Second
	// DefaultMaxIndexBytes 是注册表索引的最大字节数。
	DefaultMaxIndexBytes int64 = 2 << 20
	// DefaultMaxArtifactBytes 是下载制品（含归档）的最大字节数。
	DefaultMaxArtifactBytes int64 = 50 << 20
	// DefaultMaxExtractBytes 是解压后读取内容的最大累计字节数。
	DefaultMaxExtractBytes int64 = 100 << 20
	// DefaultMaxExtractFiles 是归档中允许的最大条目数。
	DefaultMaxExtractFiles = 64
)

// 配置上限，防止异常配置导致无界内存/磁盘消耗。
const (
	maxRetries          = 5
	maxTimeout          = 5 * time.Minute
	maxIndexBytesLimit  = 16 << 20
	maxArtifactLimit    = 512 << 20
	maxExtractFilesMax  = 10000
	maxHistorySnapshots = 3
)

// ErrNoSources 表示需要访问注册表的操作没有配置任何源。
var ErrNoSources = errors.New("plugin pkgmgr: no registry sources configured (plugins.registry.sources)")

// Config 是 plugins.registry 的配置 schema。
type Config struct {
	// Sources 按顺序声明注册表源；同名源被拒绝。
	Sources []SourceConfig `yaml:"sources"`
	// InstallDir 是活动 .wasm 与 manifest 副本的目录；相对进程工作目录。
	InstallDir string `yaml:"install_dir"`
	// StateDir 保存已安装元数据、回滚备份、事务日志与审计日志。
	StateDir string `yaml:"state_dir"`
	// Channel 是默认发布通道：stable | rc | beta。
	Channel string `yaml:"channel"`
	// AllowPrerelease 覆盖 channel 的预发布限制。
	AllowPrerelease bool `yaml:"allow_prerelease"`
	// AllowDowngrade 允许安装/更新到更低版本（默认拒绝）。
	AllowDowngrade bool `yaml:"allow_downgrade"`
	// Retries 是传输失败后的额外重试次数（0..5）。
	Retries int `yaml:"retries"`
	// Timeout 是单次 HTTP 请求超时（Go duration 字符串）。
	Timeout string `yaml:"timeout"`
	// MaxIndexBytes 限制索引文件大小。
	MaxIndexBytes int64 `yaml:"max_index_bytes"`
	// MaxArtifactBytes 限制下载制品大小。
	MaxArtifactBytes int64 `yaml:"max_artifact_bytes"`
	// MaxExtractBytes 限制归档解压读取的累计字节数。
	MaxExtractBytes int64 `yaml:"max_extract_bytes"`
	// MaxExtractFiles 限制归档条目数。
	MaxExtractFiles int `yaml:"max_extract_files"`
}

// SourceConfig 是一个注册表源。
//
// type=directory 使用 path（目录或 index.json 文件），type=https 使用 url。
// token_env 指定持有 Bearer token 的环境变量名，token 仅发送到源 URL 同源
// HTTPS 地址且不会写入日志/错误；ca_file 用于私有 CA/自签证书（PEM）。
type SourceConfig struct {
	Name     string `yaml:"name"`
	Type     string `yaml:"type"`
	Path     string `yaml:"path"`
	URL      string `yaml:"url"`
	TokenEnv string `yaml:"token_env"`
	CAFile   string `yaml:"ca_file"`
}

// WithDefaults 返回填好默认值的配置副本，不改变接收者。
func (c Config) WithDefaults() Config {
	out := c
	out.InstallDir = strings.TrimSpace(out.InstallDir)
	if out.InstallDir == "" {
		out.InstallDir = DefaultInstallDir
	}
	out.StateDir = strings.TrimSpace(out.StateDir)
	if out.StateDir == "" {
		out.StateDir = DefaultStateDir
	}
	out.Channel = strings.ToLower(strings.TrimSpace(out.Channel))
	if out.Channel == "" {
		out.Channel = DefaultChannel
	}
	out.Timeout = strings.TrimSpace(out.Timeout)
	if out.Timeout == "" {
		out.Timeout = DefaultTimeout.String()
	}
	if out.MaxIndexBytes == 0 {
		out.MaxIndexBytes = DefaultMaxIndexBytes
	}
	if out.MaxArtifactBytes == 0 {
		out.MaxArtifactBytes = DefaultMaxArtifactBytes
	}
	if out.MaxExtractBytes == 0 {
		out.MaxExtractBytes = DefaultMaxExtractBytes
	}
	if out.MaxExtractFiles == 0 {
		out.MaxExtractFiles = DefaultMaxExtractFiles
	}
	if out.Sources != nil {
		sources := make([]SourceConfig, len(out.Sources))
		for i, source := range out.Sources {
			source.Name = strings.TrimSpace(source.Name)
			source.Type = strings.ToLower(strings.TrimSpace(source.Type))
			source.Path = strings.TrimSpace(source.Path)
			source.URL = strings.TrimSpace(source.URL)
			source.TokenEnv = strings.TrimSpace(source.TokenEnv)
			source.CAFile = strings.TrimSpace(source.CAFile)
			sources[i] = source
		}
		out.Sources = sources
	}
	return out
}

// Configured 报告是否声明了任何注册表源。
func (c Config) Configured() bool { return len(c.Sources) > 0 }

// Validate 校验配置枚举、上下界与源定义；零值配置合法（表示未启用注册表）。
func (c Config) Validate() error {
	channel := strings.ToLower(strings.TrimSpace(c.Channel))
	switch channel {
	case "", "stable", "rc", "beta":
	default:
		return fmt.Errorf("plugin pkgmgr: plugins.registry.channel must be stable|rc|beta, got %q", c.Channel)
	}
	if c.Retries < 0 || c.Retries > maxRetries {
		return fmt.Errorf("plugin pkgmgr: plugins.registry.retries must be between 0 and %d, got %d", maxRetries, c.Retries)
	}
	if raw := strings.TrimSpace(c.Timeout); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("plugin pkgmgr: plugins.registry.timeout: %w", err)
		}
		if d <= 0 || d > maxTimeout {
			return fmt.Errorf("plugin pkgmgr: plugins.registry.timeout must be > 0 and <= %s, got %s", maxTimeout, raw)
		}
	}
	for key, value := range map[string]int64{
		"plugins.registry.max_index_bytes":    c.MaxIndexBytes,
		"plugins.registry.max_artifact_bytes": c.MaxArtifactBytes,
		"plugins.registry.max_extract_bytes":  c.MaxExtractBytes,
	} {
		if value < 0 {
			return fmt.Errorf("plugin pkgmgr: %s must be >= 0", key)
		}
	}
	if c.MaxIndexBytes > maxIndexBytesLimit {
		return fmt.Errorf("plugin pkgmgr: plugins.registry.max_index_bytes must be <= %d", maxIndexBytesLimit)
	}
	if c.MaxArtifactBytes > maxArtifactLimit {
		return fmt.Errorf("plugin pkgmgr: plugins.registry.max_artifact_bytes must be <= %d", maxArtifactLimit)
	}
	if c.MaxExtractBytes > maxArtifactLimit {
		return fmt.Errorf("plugin pkgmgr: plugins.registry.max_extract_bytes must be <= %d", maxArtifactLimit)
	}
	if c.MaxExtractFiles < 0 {
		return fmt.Errorf("plugin pkgmgr: plugins.registry.max_extract_files must be >= 0")
	}
	if c.MaxExtractFiles > maxExtractFilesMax {
		return fmt.Errorf("plugin pkgmgr: plugins.registry.max_extract_files must be <= %d", maxExtractFilesMax)
	}
	seen := make(map[string]struct{}, len(c.Sources))
	for i, source := range c.Sources {
		if err := source.validate(); err != nil {
			return fmt.Errorf("plugin pkgmgr: plugins.registry.sources[%d]: %w", i, err)
		}
		name := strings.TrimSpace(source.Name)
		if _, dup := seen[name]; dup {
			return fmt.Errorf("plugin pkgmgr: plugins.registry.sources: duplicate source name %q", name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

func (s SourceConfig) validate() error {
	name := strings.TrimSpace(s.Name)
	if name == "" {
		return errors.New("name is required")
	}
	if err := core.ValidateIdentifier(name); err != nil {
		return fmt.Errorf("name %q: %w", name, err)
	}
	switch strings.ToLower(strings.TrimSpace(s.Type)) {
	case "directory":
		if strings.TrimSpace(s.Path) == "" {
			return errors.New("type directory requires path")
		}
		if strings.TrimSpace(s.URL) != "" {
			return errors.New("type directory does not accept url")
		}
		if strings.Contains(strings.TrimSpace(s.Path), "://") {
			return fmt.Errorf("unsupported scheme in directory path %q (use type https for URLs)", s.Path)
		}
		if strings.TrimSpace(s.TokenEnv) != "" {
			return errors.New("type directory does not accept token_env")
		}
		if strings.TrimSpace(s.CAFile) != "" {
			return errors.New("type directory does not accept ca_file")
		}
	case "https":
		if strings.TrimSpace(s.URL) == "" {
			return errors.New("type https requires url")
		}
		if strings.TrimSpace(s.Path) != "" {
			return errors.New("type https does not accept path")
		}
		if err := validateHTTPSURL(strings.TrimSpace(s.URL)); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported source type %q (directory|https)", s.Type)
	}
	if strings.TrimSpace(s.TokenEnv) != "" && strings.ContainsAny(strings.TrimSpace(s.TokenEnv), " \t\r\n=\"'") {
		return fmt.Errorf("token_env %q must be an environment variable name", s.TokenEnv)
	}
	return nil
}

// ParseTimeout 返回默认化后的请求超时。
func (c Config) ParseTimeout() time.Duration {
	normalized := c.WithDefaults()
	d, err := time.ParseDuration(normalized.Timeout)
	if err != nil {
		return DefaultTimeout
	}
	return d
}

// SourceByName 返回指定名称的源。
func (c Config) SourceByName(name string) (SourceConfig, bool) {
	for _, source := range c.Sources {
		if strings.TrimSpace(source.Name) == name {
			return source, true
		}
	}
	return SourceConfig{}, false
}

// NormalizeChannel 归一化通道名；空值返回默认 stable。
func NormalizeChannel(raw string) string {
	channel := strings.ToLower(strings.TrimSpace(raw))
	if channel == "" {
		return DefaultChannel
	}
	return channel
}

// ValidChannel 报告通道名是否合法。
func ValidChannel(channel string) bool {
	switch NormalizeChannel(channel) {
	case "stable", "rc", "beta":
		return true
	default:
		return false
	}
}
