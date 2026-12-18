package telegram

// media.go 实现 Telegram 入站媒体下载（#433）。
//
// Telegram 事件段只带 file_id；适配器先用 getFile 解析下载路径，再按 Bot API
// 文件 URL 读取字节。URL 含 bot token，因此所有错误文本都会做脱敏处理。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	telegramMediaDownloadLimit   int64 = 50 << 20
	telegramMediaDownloadTimeout       = 60 * time.Second
)

var (
	_ transport.MediaResolver   = (*Adapter)(nil)
	_ transport.MediaDownloader = (*Adapter)(nil)
)

// DownloadInboundMedia 实现 transport.MediaDownloader。
//
// req.MediaID 是 Telegram file_id，通过 getFile 换成文件 URL 后下载；
// req.URL 仅在没有 MediaID 时作为直接媒体地址使用。
func (a *Adapter) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	targetURL := strings.TrimSpace(req.URL)
	mediaID := strings.TrimSpace(req.MediaID)
	if mediaID != "" {
		resolved, err := a.ResolveMedia(ctx, mediaID)
		if err != nil {
			return transport.MediaDownloadResult{}, a.mediaResolveError(ctx, err)
		}
		if strings.TrimSpace(resolved) == "" {
			return transport.MediaDownloadResult{}, fmt.Errorf("%w: telegram getFile returned empty file url", transport.ErrMediaDownload)
		}
		targetURL = resolved
	}
	if targetURL == "" {
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: telegram file id or url is required", transport.ErrMediaInvalid)
	}
	limit := telegramMediaDownloadLimit
	if req.MaxBytes > 0 && req.MaxBytes < limit {
		limit = req.MaxBytes
	}
	timeout := telegramMediaDownloadTimeout
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	payload, err := transport.HTTPMediaDownload(ctx, transport.HTTPMediaDownloadOptions{
		Client:   a.client,
		URL:      targetURL,
		MaxBytes: limit,
		Timeout:  timeout,
		Headers:  req.Headers,
		Redact:   []string{a.cfg.Token},
	})
	if err != nil {
		return transport.MediaDownloadResult{}, err
	}
	mimeType := req.MIME
	if mimeType == "" {
		mimeType = payload.MIME
	}
	filename := req.Filename
	if filename == "" {
		filename = payload.Filename
	}
	return transport.NewMediaDownloadResult(payload.Data, mimeType, filename), nil
}

// mediaResolveError 把 getFile 失败归类为 typed error，并清除 token。
func (a *Adapter) mediaResolveError(ctx context.Context, err error) error {
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%w: %w", transport.ErrMediaDownload, ctxErr)
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", transport.ErrMediaDownload, err)
	}
	if apiErr, ok := errors.AsType[*apiError](err); ok {
		desc := a.redactMediaText(apiErr.Description)
		if apiErr.Code >= 400 && apiErr.Code < 500 &&
			apiErr.Code != http.StatusRequestTimeout && apiErr.Code != http.StatusTooManyRequests {
			return fmt.Errorf("%w: telegram getFile rejected (status %d): %s", transport.ErrMediaInvalid, apiErr.Code, desc)
		}
		return fmt.Errorf("%w: telegram getFile failed (status %d): %s", transport.ErrMediaDownload, apiErr.Code, desc)
	}
	return fmt.Errorf("%w: telegram getFile failed: %s", transport.ErrMediaDownload, a.redactMediaText(err.Error()))
}

func (a *Adapter) redactMediaText(text string) string {
	if a.cfg.Token != "" {
		text = strings.ReplaceAll(text, a.cfg.Token, "[REDACTED]")
	}
	return text
}
