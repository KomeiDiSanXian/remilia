package satori

// media.go 实现 Satori 入站媒体下载（#433）。
//
// 入站事件中的图片/音频/视频/文件通常只带 src；Satori 协议提供
// GET /{version}/proxy/{url} 由 SDK 侧代取资源（可能包含 internal: 链接或
// 平台鉴权）。本方法复用该代理路由，按适配器 HTTP/TLS/重定向策略读取，并
// 携带适配器的 Bearer token（错误文本脱敏）。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	satoriMediaDownloadLimit   int64 = 30 << 20
	satoriMediaDownloadTimeout       = 30 * time.Second
)

var _ transport.MediaDownloader = (*Adapter)(nil)

// DownloadInboundMedia 实现 transport.MediaDownloader。
//
// req.URL（或 req.MediaID）是被代理的目标资源地址；适配器不接受调用方
// 覆盖 Authorization 头，认证始终由配置提供的 token 决定。
func (a *Adapter) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	target := strings.TrimSpace(req.URL)
	if target == "" {
		target = strings.TrimSpace(req.MediaID)
	}
	if target == "" {
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: satori media url is required", transport.ErrMediaInvalid)
	}
	limit := satoriMediaDownloadLimit
	if req.MaxBytes > 0 && req.MaxBytes < limit {
		limit = req.MaxBytes
	}
	timeout := satoriMediaDownloadTimeout
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	headers := make(map[string]string, len(req.Headers)+1)
	for name, value := range req.Headers {
		if strings.EqualFold(name, "Authorization") ||
			strings.EqualFold(name, "Proxy-Authorization") ||
			strings.EqualFold(name, "Cookie") {
			continue
		}
		headers[name] = value
	}
	if a.cfg.Token != "" {
		headers["Authorization"] = "Bearer " + a.cfg.Token
	}
	proxyURL := a.cfg.ServerURL + "/" + a.cfg.Version + "/proxy/" + target
	payload, err := transport.HTTPMediaDownload(ctx, transport.HTTPMediaDownloadOptions{
		Client:   a.client,
		URL:      proxyURL,
		MaxBytes: limit,
		Timeout:  timeout,
		Headers:  headers,
		Redact:   []string{a.cfg.Token},
	})
	if err != nil {
		return transport.MediaDownloadResult{}, fmt.Errorf("satori: proxy media download: %w", err)
	}
	mimeType := req.MIME
	if mimeType == "" {
		mimeType = payload.MIME
	}
	filename := req.Filename
	if filename == "" {
		filename = payload.Filename
	}
	return transport.NewOwnedMediaDownloadResult(payload.Data, mimeType, filename), nil
}
