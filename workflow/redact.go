package workflow

import (
	"errors"
	"regexp"
	"sort"
	"strings"
)

const redactedPlaceholder = "<redacted>"

// Redactor 对错误文本、审计与日志中的已知秘密和常见凭据形态脱敏。
//
// Redactor 创建后只读、并发安全；不依赖包级可变状态。
type Redactor struct {
	secrets  []string
	patterns []*regexp.Regexp
}

// NewRedactor 根据显式秘密值构造脱敏器；值按长度降序替换，避免短串先命中。
func NewRedactor(values ...string) *Redactor {
	seen := make(map[string]struct{}, len(values))
	list := make([]string, 0, len(values))
	for _, value := range values {
		add := strings.TrimSpace(value)
		if len(add) < 4 {
			continue
		}
		if _, ok := seen[add]; ok {
			continue
		}
		seen[add] = struct{}{}
		list = append(list, add)
		if idx := strings.IndexByte(add, ' '); idx > 0 {
			rest := strings.TrimSpace(add[idx+1:])
			if len(rest) >= 4 {
				if _, ok := seen[rest]; !ok {
					seen[rest] = struct{}{}
					list = append(list, rest)
				}
			}
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if len(list[i]) != len(list[j]) {
			return len(list[i]) > len(list[j])
		}
		return list[i] < list[j]
	})
	return &Redactor{
		secrets: list,
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)(\bbearer\s+)([A-Za-z0-9._~+/=-]{6,})`),
			regexp.MustCompile(`(?i)\b(?:sk|rk|pk|ghp|gho|ghu|glpat|xox[baprs])[-_][A-Za-z0-9_-]{8,}`),
			regexp.MustCompile(`(?i)(https?://[^/\s:@]+:)([^@\s/]+)(@)`),
			regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_])(password|passwd|pwd|secret|token|api[_-]?key|authorization)(["']?\s*[:=]\s*)(["']?)([^"',\s;，；&?#}\]]+)`),
		},
	}
}

// secretsFromRawConfig 从原始配置 map 提取 secrets 段中的显式字符串值，供校验
// 失败时对错误文本脱敏（ParseConfig 失败时尚未构建 compiled document）。
func secretsFromRawConfig(raw map[string]any) []string {
	if raw == nil {
		return nil
	}
	secretsMap, ok := raw["secrets"].(map[string]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(secretsMap))
	for _, value := range secretsMap {
		if str, ok := value.(string); ok && strings.TrimSpace(str) != "" {
			out = append(out, str)
		}
	}
	sort.Strings(out)
	return out
}

// RedactConfigError 使用原始配置 secrets 段中的值对校验错误脱敏；保留
// ValidationErrors 类型与路径，仅替换消息/文本中的秘密值（#586）。
func RedactConfigError(raw map[string]any, err error) error {
	if err == nil {
		return nil
	}
	secrets := secretsFromRawConfig(raw)
	if len(secrets) == 0 {
		return err
	}
	redactor := NewRedactor(secrets...)
	if validations, ok := errors.AsType[ValidationErrors](err); ok {
		out := make(ValidationErrors, len(validations))
		for i, item := range validations {
			out[i] = ValidationError{Path: item.Path, Message: redactor.Redact(item.Message)}
		}
		return out
	}
	return errors.New(redactor.Redact(err.Error()))
}

// SecretsFromDocument 从文档 secrets 映射提取秘密值（排序稳定）。
func SecretsFromDocument(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}
	out := make([]string, 0, len(secrets))
	for _, value := range secrets {
		if strings.TrimSpace(value) != "" {
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

// Redact 返回脱敏后的文本。
func (r *Redactor) Redact(text string) string {
	if text == "" {
		return text
	}
	if r != nil {
		for _, secret := range r.secrets {
			text = strings.ReplaceAll(text, secret, redactedPlaceholder)
		}
		for _, pattern := range r.patterns {
			text = redactPattern(pattern, text)
		}
	}
	return text
}

func redactPattern(pattern *regexp.Regexp, text string) string {
	// 对带捕获组的模式保留前缀/分隔符，仅替换凭据本体。
	switch {
	case strings.Contains(pattern.String(), `password|passwd`):
		return pattern.ReplaceAllString(text, "${1}${2}${3}${4}"+redactedPlaceholder)
	case strings.Contains(pattern.String(), `bearer`):
		return pattern.ReplaceAllString(text, "${1}"+redactedPlaceholder)
	case strings.Contains(pattern.String(), `https?://`):
		return pattern.ReplaceAllString(text, "${1}"+redactedPlaceholder+"${3}")
	default:
		return pattern.ReplaceAllString(text, redactedPlaceholder)
	}
}

// ErrorText 返回脱敏后的错误文本。
func (r *Redactor) ErrorText(err error) string {
	if err == nil {
		return ""
	}
	return r.Redact(err.Error())
}

const secretScheme = "secret://"

// secretRefSegments 解析允许嵌入字面量与 secret://NAME 引用的头部值。
//
// 带 secret 引用的值禁止同时包含模板动作，避免事件输入动态拼出 secret:// 名称。
type secretSegment struct {
	literal string
	secret  string
}

func parseSecretValue(raw string, known map[string]struct{}) ([]secretSegment, bool, error) {
	if !strings.Contains(raw, secretScheme) {
		return nil, false, nil
	}
	if strings.Contains(raw, "{{") || strings.Contains(raw, "}}") {
		return nil, true, errInvalidSecretRef("secret reference cannot be combined with template actions")
	}
	var segments []secretSegment
	rest := raw
	for {
		idx := strings.Index(rest, secretScheme)
		if idx < 0 {
			if rest != "" {
				segments = append(segments, secretSegment{literal: rest})
			}
			break
		}
		if idx > 0 {
			segments = append(segments, secretSegment{literal: rest[:idx]})
		}
		rest = rest[idx+len(secretScheme):]
		end := 0
		for end < len(rest) && isSecretNameByte(rest[end]) {
			end++
		}
		name := rest[:end]
		if name == "" {
			return nil, true, errInvalidSecretRef("empty secret reference")
		}
		if !validSecretName(name) {
			return nil, true, errInvalidSecretRef("invalid secret reference name")
		}
		if _, ok := known[name]; !ok {
			return nil, true, errInvalidSecretRef("unknown secret reference \"" + name + "\"")
		}
		segments = append(segments, secretSegment{secret: name})
		rest = rest[end:]
		if rest != "" && !strings.HasPrefix(rest, secretScheme) {
			// 引用名后的剩余字面量继续作为普通文本。
			next := strings.Index(rest, secretScheme)
			if next < 0 {
				segments = append(segments, secretSegment{literal: rest})
				break
			}
			segments = append(segments, secretSegment{literal: rest[:next]})
			rest = rest[next:]
		}
		if rest == "" {
			break
		}
	}
	if len(segments) == 0 {
		return nil, true, errInvalidSecretRef("empty secret reference")
	}
	return segments, true, nil
}

func isSecretNameByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
}

func validSecretName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isSecretNameByte(name[i]) {
			return false
		}
	}
	return true
}

type secretRefError string

func (e secretRefError) Error() string { return string(e) }

func errInvalidSecretRef(message string) error {
	return secretRefError("workflow: " + message)
}

func resolveSecretSegments(segments []secretSegment, secrets map[string]string) string {
	var b strings.Builder
	for _, segment := range segments {
		if segment.secret != "" {
			b.WriteString(secrets[segment.secret])
		} else {
			b.WriteString(segment.literal)
		}
	}
	return b.String()
}
