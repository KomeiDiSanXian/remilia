package app

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/media"
)

// MediaObjectStoreConfig 是 media.backend=object 时的 S3 兼容共享对象存储配置（#432）。
//
// 凭据字段支持直接配置（通常使用 ${ENV} 环境变量展开）或 *_file 文件引用
// （二者互斥）；文件内容不会在错误/日志中回显。
type MediaObjectStoreConfig struct {
	Endpoint string `yaml:"endpoint"`
	Bucket   string `yaml:"bucket"`
	Region   string `yaml:"region"`
	Prefix   string `yaml:"prefix"`
	// AccessKey / AccessKeyFile：二选一，必填。
	AccessKey     string `yaml:"access_key"`
	AccessKeyFile string `yaml:"access_key_file"`
	// SecretKey / SecretKeyFile：二选一，必填。
	SecretKey     string `yaml:"secret_key"`
	SecretKeyFile string `yaml:"secret_key_file"`
	// SessionToken / SessionTokenFile：可选临时凭据。
	SessionToken     string `yaml:"session_token"`
	SessionTokenFile string `yaml:"session_token_file"`
	// VirtualHost 使用 bucket.host 虚拟主机风格；默认 path-style。
	VirtualHost bool `yaml:"virtual_host"`
	// AllowInsecureHTTP 显式允许非回环 http endpoint；默认只允许 loopback http。
	AllowInsecureHTTP bool   `yaml:"allow_insecure_http"`
	Timeout           string `yaml:"timeout"`
	MaxRetries        *int   `yaml:"max_retries"`
	RetryBackoff      string `yaml:"retry_backoff"`
	MaxBackoff        string `yaml:"max_backoff"`
}

// BackendKind 返回规范化后的媒体后端类型：local（默认）或 object。
func (m MediaConfig) BackendKind() string {
	switch strings.ToLower(strings.TrimSpace(m.Backend)) {
	case "", "local":
		return "local"
	case "object":
		return "object"
	default:
		return strings.ToLower(strings.TrimSpace(m.Backend))
	}
}

func (o MediaObjectStoreConfig) configured() bool {
	return strings.TrimSpace(o.Endpoint) != "" ||
		strings.TrimSpace(o.Bucket) != "" ||
		strings.TrimSpace(o.Region) != "" ||
		strings.TrimSpace(o.Prefix) != "" ||
		strings.TrimSpace(o.AccessKey) != "" ||
		strings.TrimSpace(o.AccessKeyFile) != "" ||
		strings.TrimSpace(o.SecretKey) != "" ||
		strings.TrimSpace(o.SecretKeyFile) != "" ||
		strings.TrimSpace(o.SessionToken) != "" ||
		strings.TrimSpace(o.SessionTokenFile) != "" ||
		o.VirtualHost ||
		o.AllowInsecureHTTP ||
		strings.TrimSpace(o.Timeout) != "" ||
		o.MaxRetries != nil ||
		strings.TrimSpace(o.RetryBackoff) != "" ||
		strings.TrimSpace(o.MaxBackoff) != ""
}

// applyMediaObjectStoreDefaults 补齐对象存储配置默认值（不读取文件/网络）。
func applyMediaObjectStoreDefaults(o *MediaObjectStoreConfig) {
	if strings.TrimSpace(o.Region) == "" {
		o.Region = "us-east-1"
	}
	if strings.TrimSpace(o.Prefix) == "" {
		o.Prefix = "remilia-media"
	}
	if strings.TrimSpace(o.Timeout) == "" {
		o.Timeout = "30s"
	}
	if o.MaxRetries == nil {
		n := 3
		o.MaxRetries = &n
	}
	if strings.TrimSpace(o.RetryBackoff) == "" {
		o.RetryBackoff = "200ms"
	}
	if strings.TrimSpace(o.MaxBackoff) == "" {
		o.MaxBackoff = "5s"
	}
}

// validateMediaObjectStore 做纯静态校验（不读文件、不发起网络请求）。
func (c *Config) validateMediaObjectStore() error {
	o := c.Media.ObjectStore
	if err := validateMediaSecretRef("access_key", o.AccessKey, o.AccessKeyFile, true); err != nil {
		return fmt.Errorf("config: media.object_store: %w", err)
	}
	if err := validateMediaSecretRef("secret_key", o.SecretKey, o.SecretKeyFile, true); err != nil {
		return fmt.Errorf("config: media.object_store: %w", err)
	}
	if err := validateMediaSecretRef("session_token", o.SessionToken, o.SessionTokenFile, false); err != nil {
		return fmt.Errorf("config: media.object_store: %w", err)
	}
	timeout, err := parsePositiveMediaDuration("media.object_store.timeout", o.Timeout)
	if err != nil {
		return err
	}
	retryBackoff, err := parsePositiveMediaDuration("media.object_store.retry_backoff", o.RetryBackoff)
	if err != nil {
		return err
	}
	maxBackoff, err := parsePositiveMediaDuration("media.object_store.max_backoff", o.MaxBackoff)
	if err != nil {
		return err
	}
	retries := 0
	if o.MaxRetries != nil {
		retries = *o.MaxRetries
	}
	if retries < 0 || retries > 10 {
		return fmt.Errorf("config: media.object_store.max_retries must be between 0 and 10, got %d", retries)
	}
	// 用占位凭据做静态 TLS/字段校验；文件引用在 MediaObjectStoreSettings 中解析。
	placeholder := func(value string) string {
		if strings.TrimSpace(value) != "" {
			return value
		}
		return "file-reference"
	}
	cfg := media.ObjectStoreConfig{
		Endpoint:      o.Endpoint,
		Bucket:        o.Bucket,
		Region:        o.Region,
		Prefix:        o.Prefix,
		AccessKey:     placeholder(o.AccessKey),
		SecretKey:     placeholder(o.SecretKey),
		SessionToken:  placeholder(o.SessionToken),
		VirtualHost:   o.VirtualHost,
		AllowInsecure: o.AllowInsecureHTTP,
		Timeout:       timeout,
		MaxRetries:    retries,
		RetryBackoff:  retryBackoff,
		MaxBackoff:    maxBackoff,
	}
	if o.SessionToken == "" && o.SessionTokenFile == "" {
		cfg.SessionToken = ""
	}
	if err := media.ValidateObjectStoreConfig(&cfg); err != nil {
		return fmt.Errorf("config: media.object_store: %w", err)
	}
	return nil
}

func validateMediaSecretRef(field, value, file string, required bool) error {
	value = strings.TrimSpace(value)
	file = strings.TrimSpace(file)
	if value != "" && file != "" {
		return fmt.Errorf("%s and %s_file are mutually exclusive", field, field)
	}
	if required && value == "" && file == "" {
		return fmt.Errorf("%s or %s_file is required", field, field)
	}
	return nil
}

func parsePositiveMediaDuration(key, raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("config: invalid %s: %w", key, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("config: %s must be > 0", key)
	}
	return d, nil
}

func resolveMediaSecretRef(field, value, file string) (string, error) {
	value = strings.TrimSpace(value)
	file = strings.TrimSpace(file)
	if value != "" && file != "" {
		return "", fmt.Errorf("config: media.object_store.%s and %s_file are mutually exclusive", field, field)
	}
	if file == "" {
		return value, nil
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("config: media.object_store.%s_file: read secret file failed", field)
	}
	resolved := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(resolved) == "" {
		return "", fmt.Errorf("config: media.object_store.%s_file is empty", field)
	}
	return resolved, nil
}

// MediaObjectStoreSettings 解析凭据文件并返回媒体对象存储构造参数。
//
// 仅读取本地 secret 文件，不发起网络请求；失败信息不包含文件内容或值。
func (c *Config) MediaObjectStoreSettings() (media.ObjectStoreConfig, error) {
	if c == nil || c.Media.BackendKind() != "object" {
		return media.ObjectStoreConfig{}, nil
	}
	o := c.Media.ObjectStore
	accessKey, err := resolveMediaSecretRef("access_key", o.AccessKey, o.AccessKeyFile)
	if err != nil {
		return media.ObjectStoreConfig{}, err
	}
	secretKey, err := resolveMediaSecretRef("secret_key", o.SecretKey, o.SecretKeyFile)
	if err != nil {
		return media.ObjectStoreConfig{}, err
	}
	sessionToken, err := resolveMediaSecretRef("session_token", o.SessionToken, o.SessionTokenFile)
	if err != nil {
		return media.ObjectStoreConfig{}, err
	}
	if strings.TrimSpace(accessKey) == "" {
		return media.ObjectStoreConfig{}, errors.New("config: media.object_store.access_key is required")
	}
	if strings.TrimSpace(secretKey) == "" {
		return media.ObjectStoreConfig{}, errors.New("config: media.object_store.secret_key is required")
	}
	retries := 3
	if o.MaxRetries != nil {
		retries = *o.MaxRetries
	}
	timeout := mediaDurationOrDefault(o.Timeout, 30*time.Second)
	retryBackoff := mediaDurationOrDefault(o.RetryBackoff, 200*time.Millisecond)
	maxBackoff := mediaDurationOrDefault(o.MaxBackoff, 5*time.Second)
	cfg := media.ObjectStoreConfig{
		Endpoint:      o.Endpoint,
		Bucket:        o.Bucket,
		Region:        o.Region,
		Prefix:        o.Prefix,
		AccessKey:     accessKey,
		SecretKey:     secretKey,
		SessionToken:  sessionToken,
		VirtualHost:   o.VirtualHost,
		AllowInsecure: o.AllowInsecureHTTP,
		Timeout:       timeout,
		MaxRetries:    retries,
		RetryBackoff:  retryBackoff,
		MaxBackoff:    maxBackoff,
	}
	if strings.TrimSpace(cfg.Region) == "" {
		cfg.Region = "us-east-1"
	}
	if strings.TrimSpace(cfg.Prefix) == "" {
		cfg.Prefix = "remilia-media"
	}
	if err := media.ValidateObjectStoreConfig(&cfg); err != nil {
		return media.ObjectStoreConfig{}, fmt.Errorf("config: media.object_store: %w", err)
	}
	return cfg, nil
}

func mediaDurationOrDefault(raw string, fallback time.Duration) time.Duration {
	if d := Duration(raw); d > 0 {
		return d
	}
	return fallback
}
