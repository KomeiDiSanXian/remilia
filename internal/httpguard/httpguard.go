// Package httpguard 提供出站 HTTP 重定向策略共享的纯函数。
//
// 这里只负责端点策略与同源判断等确定性逻辑；各出站模块保留自己的错误文本与
// 重定向跳数上限配置，便于返回类型化、可操作且不含 URL/凭据的错误。
package httpguard

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// MaxRedirects 是默认允许的最大重定向跳数（与 net/http 默认策略一致）。
const MaxRedirects = 10

// IsLoopbackHost 报告 host 是否显式指向回环地址（localhost 或回环 IP）。
func IsLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// SameOrigin 报告两个 URL 是否同源：scheme、主机名（忽略大小写）与有效端口一致。
// 省略端口时使用方案默认端口（http:80、https:443），与显式默认端口视为同源。
func SameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	as := strings.ToLower(strings.TrimSpace(a.Scheme))
	bs := strings.ToLower(strings.TrimSpace(b.Scheme))
	if as == "" || as != bs {
		return false
	}
	ah := strings.ToLower(strings.TrimSpace(a.Hostname()))
	bh := strings.ToLower(strings.TrimSpace(b.Hostname()))
	if ah == "" || ah != bh {
		return false
	}
	return effectivePort(as, a.Port()) == effectivePort(bs, b.Port())
}

// IsHTTPSDowngrade 报告重定向是否把 HTTPS 降级为明文 HTTP。
func IsHTTPSDowngrade(from, to *url.URL) bool {
	if from == nil || to == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(from.Scheme), "https") &&
		strings.EqualFold(strings.TrimSpace(to.Scheme), "http")
}

// ClearRequestHeaders 清空重定向请求上的全部头，避免凭据或自定义秘密头跨源/明文转发。
func ClearRequestHeaders(req *http.Request) {
	if req == nil || req.Header == nil {
		return
	}
	clear(req.Header)
}

func effectivePort(scheme, port string) string {
	if port != "" {
		return port
	}
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}
