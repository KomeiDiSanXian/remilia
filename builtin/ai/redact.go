package ai

import (
	"regexp"
	"sort"
	"strings"
)

// secretRedactor 遮蔽配置中的 API key 与 MCP 请求头值，避免远端错误回显或
// 工具输出把凭据带进模型上下文、聊天回复、审计与日志；同时按历史过滤使用的
// 身份/角色一次性码格式兜底遮蔽偶发的关联码/邀请码。
type secretRedactor struct {
	secrets  []string
	linkCode *regexp.Regexp
}

func newSecretRedactor(cfg pluginConfig) *secretRedactor {
	seen := make(map[string]struct{})
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
	}
	add(cfg.apiKey)
	if cfg.fallback != nil {
		add(cfg.fallback.apiKey)
	}
	add(cfg.kb.embedding.apiKey)
	for _, server := range cfg.mcp.servers {
		for _, value := range server.headers {
			trimmed := strings.TrimSpace(value)
			add(trimmed)
			// 常见的 "Bearer <token>" 形式：同时遮蔽凭据部分，防止远端只回显 token。
			if scheme, token, ok := strings.Cut(trimmed, " "); ok {
				switch strings.ToLower(scheme) {
				case "bearer", "basic", "token":
					add(token)
				}
			}
		}
		for _, value := range server.env {
			add(value)
		}
		for i, arg := range server.args {
			if key, val, ok := strings.Cut(arg, "="); ok && mcpSensitiveArgName(key) {
				add(val)
			} else if mcpSensitiveArgName(arg) && i+1 < len(server.args) {
				add(server.args[i+1])
			}
		}
	}
	secrets := make([]string, 0, len(seen))
	for value := range seen {
		secrets = append(secrets, value)
	}
	// 先替换更长的秘密，避免短串先替换后破坏长串匹配。
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	return &secretRedactor{
		secrets:  secrets,
		linkCode: regexp.MustCompile(`\b[A-HJ-NP-Z2-9]{10}\b`),
	}
}

func mcpSensitiveArgName(name string) bool {
	name = strings.ToLower(strings.TrimLeft(strings.TrimSpace(name), "-"))
	if name == "" {
		return false
	}
	for _, marker := range []string{"token", "secret", "password", "passwd", "api_key", "api-key", "apikey", "auth", "credential"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

func (r *secretRedactor) redact(text string) string {
	if text == "" {
		return text
	}
	if r != nil {
		for _, secret := range r.secrets {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
		if r.linkCode != nil {
			text = r.linkCode.ReplaceAllString(text, "[REDACTED]")
		}
	}
	return text
}

func (p *Plugin) redact(text string) string {
	if p == nil || p.redactor == nil {
		return text
	}
	return p.redactor.redact(text)
}

func (p *Plugin) redactError(err error) string {
	if err == nil {
		return ""
	}
	return p.redact(err.Error())
}
