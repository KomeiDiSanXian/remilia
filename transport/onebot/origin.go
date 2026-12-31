package onebot

// origin.go 实现 OneBot 反向 WebSocket 的 Origin 策略（#902）。
//
// 默认行为对齐 Gorilla 的安全默认：缺少 Origin 的非浏览器客户端允许；带
// Origin 的请求必须是同源（Host 一致，忽略默认端口差异）或在显式配置的
// AllowedOrigins 白名单内。跨源浏览器握手默认拒绝，避免 CSWSH 注入伪造
// 事件或窃取 API 流量。token 鉴权与 Origin 检查相互独立：非浏览器客户端
// 不带 Origin 仍按原有 token 流程通过，token 不会让跨源浏览器绕过检查。

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

type originPolicy struct {
	origins map[string]struct{}
	hosts   map[string]struct{} // 无 scheme 条目：匹配 host[:port]（无端口时匹配任意端口）
}

// ValidateAllowedOrigins 校验 OneBot 反向 WS 的 Origin 白名单配置，供配置
// --check 与适配器构造共用。
func ValidateAllowedOrigins(entries []string) error {
	_, err := newOriginPolicy(entries)
	return err
}

func newOriginPolicy(entries []string) (originPolicy, error) {
	policy := originPolicy{
		origins: make(map[string]struct{}, len(entries)),
		hosts:   make(map[string]struct{}, len(entries)),
	}
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return originPolicy{}, fmt.Errorf("empty origin entry")
		}
		if !strings.Contains(entry, "://") {
			hostPort, err := normalizeAllowedHostPort(entry)
			if err != nil {
				return originPolicy{}, fmt.Errorf("invalid origin %q: %w", raw, err)
			}
			policy.hosts[hostPort] = struct{}{}
			continue
		}
		u, err := url.Parse(entry)
		if err != nil || u.Host == "" || u.User != nil ||
			(u.Scheme != "http" && u.Scheme != "https") ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return originPolicy{}, fmt.Errorf("invalid origin %q", raw)
		}
		normalized, err := normalizeOriginURL(u)
		if err != nil {
			return originPolicy{}, fmt.Errorf("invalid origin %q: %w", raw, err)
		}
		policy.origins[normalized] = struct{}{}
	}
	return policy, nil
}

func normalizeAllowedHostPort(raw string) (string, error) {
	host, port, err := splitHostOptionalPort(raw)
	if err != nil || host == "" {
		return "", fmt.Errorf("invalid host")
	}
	if port == "" {
		return host, nil
	}
	return net.JoinHostPort(host, port), nil
}

func splitHostOptionalPort(raw string) (host, port string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("empty host")
	}
	if h, p, splitErr := net.SplitHostPort(raw); splitErr == nil {
		return strings.ToLower(strings.Trim(h, "[]")), p, nil
	}
	// 无端口：可能是裸 hostname 或裸 IPv6；只做保守校验。
	trimmed := strings.Trim(raw, "[]")
	if strings.ContainsAny(trimmed, " /?#@") {
		return "", "", fmt.Errorf("invalid host")
	}
	if ip := net.ParseIP(trimmed); ip != nil || !strings.Contains(trimmed, ":") {
		return strings.ToLower(trimmed), "", nil
	}
	return "", "", fmt.Errorf("invalid host or port")
}

func normalizeOriginURL(u *url.URL) (string, error) {
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported scheme")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", fmt.Errorf("missing host")
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port), nil
}

// allow 是 websocket.Upgrader.CheckOrigin 实现。
func (p originPolicy) allow(r *http.Request) bool {
	if r == nil {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		// 非浏览器客户端（OneBot 实现、CLI、Go 客户端）不发送 Origin。
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	normalized, err := normalizeOriginURL(u)
	if err != nil {
		return false
	}
	if _, ok := p.origins[normalized]; ok {
		return true
	}
	originHost := strings.ToLower(u.Hostname())
	originPort := u.Port()
	if originPort == "" {
		if strings.EqualFold(u.Scheme, "https") {
			originPort = "443"
		} else {
			originPort = "80"
		}
	}
	if _, ok := p.hosts[originHost]; ok {
		return true
	}
	if _, ok := p.hosts[net.JoinHostPort(originHost, originPort)]; ok {
		return true
	}
	// Gorilla 默认同源判定：Origin 的 Host 必须与请求 Host 一致。
	reqHost := strings.ToLower(strings.TrimSpace(r.Host))
	if reqHost == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(u.Host), reqHost) {
		// 原始 Host 完全相同（包含 HTTPS 终止代理下两边都省略默认端口、
		// 以及 IPv6 方括号写法）时按 Gorilla 默认放行。
		return true
	}
	reqName, reqPort, reqErr := splitHostOptionalPort(reqHost)
	if reqErr != nil || reqName == "" {
		return false
	}
	if reqPort == "" {
		if r.TLS != nil {
			reqPort = "443"
		} else {
			reqPort = "80"
		}
	}
	// 同源只要求 Host/有效端口一致；scheme 由反向代理/TLS 终止决定，
	// 与 Gorilla 默认行为保持兼容。
	return strings.EqualFold(originHost, reqName) && originPort == reqPort
}
