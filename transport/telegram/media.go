package telegram

// media.go 实现 Telegram 入站媒体下载（#433、#544）。
//
// Telegram 事件段只带 file_id；适配器先用 getFile 解析下载路径，再按 Bot API
// 文件 URL 读取字节。req.Timeout 是整个操作的总预算，同时约束 getFile 解析、
// 文件下载与后续处理，不在阶段之间重置；未提供或 <=0 时使用适配器默认超时。
// URL 含 bot token，因此超时/取消错误只返回规范化的 context 错误，所有错误
// 文本都会做脱敏处理，不包含 bot token 或媒体 URL。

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

// effectiveMediaDownloadTimeout 计算本次入站媒体操作的总超时预算。
//
// req.Timeout <= 0 时使用适配器默认值 telegramMediaDownloadTimeout；
// 正值只能收紧默认上限，保持既有适配器语义。
func effectiveMediaDownloadTimeout(requested time.Duration) time.Duration {
	if requested > 0 && requested < telegramMediaDownloadTimeout {
		return requested
	}
	return telegramMediaDownloadTimeout
}

// DownloadInboundMedia 实现 transport.MediaDownloader。
//
// req.MediaID 是 Telegram file_id，通过 getFile 换成文件 URL 后下载；
// req.URL 仅在没有 MediaID 时作为直接媒体地址使用。整个解析 + 下载 + 后续
// 处理共享同一个 context.WithTimeout 截止时间，返回前必定 cancel。
func (a *Adapter) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := effectiveMediaDownloadTimeout(req.Timeout)
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	targetURL := strings.TrimSpace(req.URL)
	mediaID := strings.TrimSpace(req.MediaID)
	if mediaID != "" {
		resolved, err := a.ResolveMedia(opCtx, mediaID)
		if err != nil {
			return transport.MediaDownloadResult{}, a.mediaResolveError(opCtx, err)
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
	payload, err := transport.HTTPMediaDownload(opCtx, transport.HTTPMediaDownloadOptions{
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

// mediaResolveError 把 getFile 失败归类为 typed error，并清除 token/媒体 URL。
//
// 超时与取消统一映射为只含 context 哨兵的 typed error，避免 *url.Error
// 把含 token 的 Bot API URL 带入错误文本或日志。
func (a *Adapter) mediaResolveError(ctx context.Context, err error) error {
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%w: %w", transport.ErrMediaDownload, ctxErr)
		}
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: %w", transport.ErrMediaDownload, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) || mediaTimeoutError(err) {
		return fmt.Errorf("%w: %w", transport.ErrMediaDownload, context.DeadlineExceeded)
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

func mediaTimeoutError(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

func (a *Adapter) redactMediaText(text string) string {
	if a.cfg.Token != "" {
		text = strings.ReplaceAll(text, a.cfg.Token, "[REDACTED]")
	}
	return text
}
