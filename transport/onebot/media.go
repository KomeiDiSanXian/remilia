package onebot

// media.go 显式声明 OneBot 不支持统一入站媒体下载接口（#433）。
//
// OneBot 事件段只携带平台 URL/文件名，没有适配器级下载/解密路径；调用方
// 如需缓存可由已有 media.Fetcher 自行下载 URL（与 transport.HTTPMediaDownload
// 共享同一加固策略，#628），但本适配器不能静默返回成功。

import (
	"context"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

var _ transport.MediaDownloader = (*Adapter)(nil)

// DownloadInboundMedia 实现 transport.MediaDownloader：始终返回 typed
// ErrNotSupported，不静默回退到普通 HTTP 下载。
func (a *Adapter) DownloadInboundMedia(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	return transport.MediaDownloadResult{}, fmt.Errorf("%w: onebot inbound media download is not supported", transport.ErrNotSupported)
}
