package ai

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// normalizeEndpointBaseURL 校验 Provider 兼容端点：必须是 http(s)，非回环地址
// 必须 https（避免 API key 明文过网），URL 不得携带用户信息。
func normalizeEndpointBaseURL(label, base, defaultBase string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		base = defaultBase
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("ai: %s base_url: %w", label, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("ai: %s base_url must be http(s), got %q", label, u.Scheme)
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return "", fmt.Errorf("ai: %s base_url must use https unless it is loopback: %s", label, base)
	}
	if u.Host == "" {
		return "", fmt.Errorf("ai: %s base_url has no host", label)
	}
	if u.User != nil {
		return "", errors.New("ai: " + label + " base_url must not include credentials")
	}
	return strings.TrimRight(base, "/"), nil
}
