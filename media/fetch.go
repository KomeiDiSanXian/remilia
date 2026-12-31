package media

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const defaultDownloadLimit = 32 << 20

// Fetcher 按 URL 下载并写入内容寻址缓存。
//
// #628：Fetcher 不再维护独立的 HTTP 客户端策略，而是统一委托给
// transport.HTTPMediaDownload：只允许 http/https、拒绝 HTTPS→HTTP 降级与
// 超过 5 跳重定向、跨主机重定向剥离敏感头、TLS 最低 1.2、校验
// Content-Length/截断/大小上限、返回 typed 错误并脱敏 URL/密钥。
type Fetcher struct {
	Store    Store
	Client   *http.Client
	MaxBytes int64
	// UserAgent 是非空时附加的 User-Agent 头。
	UserAgent string
}

// NewFetcher 创建使用指定 store 的抓取器。
func NewFetcher(store Store) *Fetcher {
	return &Fetcher{Store: store}
}

// Fetch 是 Fetcher 的便捷入口，适合启动期或工具阶段缓存媒体。
func Fetch(ctx context.Context, store Store, rawURL string, meta Meta) (Ref, error) {
	return (&Fetcher{Store: store}).Fetch(ctx, rawURL, meta)
}

// Fetch 下载 rawURL 并写入缓存。
//
// 所有 URL 下载入口共享 transport.HTTPMediaDownload 的加固策略；下载失败
// 返回 typed error（transport.ErrMediaInvalid/ErrMediaDownload 以及
// ErrTooLarge），URL 解析错误也只返回脱敏后的分类，且错误文本不包含原始
// URL/查询串/userinfo。
func (f *Fetcher) Fetch(ctx context.Context, rawURL string, meta Meta) (Ref, error) {
	if f == nil || f.Store == nil {
		return Ref{}, errors.New("media: fetcher requires a store")
	}
	trimmed := strings.TrimSpace(rawURL)
	parsed, err := url.Parse(trimmed)
	if err != nil {
		// url.Error 会携带完整原始 URL（含查询串/userinfo）；解析失败只返回
		// 固定分类，禁止在错误文本中回显原始 URL 或底层解析细节（#907）。
		return Ref{}, fmt.Errorf("media: parse url: malformed URL: %w", transport.ErrMediaInvalid)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return Ref{}, fmt.Errorf("media: unsupported url scheme %q", parsed.Scheme)
	}
	limit := f.MaxBytes
	if limit <= 0 {
		limit = defaultDownloadLimit
	}
	headers := map[string]string{}
	if f.UserAgent != "" {
		headers["User-Agent"] = f.UserAgent
	}
	payload, err := transport.HTTPMediaDownload(ctx, transport.HTTPMediaDownloadOptions{
		Client:   f.Client,
		URL:      parsed.String(),
		MaxBytes: limit,
		Headers:  headers,
		Redact:   []string{trimmed, parsed.String(), parsed.RequestURI()},
	})
	if err != nil {
		return Ref{}, wrapMediaDownloadError(err)
	}
	if meta.MIME == "" {
		meta.MIME = payload.MIME
	}
	if meta.Name == "" {
		meta.Name = payload.Filename
	}
	meta.SourceURL = parsed.String()
	return f.Store.Put(ctx, payload.Data, meta)
}

// wrapMediaDownloadError 把共享下载器的 typed error 映射为 media 包兼容的
// 错误链与文本，同时保留 transport 哨兵可被 errors.Is 识别。
func wrapMediaDownloadError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, transport.ErrMediaTooLarge) {
		return fmt.Errorf("%w: %w", ErrTooLarge, err)
	}
	if status, ok := errors.AsType[*transport.MediaHTTPStatusError](err); ok {
		return fmt.Errorf("media: download status %d: %w", status.StatusCode, err)
	}
	if errors.Is(err, transport.ErrMediaInvalid) {
		return fmt.Errorf("media: invalid media: %w", err)
	}
	msg := err.Error()
	if _, after, ok := strings.Cut(msg, "read media: "); ok {
		detail := after
		return fmt.Errorf("media: read download: %s: %w", detail, err)
	}
	return fmt.Errorf("media: download: %w", err)
}

// Resolver 把 transport.MediaResolver 与下载缓存组合。
//
// 平台媒体 ID 先解析为 URL，再走与 Fetcher 相同的加固下载路径；同一媒体
// 在平台转换时只需要一次解析/下载。
type Resolver struct {
	Store    Store
	Resolver transport.MediaResolver
	Client   *http.Client
	MaxBytes int64
}

// Resolve 把平台媒体 ID 解析为缓存 Ref。
func (r *Resolver) Resolve(ctx context.Context, mediaID string, meta Meta) (Ref, error) {
	if r == nil || r.Resolver == nil {
		return Ref{}, errors.New("media: resolver is required")
	}
	rawURL, err := r.Resolver.ResolveMedia(ctx, mediaID)
	if err != nil {
		return Ref{}, err
	}
	fetcher := &Fetcher{Store: r.Store, Client: r.Client, MaxBytes: r.MaxBytes}
	return fetcher.Fetch(ctx, rawURL, meta)
}
