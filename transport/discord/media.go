package discord

// media.go 显式声明 Discord 不支持统一入站媒体下载接口（#433）。
//
// Discord 事件附件携带 CDN URL，适配器当前没有统一下载/解密路径；调用方
// 需要缓存时可显式使用 media.Fetcher，但本接口不能静默返回成功。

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
