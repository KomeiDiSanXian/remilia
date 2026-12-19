package milky

// media.go 显式声明 Milky 不支持统一入站媒体下载接口（#433）。
//
// Milky 事件段的 resource_id/temp_url 由调用方处理；适配器当前没有统一的
// 下载/解密路径，不能静默回退到普通 HTTP 下载；需要缓存时由调用方使用
// media.Fetcher（与 transport.HTTPMediaDownload 共享同一加固策略，#628）。

import (
	"context"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

var _ transport.MediaDownloader = (*Adapter)(nil)

// DownloadInboundMedia 实现 transport.MediaDownloader：始终返回 typed
// ErrNotSupported。
func (a *Adapter) DownloadInboundMedia(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	return transport.MediaDownloadResult{}, fmt.Errorf("%w: milky inbound media download is not supported", transport.ErrNotSupported)
}
