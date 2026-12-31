package ai

import (
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// secretRedactor 遮蔽配置中的 API key 与 MCP 请求头值，避免远端错误回显或
// 工具输出把凭据带进模型上下文、聊天回复、审计与日志；同时按历史过滤使用的
// 身份/角色一次性码格式兜底遮蔽偶发的关联码/邀请码。
type secretRedactor struct {
	secrets  []string
	linkCode *regexp.Regexp
}

const minMCPNonSensitiveValueRunes = 8

func newSecretRedactor(cfg pluginConfig) *secretRedactor {
	var values []string
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		values = append(values, value)
	}
	addNamed := func(name, value string) {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return
		}
		sensitive := mcpSensitiveArgName(name)
		if !sensitive && utf8.RuneCountInString(trimmed) < minMCPNonSensitiveValueRunes {
			return
		}
		add(trimmed)
		// 常见的 "Bearer <token>" 形式：同时遮蔽凭据部分，防止远端只回显 token。
		if scheme, token, ok := strings.Cut(trimmed, " "); ok {
			switch strings.ToLower(strings.TrimSpace(scheme)) {
			case "bearer", "basic", "token":
				token = strings.TrimSpace(token)
				if token != "" && (sensitive || utf8.RuneCountInString(token) >= minMCPNonSensitiveValueRunes) {
					add(token)
				}
			}
		}
		if key, val, ok := strings.Cut(trimmed, "="); ok && mcpSensitiveArgName(key) {
			if val = strings.TrimSpace(val); val != "" {
				add(val)
			}
		}
	}
	add(cfg.apiKey)
	if cfg.fallback != nil {
		add(cfg.fallback.apiKey)
	}
	add(cfg.kb.embedding.apiKey)
	for _, server := range cfg.mcp.servers {
		for name, value := range server.headers {
			addNamed(name, value)
		}
		for name, value := range server.env {
			addNamed(name, value)
		}
		for i, arg := range server.args {
			if key, val, ok := strings.Cut(arg, "="); ok && mcpSensitiveArgName(key) {
				addNamed(key, val)
			} else if mcpSensitiveArgName(arg) && i+1 < len(server.args) {
				addNamed(arg, server.args[i+1])
			}
		}
		if u, err := url.Parse(server.url); err == nil && u.RawQuery != "" {
			query, _ := url.ParseQuery(u.RawQuery)
			for key, vals := range query {
				if !mcpSensitiveArgName(key) {
					continue
				}
				for _, val := range vals {
					addNamed(key, val)
				}
			}
		}
	}
	return &secretRedactor{
		secrets:  redactionVariants(values),
		linkCode: regexp.MustCompile(`\b[A-HJ-NP-Z2-9]{10}\b`),
	}
}

func redactionVariants(values []string) []string {
	seen := make(map[string]struct{}, len(values)*4)
	out := make([]string, 0, len(values)*4)
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		for _, variant := range valueRedactionVariants(value) {
			if variant == "" {
				continue
			}
			if _, ok := seen[variant]; ok {
				continue
			}
			seen[variant] = struct{}{}
			out = append(out, variant)
		}
	}
	// 先替换更长的秘密，避免短串先替换后破坏长串匹配。
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func valueRedactionVariants(value string) []string {
	if value == "" {
		return nil
	}
	variants := []string{value}
	add := func(candidate string) {
		if candidate != "" {
			variants = append(variants, candidate)
		}
	}
	jsonBody := jsonEscapedBody(value)
	if jsonBody != "" && jsonBody != value {
		add(jsonBody)
	}
	htmlBody := jsonHTMLEscapedVariant(jsonBody)
	for _, candidate := range append([]string{jsonBody}, jsonHTMLCaseVariants(htmlBody)...) {
		if candidate == "" || candidate == value || (candidate == jsonBody && jsonBody == "") {
			continue
		}
		add(candidate)
		if upper := uppercaseJSONUnicodeEscapes(candidate); upper != candidate {
			add(upper)
		}
	}
	query := url.QueryEscape(value)
	baseURLCandidates := []string{query}
	if strings.Contains(query, "+") {
		baseURLCandidates = append(baseURLCandidates, strings.ReplaceAll(query, "+", "%20"))
	}
	if path := url.PathEscape(value); path != "" {
		baseURLCandidates = append(baseURLCandidates, path)
	}
	for _, candidate := range baseURLCandidates {
		if candidate == "" || candidate == value {
			continue
		}
		forms := []string{candidate, lowercasePercentHex(candidate)}
		for _, form := range forms {
			if form == "" || form == value {
				continue
			}
			add(form)
			if rawSlash := percentRawSlashVariant(form); rawSlash != "" {
				add(rawSlash)
				if lower := lowercasePercentHex(rawSlash); lower != rawSlash {
					add(lower)
				}
			}
		}
	}
	return variants
}

func percentRawSlashVariant(candidate string) string {
	raw := strings.ReplaceAll(candidate, "%2F", "/")
	raw = strings.ReplaceAll(raw, "%2f", "/")
	if raw == candidate {
		return ""
	}
	return raw
}

func jsonEscapedBody(value string) string {
	if value == "" {
		return ""
	}
	encoded, err := jsonx.Marshal(value)
	if err != nil || len(encoded) < 2 || encoded[0] != '"' || encoded[len(encoded)-1] != '"' {
		return ""
	}
	return string(encoded[1 : len(encoded)-1])
}

func jsonHTMLEscapedVariant(escaped string) string {
	if escaped == "" || !strings.ContainsAny(escaped, "<>&") {
		return ""
	}
	return strings.NewReplacer(
		"<", `\u003c`,
		">", `\u003e`,
		"&", `\u0026`,
	).Replace(escaped)
}

func jsonHTMLCaseVariants(base string) []string {
	if base == "" {
		return nil
	}
	out := []string{base}
	hasLT := strings.Contains(base, `\u003c`)
	hasGT := strings.Contains(base, `\u003e`)
	if !hasLT && !hasGT {
		return out
	}
	for _, upperLT := range []bool{false, true} {
		for _, upperGT := range []bool{false, true} {
			if !upperLT && !upperGT {
				continue
			}
			if upperLT && !hasLT || upperGT && !hasGT {
				continue
			}
			variant := base
			if upperLT {
				variant = strings.ReplaceAll(variant, `\u003c`, `\u003C`)
			}
			if upperGT {
				variant = strings.ReplaceAll(variant, `\u003e`, `\u003E`)
			}
			out = append(out, variant)
		}
	}
	return out
}

func uppercaseJSONUnicodeEscapes(text string) string {
	if !strings.Contains(text, `\u`) {
		return text
	}
	raw := []byte(text)
	changed := false
	for i := 0; i+5 < len(raw); i++ {
		if raw[i] != '\\' || raw[i+1] != 'u' {
			continue
		}
		backslashes := 1
		for j := i - 1; j >= 0 && raw[j] == '\\'; j-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			continue
		}
		valid := true
		for k := i + 2; k < i+6; k++ {
			switch {
			case raw[k] >= '0' && raw[k] <= '9':
			case raw[k] >= 'a' && raw[k] <= 'f':
				raw[k] = raw[k] - 'a' + 'A'
				changed = true
			case raw[k] >= 'A' && raw[k] <= 'F':
			default:
				valid = false
			}
			if !valid {
				break
			}
		}
		if valid {
			i += 5
		}
	}
	if !changed {
		return text
	}
	return string(raw)
}

func lowercasePercentHex(text string) string {
	if !strings.Contains(text, "%") {
		return text
	}
	raw := []byte(text)
	changed := false
	for i := 0; i+2 < len(raw); i++ {
		if raw[i] != '%' {
			continue
		}
		for k := i + 1; k <= i+2; k++ {
			if raw[k] >= 'A' && raw[k] <= 'F' {
				raw[k] = raw[k] - 'A' + 'a'
				changed = true
			}
		}
		i += 2
	}
	if !changed {
		return text
	}
	return string(raw)
}

func mcpSensitiveArgName(name string) bool {
	name = strings.ToLower(strings.TrimLeft(strings.TrimSpace(name), "-"))
	if name == "" {
		return false
	}
	for _, marker := range []string{"secret", "password", "passwd", "api_key", "api-key", "apikey", "auth", "credential", "cookie"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	for _, segment := range mcpNameSegments(name) {
		if segment == "token" || strings.HasSuffix(segment, "token") {
			return true
		}
	}
	return false
}

func mcpNameSegments(name string) []string {
	var segments []string
	start := -1
	for i := 0; i <= len(name); i++ {
		alnum := i < len(name) && (name[i] >= 'a' && name[i] <= 'z' || name[i] >= '0' && name[i] <= '9')
		if alnum {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			segments = append(segments, name[start:i])
			start = -1
		}
	}
	return segments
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
