package transport

// 适配器共享的入站媒体 HTTP 下载策略（#433）。
//
// 策略要点：
//   - 只允许 http/https；
//   - 默认拒绝 HTTPS→HTTP 降级重定向，最多 5 次跳转；
//   - 跨主机重定向时剥离 Authorization/Cookie 与调用方附加的自定义头；
//   - 默认 HTTP 客户端与自定义 *http.Transport 的 TLS 最低版本为 1.2；
//   - nil/默认 Transport 复用包级共享加固连接池，自定义 *http.Transport 逐次克隆隔离；
//   - 响应体按 MaxBytes 有界读取，Content-Length 超限时提前拒绝；
//   - 超时、取消、截断与策略错误都包装为 typed error；
//   - 错误文本不包含原始 URL 与调用方声明的敏感字符串。

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMediaDownloadMaxBytes 是未指定 MaxBytes 时的默认下载上限。
	DefaultMediaDownloadMaxBytes int64 = 32 << 20
	// DefaultMediaDownloadTimeout 是未指定 Timeout 时的默认下载超时。
	DefaultMediaDownloadTimeout = 30 * time.Second
	maxMediaDownloadRedirects   = 5
	maxMediaErrorBodyBytes      = 4 << 10
)

// MediaHTTPStatusError 是带状态码的 HTTP 媒体下载状态错误。
//
// Unwrap 按 4xx 客户端错误 -> ErrMediaInvalid、其余 -> ErrMediaDownload
// 分类，调用方可以同时通过 errors.As 读取 StatusCode 并保持 typed 判断。
type MediaHTTPStatusError struct {
	StatusCode int
	ClientErr  bool
}

// Error 实现 error。
func (e *MediaHTTPStatusError) Error() string {
	return fmt.Sprintf("http status %d", e.StatusCode)
}

// Unwrap 返回对应的 typed 媒体错误。
func (e *MediaHTTPStatusError) Unwrap() error {
	if e.ClientErr {
		return ErrMediaInvalid
	}
	return ErrMediaDownload
}

// HTTPMediaDownloadOptions 是适配器调用共享 HTTP 下载器的参数。
//
// Client 允许适配器注入自身 TLS/代理/超时策略；Headers 是适配器要求的附加
// 请求头（如 Authorization），跨主机重定向时会被剥离。Redact 是需要在错误
// 文本中替换为 [REDACTED] 的敏感字符串（如 bot token）。
type HTTPMediaDownloadOptions struct {
	Client   *http.Client
	URL      string
	MaxBytes int64
	Timeout  time.Duration
	Headers  map[string]string
	Redact   []string
}

// HTTPMediaPayload 是 HTTP 下载结果。
type HTTPMediaPayload struct {
	Data     []byte
	MIME     string
	Filename string
}

// HTTPMediaDownload 按适配器策略下载 HTTP 媒体。
//
// 返回值只包含已读取的字节与响应元数据；错误均为 typed error，且不会记录
// 密钥、认证头或响应正文。
func HTTPMediaDownload(ctx context.Context, opts HTTPMediaDownloadOptions) (HTTPMediaPayload, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return HTTPMediaPayload{}, fmt.Errorf("%w: %w", ErrMediaDownload, err)
	}
	rawURL := strings.TrimSpace(opts.URL)
	if rawURL == "" {
		return HTTPMediaPayload{}, fmt.Errorf("%w: media url is required", ErrMediaInvalid)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return HTTPMediaPayload{}, fmt.Errorf("%w: malformed media url", ErrMediaInvalid)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return HTTPMediaPayload{}, fmt.Errorf("%w: unsupported media url scheme", ErrMediaInvalid)
	}
	// 原始 URL 与调用方声明的敏感串都在错误文本中脱敏；URL 先替换，
	// 避免 URL 内嵌 token 被拆开后仍残留其余片段。
	secrets := []string{rawURL, parsed.String()}
	secrets = append(secrets, opts.Redact...)

	limit := opts.MaxBytes
	if limit <= 0 {
		limit = DefaultMediaDownloadMaxBytes
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultMediaDownloadTimeout
	}
	dlCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return HTTPMediaPayload{}, fmt.Errorf("%w: build request failed", ErrMediaInvalid)
	}
	headerNames := make([]string, 0, len(opts.Headers))
	for name, value := range opts.Headers {
		if strings.TrimSpace(name) == "" || value == "" {
			continue
		}
		req.Header.Set(name, value)
		headerNames = append(headerNames, name)
	}
	client := mediaHTTPClient(opts.Client, parsed, headerNames)
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, ErrMediaInvalid) {
			return HTTPMediaPayload{}, fmt.Errorf("%w: %s", ErrMediaInvalid, redactMediaText(err.Error(), secrets))
		}
		if errors.Is(err, ErrMediaDownload) {
			return HTTPMediaPayload{}, fmt.Errorf("%w: %s", ErrMediaDownload, redactMediaText(err.Error(), secrets))
		}
		if ctxErr := dlCtx.Err(); ctxErr != nil {
			return HTTPMediaPayload{}, fmt.Errorf("%w: %w", ErrMediaDownload, ctxErr)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return HTTPMediaPayload{}, fmt.Errorf("%w: %w", ErrMediaDownload, err)
		}
		return HTTPMediaPayload{}, fmt.Errorf("%w: request failed: %s", ErrMediaDownload, redactMediaText(err.Error(), secrets))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxMediaErrorBodyBytes))
		clientErr := resp.StatusCode >= 400 && resp.StatusCode < 500 &&
			resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests
		return HTTPMediaPayload{}, &MediaHTTPStatusError{StatusCode: resp.StatusCode, ClientErr: clientErr}
	}
	if resp.ContentLength > limit {
		return HTTPMediaPayload{}, fmt.Errorf("%w", ErrMediaTooLarge)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctxErr := dlCtx.Err(); ctxErr != nil {
			return HTTPMediaPayload{}, fmt.Errorf("%w: %w", ErrMediaDownload, ctxErr)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return HTTPMediaPayload{}, fmt.Errorf("%w: %w", ErrMediaDownload, err)
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return HTTPMediaPayload{}, fmt.Errorf("%w: truncated media response", ErrMediaDownload)
		}
		return HTTPMediaPayload{}, fmt.Errorf("%w: read media: %s", ErrMediaDownload, redactMediaText(err.Error(), secrets))
	}
	if int64(len(data)) > limit {
		return HTTPMediaPayload{}, fmt.Errorf("%w", ErrMediaTooLarge)
	}
	if resp.ContentLength >= 0 && int64(len(data)) < resp.ContentLength {
		return HTTPMediaPayload{}, fmt.Errorf("%w: truncated media response", ErrMediaDownload)
	}

	payload := HTTPMediaPayload{
		Data: data,
		MIME: parseMediaContentType(resp.Header.Get("Content-Type")),
	}
	payload.Filename = mediaFilename(resp.Header.Get("Content-Disposition"), parsed.Path)
	return payload, nil
}

// mediaHTTPClient 克隆客户端并叠加共享重定向/TLS 策略。
func mediaHTTPClient(base *http.Client, initial *url.URL, headerNames []string) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	}
	c.Transport = hardenedMediaTransport(c.Transport)
	customCheck := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxMediaDownloadRedirects {
			return fmt.Errorf("%w: too many redirects", ErrMediaDownload)
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("%w: redirect to unsupported scheme", ErrMediaDownload)
		}
		if initial.Scheme == "https" && req.URL.Scheme == "http" {
			return fmt.Errorf("%w: redirect downgrades https to http", ErrMediaDownload)
		}
		if !sameHTTPHost(initial, req.URL) {
			for _, name := range append([]string{
				"Authorization", "Proxy-Authorization", "Cookie", "Www-Authenticate",
			}, headerNames...) {
				req.Header.Del(name)
			}
		}
		if customCheck != nil {
			if err := customCheck(req, via); err != nil {
				return fmt.Errorf("%w: redirect rejected", ErrMediaDownload)
			}
		}
		return nil
	}
	return &c
}

var (
	hardenedMediaDefaultOnce      sync.Once
	hardenedMediaDefaultTransport http.RoundTripper
)

// hardenedMediaTransport 返回满足最低 TLS 1.2 的 Transport。
//
// 调用方未指定 Transport 或使用 http.DefaultTransport 时，复用包级共享的加固
// 默认 Transport（连接池跨下载复用，#897）；自定义 *http.Transport 仍逐次克隆，
// 确保不修改调用方配置且不同调用相互隔离。不按任意指针缓存自定义 Transport。
func hardenedMediaTransport(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		return sharedHardenedMediaTransport()
	}
	t, ok := rt.(*http.Transport)
	if !ok {
		return rt
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok && t == base {
		return sharedHardenedMediaTransport()
	}
	return cloneHardenedMediaTransport(t)
}

// sharedHardenedMediaTransport 只初始化一次包级默认 Transport（#897）。
func sharedHardenedMediaTransport() http.RoundTripper {
	hardenedMediaDefaultOnce.Do(func() {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			hardenedMediaDefaultTransport = http.DefaultTransport
			return
		}
		hardenedMediaDefaultTransport = cloneHardenedMediaTransport(base)
	})
	return hardenedMediaDefaultTransport
}

// cloneHardenedMediaTransport 克隆 *http.Transport 并确保 TLS 最低版本不低于 1.2。
func cloneHardenedMediaTransport(t *http.Transport) *http.Transport {
	cloned := t.Clone()
	var tlsConfig *tls.Config
	if cloned.TLSClientConfig == nil {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		tlsConfig = cloned.TLSClientConfig.Clone()
		if tlsConfig.MinVersion < tls.VersionTLS12 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
	}
	cloned.TLSClientConfig = tlsConfig
	return cloned
}

func sameHTTPHost(a, b *url.URL) bool {
	return strings.EqualFold(a.Host, b.Host)
}

func parseMediaContentType(raw string) string {
	if raw == "" {
		return ""
	}
	if mediaType, _, err := mime.ParseMediaType(raw); err == nil {
		return mediaType
	}
	return strings.TrimSpace(raw)
}

func mediaFilename(contentDisposition, urlPath string) string {
	if contentDisposition != "" {
		if _, params, err := mime.ParseMediaType(contentDisposition); err == nil {
			if name := sanitizeMediaFilename(params["filename"]); name != "" {
				return name
			}
		}
	}
	base := path.Base(urlPath)
	if base == "." || base == "/" || base == "" {
		return ""
	}
	return sanitizeMediaFilename(base)
}

func sanitizeMediaFilename(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if name == "" {
		return ""
	}
	base := path.Base(name)
	if base == "." || base == "/" {
		return ""
	}
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, base)
	return strings.TrimSpace(cleaned)
}

func redactMediaText(text string, secrets []string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return text
}
