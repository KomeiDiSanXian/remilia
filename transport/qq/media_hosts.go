package qq

// media_hosts.go 实现 QQ 官方入站媒体下载的可信主机制裁（#902）。
//
// QQ 入站附件下载会携带应用 access token（Authorization: QQBot <token>），
// 因此绝不能让 token 跟随任意 Segment.URL（尤其来自合并转发文本解析的
// 攻击者可控 URL）。本文件把默认官方媒体域名与可配置额外主机组成主机
// 允许列表：只有匹配允许列表、明确为 HTTPS（回环地址允许本地 HTTP 测试）
// 且不含 userinfo 的 URL 才会进入 token 获取与下载流程；其余 URL 在读取/
// 获取凭据之前即返回 typed ErrMediaInvalid。

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
)

type mediaHostRule struct {
	host     string // exact hostname（小写）或 wildcard 时的 suffix（以 "." 开头）
	port     string // 可选：为空匹配任意端口
	wildcard bool
}

func defaultTrustedMediaHosts() []string {
	return []string{
		"multimedia.nt.qq.com.cn:443",
		"multimedia.qq.com:443",
		"grouptalk.c2c.qq.com:443",
		"qqbot.ugcimg.cn:443",
		"gchat.qpic.cn:443",
	}
}

// ValidateTrustedMediaHosts 校验 QQ 可信媒体主机配置，供配置 --check 与适配器
// 构造共用。
func ValidateTrustedMediaHosts(extra []string) error {
	_, err := newMediaHostRules(extra)
	return err
}

func newMediaHostRules(extra []string) ([]mediaHostRule, error) {
	entries := append(defaultTrustedMediaHosts(), extra...)
	rules := make([]mediaHostRule, 0, len(entries))
	for _, raw := range entries {
		rule, err := parseMediaHostRule(raw)
		if err != nil {
			return nil, fmt.Errorf("trusted media host: %w", err)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

func parseMediaHostRule(raw string) (mediaHostRule, error) {
	entry := strings.ToLower(strings.TrimSpace(raw))
	if entry == "" {
		return mediaHostRule{}, fmt.Errorf("empty media host entry")
	}
	var port string
	if strings.Contains(entry, "://") {
		u, err := url.Parse(entry)
		if err != nil || u.Host == "" || u.User != nil ||
			(u.Scheme != "http" && u.Scheme != "https") ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return mediaHostRule{}, fmt.Errorf("invalid media host URL")
		}
		entry = strings.ToLower(u.Hostname())
		port = u.Port()
		if entry == "" {
			return mediaHostRule{}, fmt.Errorf("invalid media host URL")
		}
		if port != "" && !validPort(port) {
			return mediaHostRule{}, fmt.Errorf("invalid media host port")
		}
		return mediaHostRule{host: entry, port: port}, nil
	}
	if strings.HasPrefix(entry, "*.") || strings.HasPrefix(entry, ".") {
		suffix := strings.TrimPrefix(entry, "*")
		if !strings.HasPrefix(suffix, ".") {
			suffix = "." + suffix
		}
		base := strings.TrimPrefix(suffix, ".")
		if base == "" || !strings.Contains(base, ".") || strings.ContainsAny(base, " /?#@:*[]") {
			return mediaHostRule{}, fmt.Errorf("invalid wildcard media host")
		}
		return mediaHostRule{host: suffix, wildcard: true}, nil
	}
	host, port, err := splitMediaHostPort(entry)
	if err != nil || host == "" {
		return mediaHostRule{}, fmt.Errorf("invalid media host")
	}
	if port != "" && !validPort(port) {
		return mediaHostRule{}, fmt.Errorf("invalid media host port")
	}
	if strings.ContainsAny(host, " /?#@*") {
		return mediaHostRule{}, fmt.Errorf("invalid media host")
	}
	return mediaHostRule{host: host, port: port}, nil
}

func splitMediaHostPort(entry string) (host, port string, err error) {
	if h, p, splitErr := net.SplitHostPort(entry); splitErr == nil {
		host = strings.ToLower(strings.Trim(h, "[]"))
		if host == "" || p == "" {
			return "", "", fmt.Errorf("invalid host")
		}
		return host, p, nil
	}
	// 无端口：hostname 或裸 IPv6（如 [::1] / ::1）。
	trimmed := strings.Trim(entry, "[]")
	if trimmed == "" {
		return "", "", fmt.Errorf("empty host")
	}
	if ip := net.ParseIP(trimmed); ip != nil || !strings.Contains(trimmed, ":") {
		return strings.ToLower(trimmed), "", nil
	}
	return "", "", fmt.Errorf("invalid host")
}

func validPort(port string) bool {
	if port == "" {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n := 0
	for i := 0; i < len(port); i++ {
		n = n*10 + int(port[i]-'0')
		if n > 65535 {
			return false
		}
	}
	return n > 0
}

func (r mediaHostRule) matches(host, port string) bool {
	if r.wildcard {
		if !strings.HasSuffix(host, r.host) {
			return false
		}
		if host == strings.TrimPrefix(r.host, ".") {
			return false
		}
		return r.port == "" || r.port == port
	}
	if host != r.host {
		return false
	}
	return r.port == "" || r.port == port
}

func (a *Adapter) isTrustedMediaURL(parsed *url.URL) bool {
	if parsed == nil || parsed.Host == "" || parsed.User != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	if scheme == "" || host == "" {
		return false
	}
	if scheme != "https" {
		if scheme != "http" || !httpguard.IsLoopbackHost(host) {
			return false
		}
	}
	port := parsed.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	for _, rule := range a.mediaHostRules {
		if rule.matches(host, port) {
			return true
		}
	}
	return false
}
