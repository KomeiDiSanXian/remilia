package discord

// media.go 显式声明 Discord 不支持统一入站媒体下载接口（#433）。
//
// Discord 事件附件携带 CDN URL，适配器当前没有统一下载/解密路径；调用方
// 需要缓存时可显式使用 media.Fetcher（其 URL 下载与 transport.HTTPMediaDownload
// 共享同一加固重定向/TLS/大小/脱敏策略，#628），但本接口不能静默返回成功。

import (
	"context"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

var _ transport.MediaDownloader = (*Adapter)(nil)

// DownloadInboundMedia 实现 transport.MediaDownloader：始终返回 typed
// ErrNotSupported。
func (a *Adapter) DownloadInboundMedia(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	return transport.MediaDownloadResult{}, fmt.Errorf("%w: discord inbound media download is not supported", transport.ErrNotSupported)
}
