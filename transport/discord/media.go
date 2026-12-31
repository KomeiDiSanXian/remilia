package discord

// media.go 实现 Discord 入站媒体下载（#433、#557）。
//
// 共享 HTTP 策略由 transport.HTTPMediaDownload 统一提供（#628 与 media.Fetcher
// 共用同一加固策略）。Discord 事件附件携带签名 CDN URL（url/proxy_url），平台
// 不需要额外鉴权头即可下载；本方法复用适配器的 HTTP 客户端与共享
// HTTPMediaDownload 策略（http/https、重定向降级/跨主机剥离敏感头、TLS>=1.2、
// 有界读取与总超时），错误文本脱敏 bot token，不把 token 发送给附件地址。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	discordMediaDownloadLimit   int64 = 8 << 20
	discordMediaDownloadTimeout       = 30 * time.Second
)

var _ transport.MediaDownloader = (*Adapter)(nil)

// DownloadInboundMedia 实现 transport.MediaDownloader。
func (a *Adapter) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target := strings.TrimSpace(req.URL)
	if target == "" {
		if strings.TrimSpace(req.MediaID) != "" {
			return transport.MediaDownloadResult{}, fmt.Errorf("%w: discord attachment media id has no resolvable download url; provide the attachment url", transport.ErrNotSupported)
		}
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: discord attachment url is required", transport.ErrMediaInvalid)
	}
	limit := discordMediaDownloadLimit
	if req.MaxBytes > 0 && req.MaxBytes < limit {
		limit = req.MaxBytes
	}
	timeout := discordMediaDownloadTimeout
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	headers := make(map[string]string, len(req.Headers))
	for name, value := range req.Headers {
		if strings.EqualFold(name, "Authorization") ||
			strings.EqualFold(name, "Proxy-Authorization") ||
			strings.EqualFold(name, "Cookie") {
			continue
		}
		headers[name] = value
	}
	payload, err := transport.HTTPMediaDownload(ctx, transport.HTTPMediaDownloadOptions{
		Client:   a.cfg.HTTPClient,
		URL:      target,
		MaxBytes: limit,
		Timeout:  timeout,
		Headers:  headers,
		Redact:   []string{a.cfg.Token},
	})
	if err != nil {
		return transport.MediaDownloadResult{}, fmt.Errorf("discord: inbound media download: %w", err)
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
