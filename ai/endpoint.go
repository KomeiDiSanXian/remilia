package ai

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
)

// validateEndpointURL 统一校验 Provider/Embedding/MCP 端点 URL：
// 必须是 http(s)；默认只允许回环地址使用明文 http；不得携带用户信息；
// 除显式允许查询参数的端点（如带 token 的 MCP URL）外不得携带 query；
// 所有端点均不得携带 fragment。错误文本不包含原始 URL，避免泄露凭据或 token。
func validateEndpointURL(label, field, raw string, allowQuery, allowInsecureHTTP bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			return nil, fmt.Errorf("ai: %s %s is invalid: %v", label, field, urlErr.Err)
		}
		return nil, fmt.Errorf("ai: %s %s is invalid", label, field)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("ai: %s %s must be http(s), got %q", label, field, u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("ai: %s %s has no host", label, field)
	}
	if u.User != nil {
		return nil, fmt.Errorf("ai: %s %s must not include credentials", label, field)
	}
	if !allowQuery && (u.RawQuery != "" || u.ForceQuery) {
		return nil, fmt.Errorf("ai: %s %s must not include query parameters", label, field)
	}
	if u.Fragment != "" || u.RawFragment != "" || strings.Contains(raw, "#") {
		return nil, fmt.Errorf("ai: %s %s must not include a fragment", label, field)
	}
	if scheme == "http" && !allowInsecureHTTP && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("ai: %s %s must use https unless it is loopback or allow_insecure_http is set", label, field)
	}
	return u, nil
}

// normalizeEndpointBaseURL 校验 Provider 兼容端点：必须是 http(s)，非回环地址
// 必须 https（避免 API key 明文过网），URL 不得携带用户信息、query 或 fragment。
func normalizeEndpointBaseURL(label, base, defaultBase string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		base = defaultBase
	}
	if _, err := validateEndpointURL(label, "base_url", base, false, false); err != nil {
		return "", err
	}
	return strings.TrimRight(base, "/"), nil
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	if len(host) >= 2 && strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}
