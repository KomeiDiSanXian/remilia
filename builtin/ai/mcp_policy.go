package ai

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
)

const (
	defaultMCPResourceMaxBytes = 64 << 10
	defaultMCPPromptMaxBytes   = 64 << 10
	defaultMCPContentLines     = 2000
	maxMCPContentBytesLimit    = 1 << 20
	maxMCPContentLinesLimit    = 10000
	maxMCPResourcePatterns     = 64
	maxMCPResourceExpose       = 32
	maxMCPPromptPatterns       = 128
	defaultMCPPromptArguments  = 32
	maxMCPPromptArgumentsLimit = 64
	maxMCPResourcePatternLen   = 512
	maxMCPPromptPatternLen     = 256
	maxMCPResourceAliasLen     = 64
	maxMCPResourceDescLen      = 1024
)

func forbiddenMCPScheme(scheme string) bool {
	switch scheme {
	case "data", "javascript", "vbscript":
		return true
	default:
		return false
	}
}

func defaultMCPResourcesConfig() mcpResourcesConfig {
	return mcpResourcesConfig{
		AllowedSchemes:  []string{"https"},
		MaxContentBytes: defaultMCPResourceMaxBytes,
		MaxLines:        defaultMCPContentLines,
	}
}

func defaultMCPPromptsConfig() mcpPromptsConfig {
	return mcpPromptsConfig{
		MaxContentBytes: defaultMCPPromptMaxBytes,
		MaxLines:        defaultMCPContentLines,
		MaxArguments:    defaultMCPPromptArguments,
	}
}

func normalizeMCPScheme(raw string) (string, error) {
	scheme := strings.ToLower(strings.TrimSpace(raw))
	if scheme == "" || len(scheme) > 32 {
		return "", fmt.Errorf("invalid scheme %q", raw)
	}
	for i, r := range scheme {
		if i == 0 {
			if r < 'a' || r > 'z' {
				return "", fmt.Errorf("invalid scheme %q", raw)
			}
			continue
		}
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '+' && r != '-' && r != '.' {
			return "", fmt.Errorf("invalid scheme %q", raw)
		}
	}
	if forbiddenMCPScheme(scheme) {
		return "", fmt.Errorf("scheme %q is not allowed", scheme)
	}
	return scheme, nil
}

func validateMCPGlobPattern(raw string, maxLen int) (string, error) {
	pattern := strings.TrimSpace(raw)
	if pattern == "" {
		return "", fmt.Errorf("pattern must not be empty")
	}
	if len(pattern) > maxLen {
		return "", fmt.Errorf("pattern exceeds %d bytes", maxLen)
	}
	if !utf8.ValidString(pattern) {
		return "", fmt.Errorf("pattern is not valid UTF-8")
	}
	for _, r := range pattern {
		if r <= 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", fmt.Errorf("pattern contains whitespace/control characters")
		}
	}
	return pattern, nil
}

func normalizeMCPPatternList(raw []string, maxLen, maxEntries int, name string) ([]string, error) {
	if len(raw) > maxEntries {
		return nil, fmt.Errorf("%s exceeds %d entries", name, maxEntries)
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for i, item := range raw {
		pattern, err := validateMCPGlobPattern(item, maxLen)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", name, i, err)
		}
		if seen[pattern] {
			continue
		}
		seen[pattern] = true
		out = append(out, pattern)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// matchMCPGlob 是确定性的锚定 glob 匹配：'*' 匹配任意 rune 序列，'?' 匹配单个 rune。
func matchMCPGlob(pattern, value string) bool {
	p := []rune(pattern)
	v := []rune(value)
	pi, vi := 0, 0
	star := -1
	match := 0
	for vi < len(v) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == v[vi]):
			pi++
			vi++
		case pi < len(p) && p[pi] == '*':
			star = pi
			match = vi
			pi++
		case star >= 0:
			pi = star + 1
			match++
			vi = match
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func mcpResourceScheme(uri string) string {
	colon := strings.IndexByte(uri, ':')
	if colon <= 0 {
		return ""
	}
	return strings.ToLower(uri[:colon])
}

func mcpResourceURIAllowed(cfg mcpResourcesConfig, uri string) bool {
	if err := coreai.ValidateMCPResourceURI(uri); err != nil {
		return false
	}
	scheme := mcpResourceScheme(uri)
	if scheme == "" || forbiddenMCPScheme(scheme) {
		return false
	}
	schemeAllowed := false
	for _, allowed := range cfg.AllowedSchemes {
		if strings.EqualFold(strings.TrimSpace(allowed), scheme) {
			schemeAllowed = true
			break
		}
	}
	if !schemeAllowed {
		return false
	}
	for _, pattern := range cfg.Deny {
		if matchMCPGlob(pattern, uri) {
			return false
		}
	}
	if len(cfg.Allow) == 0 {
		return false
	}
	for _, pattern := range cfg.Allow {
		if matchMCPGlob(pattern, uri) {
			return true
		}
	}
	return false
}

func mcpResourceTemplateAllowed(cfg mcpResourcesConfig, template string) bool {
	if err := coreai.ValidateMCPResourceTemplate(template); err != nil {
		return false
	}
	scheme := mcpResourceScheme(template)
	if scheme == "" || forbiddenMCPScheme(scheme) {
		return false
	}
	schemeAllowed := false
	for _, allowed := range cfg.AllowedSchemes {
		if strings.EqualFold(strings.TrimSpace(allowed), scheme) {
			schemeAllowed = true
			break
		}
	}
	if !schemeAllowed {
		return false
	}
	for _, pattern := range cfg.DenyTemplates {
		if matchMCPGlob(pattern, template) {
			return false
		}
	}
	if len(cfg.AllowTemplates) == 0 {
		return false
	}
	for _, pattern := range cfg.AllowTemplates {
		if matchMCPGlob(pattern, template) {
			return true
		}
	}
	return false
}

func mcpPromptAllowed(cfg mcpPromptsConfig, name string) bool {
	if name == "" {
		return false
	}
	for _, pattern := range cfg.Deny {
		if matchMCPGlob(pattern, name) {
			return false
		}
	}
	if len(cfg.Allow) == 0 {
		return false
	}
	for _, pattern := range cfg.Allow {
		if matchMCPGlob(pattern, name) {
			return true
		}
	}
	return false
}

func mcpResourceNameValid(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 256 || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if r == 0 || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func sanitizeMCPResourceAlias(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	lastUnderscore := false
	for _, r := range raw {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-' || r == '.'
		if valid {
			b.WriteRune(r)
			lastUnderscore = false
			continue
		}
		if !lastUnderscore {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	out := strings.Trim(b.String(), "_.-")
	if len(out) > maxMCPResourceAliasLen {
		out = out[:maxMCPResourceAliasLen]
		out = strings.TrimRight(out, "_.-")
	}
	return out
}

func resourceExposeAlias(entry mcpResourceExposeConfig) string {
	if alias := sanitizeMCPResourceAlias(entry.Alias); alias != "" {
		return alias
	}
	if name := sanitizeMCPResourceAlias(entry.Name); name != "" {
		return name
	}
	raw := strings.TrimSpace(entry.URI)
	if u, err := url.Parse(raw); err == nil {
		path := strings.TrimRight(u.Path, "/")
		if idx := strings.LastIndex(path, "/"); idx >= 0 {
			path = path[idx+1:]
		}
		if alias := sanitizeMCPResourceAlias(path); alias != "" {
			return alias
		}
	}
	if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
		raw = raw[:idx]
	}
	if alias := sanitizeMCPResourceAlias(raw); alias != "" && len(alias) <= maxMCPResourceAliasLen {
		return alias
	}
	sum := sha256.Sum256([]byte(raw))
	return "r_" + hex.EncodeToString(sum[:4])
}

func resourceExposeToolName(server string, entry mcpResourceExposeConfig) string {
	alias := resourceExposeAlias(entry)
	name := "mcp." + strings.TrimSpace(server) + ".resource." + alias
	if len(name) > 128 {
		overflow := len(name) - 128
		if overflow < len(alias) {
			alias = strings.TrimRight(alias[:len(alias)-overflow], "_.-")
		}
		name = "mcp." + strings.TrimSpace(server) + ".resource." + alias
	}
	return name
}

func validateMCPResourceExposeEntry(serverName string, resources mcpResourcesConfig, entry *mcpResourceExposeConfig) error {
	entry.Alias = strings.TrimSpace(entry.Alias)
	entry.URI = strings.TrimSpace(entry.URI)
	entry.Name = strings.TrimSpace(entry.Name)
	entry.Description = strings.TrimSpace(entry.Description)
	hasURI := entry.URI != ""
	hasName := entry.Name != ""
	if hasURI == hasName {
		return fmt.Errorf("expose entry requires exactly one of uri or name")
	}
	if entry.Alias != "" {
		if len(entry.Alias) > maxMCPResourceAliasLen || sanitizeMCPResourceAlias(entry.Alias) != entry.Alias {
			return fmt.Errorf("expose alias %q is invalid (allowed letters/digits/_.- and <= %d bytes)", entry.Alias, maxMCPResourceAliasLen)
		}
	}
	if len(entry.Description) > maxMCPResourceDescLen || !utf8.ValidString(entry.Description) {
		return fmt.Errorf("expose description exceeds %d bytes or is invalid UTF-8", maxMCPResourceDescLen)
	}
	if hasURI {
		if err := coreai.ValidateMCPResourceURI(entry.URI); err != nil {
			return fmt.Errorf("expose uri: %w", err)
		}
		if !mcpResourceURIAllowed(resources, entry.URI) {
			return fmt.Errorf("expose uri %q is not allowed by resources.allowed_schemes/allow/deny policy", entry.URI)
		}
	} else {
		if !mcpResourceNameValid(entry.Name) {
			return fmt.Errorf("expose resource name is invalid")
		}
		if len(resources.Allow) == 0 {
			return fmt.Errorf("expose by resource name requires resources.allow URI patterns")
		}
	}
	toolName := resourceExposeToolName(serverName, *entry)
	// 暴露名长度/字符集校验（validToolName 允许 . : _ -）。
	if len(toolName) > 128 || toolName == "" {
		return fmt.Errorf("expose tool name %q is invalid or exceeds 128 bytes", toolName)
	}
	for _, r := range toolName {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-' || r == '.' || r == ':' {
			continue
		}
		return fmt.Errorf("expose tool name %q contains invalid characters", toolName)
	}
	return nil
}
