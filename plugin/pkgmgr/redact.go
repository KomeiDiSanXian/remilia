package pkgmgr

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Redacted 是脱敏占位符。
const Redacted = "<redacted>"

// redactedError 保留脱敏后的文本，同时保留 errors.Is 链（如 ErrLimitExceeded）。
type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

// 错误集合可供调用方用 errors.Is 分类。
var (
	// ErrInvalidIndex 表示注册表索引格式/内容非法。
	ErrInvalidIndex = errors.New("plugin pkgmgr: invalid registry index")
	// ErrIntegrity 表示校验和、签名或信任策略校验失败。
	ErrIntegrity = errors.New("plugin pkgmgr: integrity verification failed")
	// ErrDowngrade 表示未经显式允许的降级被拒绝。
	ErrDowngrade = errors.New("plugin pkgmgr: downgrade refused")
	// ErrNotInstalled 表示插件未由包管理器安装。
	ErrNotInstalled = errors.New("plugin pkgmgr: plugin is not installed")
	// ErrAlreadyInstalled 表示同版本同哈希插件已安装，无需变更。
	ErrAlreadyInstalled = errors.New("plugin pkgmgr: plugin version already installed")
	// ErrManualPlugin 表示同名插件由手工 external_plugins 配置管理。
	ErrManualPlugin = errors.New("plugin pkgmgr: plugin is configured manually")
	// ErrNoRollback 表示没有可恢复的历史快照。
	ErrNoRollback = errors.New("plugin pkgmgr: no rollback snapshot available")
	// ErrRuntimeStateIncompatible 表示目标版本声明的运行时状态 schema 低于
	// 当前/已持久化状态版本，继续更新/回滚会破坏数据（#649）。
	ErrRuntimeStateIncompatible = errors.New("plugin pkgmgr: runtime state schema incompatible")
	// ErrTransactionPending 表示存在未完成的持久化事务，需要恢复。
	ErrTransactionPending = errors.New("plugin pkgmgr: pending plugin transaction")
	// ErrUnsupportedArtifact 表示制品格式/归档内容不受支持。
	ErrUnsupportedArtifact = errors.New("plugin pkgmgr: unsupported plugin artifact")
	// ErrLimitExceeded 表示索引、制品或解压超出配置上限。
	ErrLimitExceeded = errors.New("plugin pkgmgr: size limit exceeded")
	// ErrInvalidConfig 表示配置/索引引用不合法。
	ErrInvalidConfig = errors.New("plugin pkgmgr: invalid configuration")
)

// 脱敏匹配规则；package-level 只读正则（pluginlint 允许只读常量形态）。
//
//pluginlint:allow: redaction patterns are immutable package-level regex values.
var (
	redactBearerPattern   = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/:=\-]+`)
	redactUserinfoPattern = regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`)
	redactQueryPattern    = regexp.MustCompile(`(?i)([?&](?:token|access_token|refresh_token|key|api_key|apikey|secret|password|passwd|auth|authorization|signature|sig)=)[^&\s"'<>]+`)
)

// RedactString 从文本中移除显式 secret 与常见凭据形态（Bearer、URL userinfo、敏感查询参数）。
func RedactString(text string, secrets ...string) string {
	if text == "" {
		return text
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, Redacted)
	}
	text = redactBearerPattern.ReplaceAllString(text, "Bearer "+Redacted)
	text = redactUserinfoPattern.ReplaceAllString(text, "://"+Redacted+"@")
	text = redactQueryPattern.ReplaceAllString(text, "${1}"+Redacted)
	return text
}

// RedactedURL 去掉 URL 的 userinfo、查询串与片段，避免凭据进入错误文本/日志。
func RedactedURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err == nil && parsed.Scheme != "" && parsed.Host != "" {
		parsed.User = nil
		parsed.RawQuery = ""
		parsed.ForceQuery = false
		parsed.Fragment = ""
		return parsed.String()
	}
	if before, _, ok := strings.Cut(trimmed, "?"); ok {
		trimmed = before
	}
	if before, _, ok := strings.Cut(trimmed, "#"); ok {
		trimmed = before
	}
	if idx := strings.Index(trimmed, "://"); idx >= 0 {
		rest := trimmed[idx+3:]
		if at := strings.Index(rest, "@"); at >= 0 {
			if slash := strings.IndexAny(rest, "/"); slash < 0 || at < slash {
				trimmed = trimmed[:idx+3] + rest[at+1:]
			}
		}
	}
	return trimmed
}

// AuditRecord 是固定的审计 JSONL 记录 schema。
type AuditRecord struct {
	Schema          int    `json:"schema"`
	At              string `json:"at"`
	Operation       string `json:"operation"`
	Plugin          string `json:"plugin,omitempty"`
	Version         string `json:"version,omitempty"`
	Source          string `json:"source,omitempty"`
	Registry        string `json:"registry,omitempty"`
	KeyID           string `json:"key_id,omitempty"`
	Result          string `json:"result"`
	Error           string `json:"error,omitempty"`
	ArtifactSHA256  string `json:"artifact_sha256,omitempty"`
	ManifestSHA256  string `json:"manifest_sha256,omitempty"`
	RestoredVersion string `json:"restored_version,omitempty"`
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		t = time.Unix(0, 0).UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}
