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

func isCodeWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isPotentialLinkCodeByte(b byte) bool {
	return (b >= 'A' && b <= 'H') || (b >= 'J' && b <= 'N') || (b >= 'P' && b <= 'Z') ||
		(b >= '2' && b <= '9')
}

func allPotentialLinkCode(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isPotentialLinkCodeByte(s[i]) {
			return false
		}
	}
	return true
}

// redactStream 返回可安全发送的累计前缀：不包含完整秘密/关联码，也不在
// 末尾留下可能继续补全成秘密或关联码的部分前缀；可能补全的尾部会被保留
// 到下一增量或最终快照（最终快照使用 redact 全量替换）。
func (r *secretRedactor) redactStream(raw string) string {
	if raw == "" || r == nil {
		return raw
	}
	cut := len(raw)
	for {
		before := cut
		for _, secret := range r.secrets {
			if secret == "" {
				continue
			}
			for i := range secret {
				if i <= 0 {
					continue
				}
				// i 是合法 rune 边界，secret[:i] 是严格前缀。
				if i <= cut && strings.HasSuffix(raw[:cut], secret[:i]) {
					cut -= i
					break
				}
			}
			if cut != before {
				break
			}
			lo := max(0, cut-len(secret)+1)
			if lo < cut {
				if pos := strings.Index(raw[lo:], secret); pos >= 0 {
					if start := lo + pos; start < cut {
						cut = start
						break
					}
				}
			}
		}
		if cut != before {
			continue
		}
		// 关联码尾部：位于词边界且长度 1..10 的候选字符段可能继续补全为
		// 完整 10 位关联码，先保留。
		wordStart := cut
		for wordStart > 0 && isCodeWordByte(raw[wordStart-1]) {
			wordStart--
		}
		if wordStart < cut && cut-wordStart <= 10 && allPotentialLinkCode(raw[wordStart:cut]) {
			cut = wordStart
			continue
		}
		// 若 cut 落在已完整出现的关联码中间，回退到该匹配起点，避免泄露前缀。
		if r.linkCode != nil {
			moved := false
			for start := max(0, cut-9); start < cut; start++ {
				if start > 0 && isCodeWordByte(raw[start-1]) {
					continue
				}
				end := start + 10
				if end > len(raw) {
					continue
				}
				if end < len(raw) && isCodeWordByte(raw[end]) {
					continue
				}
				if allPotentialLinkCode(raw[start:end]) {
					cut = start
					moved = true
					break
				}
			}
			if moved {
				continue
			}
		}
		break
	}
	if cut < 0 {
		cut = 0
	}
	return r.redact(raw[:cut])
}

func (p *Plugin) redact(text string) string {
	if p == nil || p.redactor == nil {
		return text
	}
	return p.redactor.redact(text)
}

func (p *Plugin) redactStream(text string) string {
	if p == nil || p.redactor == nil {
		return text
	}
	return p.redactor.redactStream(text)
}

func (p *Plugin) redactError(err error) string {
	if err == nil {
		return ""
	}
	return p.redact(err.Error())
}
