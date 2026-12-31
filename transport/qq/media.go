package qq

// media.go 实现 QQ 官方入站附件下载（#433、#557）。
//
// 共享 HTTP 策略由 transport.HTTPMediaDownload 统一提供（#628 与 media.Fetcher
// 共用同一加固策略）。QQ 群/单聊/频道消息附件携带平台 URL（multimedia CDN），
// 下载时需要应用 access token（Authorization: QQBot <token>）。本方法先获取/
// 复用 access token，再用共享 HTTPMediaDownload 按适配器 HTTP 客户端与重定向/
// TLS/大小/总超时策略下载；token/app secret 与 URL 不出现在错误文本中。QQ 没有
// 按媒体 ID 解析附件的公开 API，因此仅提供 MediaID 时返回 typed ErrNotSupported。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const qqMediaDownloadTimeout = 60 * time.Second

var _ transport.MediaDownloader = (*Adapter)(nil)

// DownloadInboundMedia 实现 transport.MediaDownloader。
func (a *Adapter) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target := strings.TrimSpace(req.URL)
	if target == "" {
		if strings.TrimSpace(req.MediaID) != "" {
			return transport.MediaDownloadResult{}, fmt.Errorf("%w: qq official media id resolution is not supported; provide the attachment url", transport.ErrNotSupported)
		}
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: qq attachment url is required", transport.ErrMediaInvalid)
	}
	parsed, err := url.Parse(target)
	if err != nil || parsed == nil || parsed.Host == "" || parsed.User != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: qq media url is invalid", transport.ErrMediaInvalid)
	}
	if !a.isTrustedMediaURL(parsed) {
		// #902：任意 Segment.URL（尤其转发文本解析出的 URL）不得触发 token
		// 获取或携带 Authorization；凭据头只发送给可信官方/白名单主机。
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: qq media host is not trusted", transport.ErrMediaInvalid)
	}
	timeout := qqMediaDownloadTimeout
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	limit := int64(maxMediaBytes)
	if req.MaxBytes > 0 && req.MaxBytes < limit {
		limit = req.MaxBytes
	}

	token, err := a.accessToken(opCtx)
	if err != nil {
		return transport.MediaDownloadResult{}, a.classifyQQMediaError(opCtx, err)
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
	headers["Authorization"] = "QQBot " + token
	payload, err := transport.HTTPMediaDownload(opCtx, transport.HTTPMediaDownloadOptions{
		Client:   a.client,
		URL:      target,
		MaxBytes: limit,
		Timeout:  timeout,
		Headers:  headers,
		Redact:   []string{token, a.cfg.AppSecret, a.cfg.AppID, target},
	})
	if err != nil {
		return transport.MediaDownloadResult{}, a.classifyQQMediaError(opCtx, fmt.Errorf("qq: inbound media download: %w", err))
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

// classifyQQMediaError 把 token 获取或附件下载失败映射为 typed error，并脱敏
// token、AppSecret、AppID 与 URL。
func (a *Adapter) classifyQQMediaError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%w: %w", transport.ErrMediaDownload, ctxErr)
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", transport.ErrMediaDownload, err)
	}
	if errors.Is(err, transport.ErrMediaTooLarge) {
		return fmt.Errorf("%w", transport.ErrMediaTooLarge)
	}
	var statusErr interface{ HTTPStatus() int }
	if errors.As(err, &statusErr) {
		status := statusErr.HTTPStatus()
		// token 端点响应正文可能回显凭据；错误只保留 HTTP 状态分类。
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return fmt.Errorf("%w: qq media request rejected (http %d)", transport.ErrMediaInvalid, status)
		}
		return fmt.Errorf("%w: qq media request failed (http %d)", transport.ErrMediaDownload, status)
	}
	msg := a.redactQQMediaText(err.Error())
	switch {
	case errors.Is(err, transport.ErrMediaTooLarge):
		return fmt.Errorf("%w: %s", transport.ErrMediaTooLarge, msg)
	case errors.Is(err, transport.ErrMediaInvalid):
		return fmt.Errorf("%w: %s", transport.ErrMediaInvalid, msg)
	case errors.Is(err, transport.ErrMediaDownload):
		return fmt.Errorf("%w: %s", transport.ErrMediaDownload, msg)
	}
	if strings.Contains(err.Error(), "token") && strings.Contains(err.Error(), "response") {
		return fmt.Errorf("%w: qq access token response was invalid", transport.ErrMediaDownload)
	}
	return fmt.Errorf("%w: qq media request failed: %s", transport.ErrMediaDownload, msg)
}

func (a *Adapter) redactQQMediaText(text string) string {
	for _, secret := range []string{a.cfg.AppSecret, a.cfg.AppID} {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
	}
	a.tokenMu.Lock()
	token := a.token
	a.tokenMu.Unlock()
	if token != "" {
		text = strings.ReplaceAll(text, token, "[REDACTED]")
	}
	text = strings.ReplaceAll(text, a.cfg.TokenURL, "[REDACTED]")
	text = strings.ReplaceAll(text, a.cfg.BaseURL, "[REDACTED]")
	return text
}
