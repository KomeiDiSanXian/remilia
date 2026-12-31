package milky

// media.go 实现 Milky 入站媒体下载（#433、#557）。
//
// 共享 HTTP 策略由 transport.HTTPMediaDownload 统一提供（#628 与 media.Fetcher
// 共用同一加固策略）；事件段通常携带 temp_url（临时资源链接）或 resource_id：
//   - temp_url 为 http(s) 时直接按共享 HTTP 策略下载，不向第三方 CDN 发送
//     access token；
//   - resource_id（或请求 MediaID）通过 get_resource_temp_url API 换取临时 URL
//     后再下载；API 使用适配器的 BaseURL/AccessToken/HTTPClient；
//   - 解析与下载共享同一总超时预算，错误为 typed error 且脱敏 access token/URL。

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
	milkyMediaDownloadLimit   int64 = 100 << 20
	milkyMediaDownloadTimeout       = 60 * time.Second
)

var _ transport.MediaDownloader = (*Adapter)(nil)

// DownloadInboundMedia 实现 transport.MediaDownloader。
func (a *Adapter) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := milkyMediaDownloadTimeout
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	limit := milkyMediaDownloadLimit
	if req.MaxBytes > 0 && req.MaxBytes < limit {
		limit = req.MaxBytes
	}

	target := strings.TrimSpace(req.URL)
	mediaID := strings.TrimSpace(req.MediaID)
	if !isHTTPMediaURL(target) {
		resourceID := mediaID
		if resourceID == "" {
			resourceID = target
		}
		if resourceID == "" {
			return transport.MediaDownloadResult{}, fmt.Errorf("%w: milky media url or resource id is required", transport.ErrMediaInvalid)
		}
		resolved, err := a.resolveMilkyResourceURL(opCtx, resourceID)
		if err != nil {
			return transport.MediaDownloadResult{}, err
		}
		target = resolved
	}
	if !isHTTPMediaURL(target) {
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: milky media url is invalid", transport.ErrMediaInvalid)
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
	payload, err := transport.HTTPMediaDownload(opCtx, transport.HTTPMediaDownloadOptions{
		Client:   a.client,
		URL:      target,
		MaxBytes: limit,
		Timeout:  timeout,
		Headers:  headers,
		Redact:   []string{a.cfg.AccessToken, target},
	})
	if err != nil {
		return transport.MediaDownloadResult{}, fmt.Errorf("milky: inbound media download: %w", err)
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

func isHTTPMediaURL(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
}

func (a *Adapter) resolveMilkyResourceURL(ctx context.Context, resourceID string) (string, error) {
	var out struct {
		URL     string `json:"url"`
		TempURL string `json:"temp_url"`
	}
	err := a.call(ctx, "get_resource_temp_url", map[string]any{"resource_id": resourceID}, &out)
	if err != nil {
		return "", a.classifyMilkyMediaResolveError(ctx, err)
	}
	target := strings.TrimSpace(out.URL)
	if target == "" {
		target = strings.TrimSpace(out.TempURL)
	}
	if target == "" {
		return "", fmt.Errorf("%w: milky get_resource_temp_url returned empty url", transport.ErrMediaDownload)
	}
	if !isHTTPMediaURL(target) {
		return "", fmt.Errorf("%w: milky get_resource_temp_url returned unsupported url scheme", transport.ErrMediaDownload)
	}
	return target, nil
}

func (a *Adapter) classifyMilkyMediaResolveError(ctx context.Context, err error) error {
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%w: %w", transport.ErrMediaDownload, ctxErr)
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", transport.ErrMediaDownload, err)
	}
	if errors.Is(err, transport.ErrNotSupported) {
		return fmt.Errorf("%w: milky get_resource_temp_url is not supported", transport.ErrNotSupported)
	}
	if apiErr, ok := errors.AsType[*apiError](err); ok {
		// 仅保留状态/业务码分类，不把服务端 message/正文拼入错误（可能回显凭据）。
		switch {
		case apiErr.status == http.StatusUnauthorized || apiErr.status == http.StatusForbidden ||
			apiErr.retcode == http.StatusUnauthorized || apiErr.retcode == http.StatusForbidden:
			return fmt.Errorf("%w: milky media resolve rejected (http %d, retcode %d)", transport.ErrMediaInvalid, apiErr.status, apiErr.retcode)
		case apiErr.status >= 400 && apiErr.status < 500 && apiErr.status != http.StatusRequestTimeout && apiErr.status != http.StatusTooManyRequests:
			return fmt.Errorf("%w: milky media resolve rejected (http %d)", transport.ErrMediaInvalid, apiErr.status)
		case apiErr.retcode >= 400 && apiErr.retcode < 500:
			return fmt.Errorf("%w: milky media resolve rejected (retcode %d)", transport.ErrMediaInvalid, apiErr.retcode)
		default:
			return fmt.Errorf("%w: milky media resolve failed (http %d, retcode %d)", transport.ErrMediaDownload, apiErr.status, apiErr.retcode)
		}
	}
	return fmt.Errorf("%w: milky media resolve failed: %s", transport.ErrMediaDownload, a.redactMilkyMediaText(err.Error()))
}

func (a *Adapter) redactMilkyMediaText(text string) string {
	for _, secret := range []string{a.cfg.AccessToken, a.cfg.BaseURL} {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return text
}
