package auditlog

import (
	"regexp"
	"strings"
)

// redactedValue 是持久化前替换敏感片段的统一占位符。
const redactedValue = "<redacted>"

// redactSecretKeyPattern 匹配需要脱敏值的敏感键名（中英文）。
const redactSecretKeyPattern = `(?:password|passwd|pwd|secret|token|api[ _-]?key|apikey|access[ _-]?key|private[ _-]?key|(?:access|refresh|id|session|auth|csrf)[ _-]?token|authorization|bearer|credential|cookie|passcode|session[ _-]?(?:secret|key|id)|(?:verification|invite|link|redeem|backup|recovery|one[ _-]?time)[ _-]?code|密码|密钥|令牌|口令|验证码|邀请码|关联码|兑换码)`

//pluginlint:allow: 正则表达式在 init 编译后只读，不构成可变包级状态
var (
	// 一次性关联码/角色邀请码：10 位大写字母数字（覆盖两种字母表并集，排除 I/O/0/1）。
	redactCodePattern = regexp.MustCompile(`\b[A-HJ-NP-Z2-9]{10}\b`)
	// 命令参数中的一次性码或凭据：
	// /link redeem <code>、/perm code redeem|revoke <code>、/login <user> <password>、/token <value>。
	redactCommandCodePattern = regexp.MustCompile(`(?i)(/link\s+redeem\s+|/perm\s+code\s+(?:redeem|revoke)\s+|/login\s+\S+\s+|/(?:token|secret|password|passwd|api[-_]?key)\s+)(\S+)`)
	// Bearer 凭据先于 key=value 处理，避免只替换 Bearer 关键字而留下 token。
	redactBearerPattern = regexp.MustCompile(`(?i)(\bbearer\s+)([A-Za-z0-9._~+/=-]{6,})`)
	// 已知凭据前缀，如 sk-...、ghp_...、xoxb-...。
	redactTokenPattern = regexp.MustCompile(`(?i)\b(?:sk|rk|pk|ghp|gho|ghu|glpat|xox[baprs])[-_][A-Za-z0-9_-]{8,}`)
	// URL 内嵌密码：https://user:password@host。
	redactURLUserinfoPattern = regexp.MustCompile(`(?i)(https?://[^/\s:@]+:)([^@\s/]+)(@)`)
	// 带引号的敏感 key-value（允许值中包含空格）。
	redactQuotedKVPattern = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_])(` + redactSecretKeyPattern + `)(["']?\s*(?:[:=：]|is\b|是|为)\s*)(["'])([^"']*)(["'])`)
	// 未加引号的敏感 key-value。
	redactKVPattern = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_])(` + redactSecretKeyPattern + `)(["']?\s*(?:[:=：]|is\b|是|为)\s*)(["']?)([^"',\s;，；&?#}\]]+)`)
)

// redactText 脱敏文本中的一次性码与凭据，保留其余审计内容可读性。
//
// 该函数幂等：对已持久化的 <redacted> 内容再次调用结果不变。
func redactText(text string) string {
	if text == "" {
		return text
	}
	text = redactCommandCodePattern.ReplaceAllString(text, "${1}"+redactedValue)
	text = redactBearerPattern.ReplaceAllString(text, "${1}"+redactedValue)
	text = redactTokenPattern.ReplaceAllString(text, redactedValue)
	text = redactURLUserinfoPattern.ReplaceAllString(text, "${1}"+redactedValue+"${3}")
	text = redactQuotedKVPattern.ReplaceAllString(text, "${1}${2}${3}${4}"+redactedValue+"${6}")
	text = redactKVPattern.ReplaceAllString(text, "${1}${2}${3}${4}"+redactedValue)
	text = redactCodePattern.ReplaceAllString(text, redactedValue)
	return text
}

// sensitiveMetaKey 报告 Meta 键是否携带凭据/一次性码，需要整值脱敏。
//
// code_prefix 是设计允许记录的不可兑换前缀（如权限邀请码审计），不在此列。
func sensitiveMetaKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" {
		return false
	}
	if k == "code_prefix" || strings.HasSuffix(k, "_prefix") {
		return false
	}
	for _, marker := range []string{
		"password", "passwd", "pwd", "secret", "token",
		"apikey", "api_key", "api-key", "access_key", "access-key",
		"private_key", "private-key", "authorization", "bearer",
		"credential", "cookie", "passcode",
		"密码", "密钥", "令牌", "口令", "验证码", "邀请码", "关联码", "兑换码",
	} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	if k == "code" || strings.HasSuffix(k, "_code") || strings.HasPrefix(k, "code_") {
		return true
	}
	if k == "session" || (strings.Contains(k, "session") && strings.Contains(k, "id")) {
		return true
	}
	return false
}

// redactMetaValue 深拷贝并递归脱敏 Meta 值，不修改调用方传入的 map。
func redactMetaValue(value any) any {
	switch v := value.(type) {
	case string:
		return redactText(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			if sensitiveMetaKey(key) {
				out[key] = redactedValue
				continue
			}
			out[key] = redactMetaValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = redactMetaValue(item)
		}
		return out
	case []string:
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = redactText(item)
		}
		return out
	default:
		return value
	}
}

// redactRecord 返回脱敏后的记录副本，供所有持久化入口复用。
func redactRecord(rec Record) Record {
	rec.Content = redactText(rec.Content)
	if rec.Meta != nil {
		if meta, ok := redactMetaValue(rec.Meta).(map[string]any); ok {
			rec.Meta = meta
		} else {
			rec.Meta = nil
		}
	}
	return rec
}
