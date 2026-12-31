package onebot

// media.go 实现 OneBot v11 入站媒体下载（#433、#557）。
//
// 共享 HTTP 策略由 transport.HTTPMediaDownload 统一提供（#628 与 media.Fetcher
// 共用同一加固策略）。三种接入模式（reverse / forward / http_post）都支持：
//   - 事件携带的 http(s) 媒体 URL 直接按共享 HTTP 策略下载；
//   - 仅携带 file/file_id（无 URL）时通过 OneBot API 解析下载地址：
//     先尝试 get_file，再按请求提示（MIME/文件名）回退 get_image / get_record；
//   - API 返回 base64 时按字节上限解码后返回。
//
// 调用方 Headers 中的认证头不会覆盖适配器策略；错误分类为 typed error 并脱敏
// access token / URL / 响应正文，不读取本地路径，也不静默回退到普通 HTTP。

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	onebotMediaDownloadLimit   int64 = 50 << 20
	onebotMediaDownloadTimeout       = 30 * time.Second
)

var _ transport.MediaDownloader = (*Adapter)(nil)

type onebotMediaResult struct {
	URL      string `json:"url"`
	File     string `json:"file"`
	FileName string `json:"file_name"`
	Base64   string `json:"base64"`
}

// DownloadInboundMedia 实现 transport.MediaDownloader。
func (a *Adapter) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := onebotMediaDownloadTimeout
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	limit := onebotMediaDownloadLimit
	if req.MaxBytes > 0 && req.MaxBytes < limit {
		limit = req.MaxBytes
	}
	rawURL := strings.TrimSpace(req.URL)
	mediaID := strings.TrimSpace(req.MediaID)
	if rawURL == "" && mediaID == "" {
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: onebot media id or url is required", transport.ErrMediaInvalid)
	}

	// 事件 URL 已是可直接下载的 http(s) 地址时直接下载；否则把它当作
	// 平台 file 标识（常见于只携带 file/file_id 的实现）走 API 解析。
	if isHTTPMediaURL(rawURL) {
		return a.downloadOneBotURL(opCtx, req, rawURL, limit, timeout)
	}
	resolveID := mediaID
	if resolveID == "" {
		resolveID = rawURL
	}
	if resolveID == "" {
		return transport.MediaDownloadResult{}, fmt.Errorf("%w: onebot media id or url is required", transport.ErrMediaInvalid)
	}
	if isHTTPMediaURL(resolveID) {
		return a.downloadOneBotURL(opCtx, req, resolveID, limit, timeout)
	}
	return a.resolveAndDownloadOneBotMedia(opCtx, req, resolveID, limit, timeout)
}

func isHTTPMediaURL(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
}

func (a *Adapter) downloadOneBotURL(ctx context.Context, req transport.MediaDownloadRequest, target string, limit int64, timeout time.Duration) (transport.MediaDownloadResult, error) {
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
		Client:   a.httpClient(),
		URL:      target,
		MaxBytes: limit,
		Timeout:  timeout,
		Headers:  headers,
		Redact:   []string{a.cfg.AccessToken},
	})
	if err != nil {
		return transport.MediaDownloadResult{}, fmt.Errorf("onebot: inbound media download: %w", err)
	}
	if int64(len(payload.Data)) > limit {
		return transport.MediaDownloadResult{}, fmt.Errorf("%w", transport.ErrMediaTooLarge)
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

func (a *Adapter) resolveAndDownloadOneBotMedia(ctx context.Context, req transport.MediaDownloadRequest, id string, limit int64, timeout time.Duration) (transport.MediaDownloadResult, error) {
	attempts := onebotResolveActions(req)
	var lastErr error
	for _, action := range attempts {
		if err := ctx.Err(); err != nil {
			return transport.MediaDownloadResult{}, fmt.Errorf("%w: %w", transport.ErrMediaDownload, err)
		}
		var resolved onebotMediaResult
		params := map[string]any{"file": id, "file_id": id}
		if action == "get_record" {
			params["out_format"] = ""
		}
		if err := a.callAPI(ctx, action, params, &resolved); err != nil {
			// 某些实现不支持 get_file 扩展时继续尝试其它 action；其它错误保留。
			if errors.Is(err, transport.ErrNotSupported) {
				lastErr = err
				continue
			}
			return transport.MediaDownloadResult{}, a.classifyOneBotMediaResolveError(ctx, id, action, err)
		}
		if isHTTPMediaURL(resolved.URL) {
			return a.downloadOneBotURL(ctx, req, resolved.URL, limit, timeout)
		}
		if isHTTPMediaURL(resolved.File) {
			return a.downloadOneBotURL(ctx, req, resolved.File, limit, timeout)
		}
		if b64 := strings.TrimSpace(resolved.Base64); b64 != "" {
			raw, err := decodeOneBotBase64(b64)
			if err != nil {
				return transport.MediaDownloadResult{}, fmt.Errorf("%w: onebot %s returned invalid base64 media", transport.ErrMediaDownload, action)
			}
			if int64(len(raw)) > limit {
				return transport.MediaDownloadResult{}, fmt.Errorf("%w", transport.ErrMediaTooLarge)
			}
			mimeType := req.MIME
			if mimeType == "" && len(raw) > 0 {
				mimeType = http.DetectContentType(raw)
			}
			filename := firstNonEmpty(req.Filename, resolved.FileName)
			return transport.NewOwnedMediaDownloadResult(raw, mimeType, filename), nil
		}
		// 返回了本地路径或空字段：不能静默读取本机文件或把路径当 URL。
		lastErr = fmt.Errorf("%w: onebot %s returned no downloadable media url", transport.ErrMediaDownload, action)
	}
	if lastErr != nil {
		if errors.Is(lastErr, transport.ErrNotSupported) {
			return transport.MediaDownloadResult{}, fmt.Errorf("%w: onebot media resolution is not supported", transport.ErrNotSupported)
		}
		return transport.MediaDownloadResult{}, a.redactOneBotError(lastErr)
	}
	return transport.MediaDownloadResult{}, fmt.Errorf("%w: onebot media resolution failed", transport.ErrMediaDownload)
}

func onebotResolveActions(req transport.MediaDownloadRequest) []string {
	hint := strings.ToLower(strings.TrimSpace(req.MIME))
	name := strings.ToLower(strings.TrimSpace(req.Filename))
	isImage := strings.HasPrefix(hint, "image/") || hasAnySuffix(name, ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp")
	isAudio := strings.HasPrefix(hint, "audio/") || strings.HasPrefix(hint, "video/ogg") || hasAnySuffix(name, ".mp3", ".amr", ".silk", ".wav", ".ogg", ".flac")
	switch {
	case isImage:
		return []string{"get_image", "get_file", "get_record"}
	case isAudio:
		return []string{"get_record", "get_file", "get_image"}
	default:
		return []string{"get_file", "get_image", "get_record"}
	}
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, suffix := range suffixes {
		if strings.HasSuffix(s, suffix) {
			return true
		}
	}
	return false
}

func decodeOneBotBase64(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if prefix, ok := strings.CutPrefix(raw, "base64://"); ok {
		raw = prefix
	}
	if raw == "" {
		return nil, errors.New("empty base64")
	}
	// 兼容 RawStdEncoding（部分实现省略 padding）。
	if data, err := base64.StdEncoding.DecodeString(raw); err == nil {
		return data, nil
	}
	return base64.RawStdEncoding.DecodeString(raw)
}

func (a *Adapter) classifyOneBotMediaResolveError(ctx context.Context, id, action string, err error) error {
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%w: %w", transport.ErrMediaDownload, ctxErr)
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", transport.ErrMediaDownload, err)
	}
	if errors.Is(err, transport.ErrNotSupported) {
		return fmt.Errorf("%w: onebot %s is not supported", transport.ErrNotSupported, action)
	}
	if apiErr, ok := errors.AsType[*apiCallError](err); ok {
		// 不把实现方返回的消息/响应正文拼入错误，避免回显 token 或敏感数据。
		if apiErr.retcode == http.StatusUnauthorized || apiErr.retcode == http.StatusForbidden ||
			(apiErr.retcode >= 400 && apiErr.retcode < 500 && !isUnsupportedAction(apiErr.retcode, apiErr.message)) {
			return fmt.Errorf("%w: onebot %s rejected media %s (retcode %d)", transport.ErrMediaInvalid, action, redactedOneBotID(id), apiErr.retcode)
		}
		return fmt.Errorf("%w: onebot %s failed for media %s (retcode %d)", transport.ErrMediaDownload, action, redactedOneBotID(id), apiErr.retcode)
	}
	return fmt.Errorf("%w: onebot %s failed for media %s: %s", transport.ErrMediaDownload, action, redactedOneBotID(id), a.redactOneBotText(err.Error()))
}

func redactedOneBotID(id string) string {
	if isHTTPMediaURL(id) {
		return "[url]"
	}
	if id == "" {
		return "[empty]"
	}
	return "[media-id]"
}

func (a *Adapter) redactOneBotText(text string) string {
	if a.cfg.AccessToken != "" {
		text = strings.ReplaceAll(text, a.cfg.AccessToken, "[REDACTED]")
	}
	return text
}

func (a *Adapter) redactOneBotError(err error) error {
	if err == nil {
		return nil
	}
	// 保留 typed sentinel，仅替换敏感文本。
	if errors.Is(err, transport.ErrMediaTooLarge) {
		return fmt.Errorf("%w", transport.ErrMediaTooLarge)
	}
	if errors.Is(err, transport.ErrMediaInvalid) {
		return fmt.Errorf("%w: %s", transport.ErrMediaInvalid, a.redactOneBotText(err.Error()))
	}
	return fmt.Errorf("%w: %s", transport.ErrMediaDownload, a.redactOneBotText(err.Error()))
}
