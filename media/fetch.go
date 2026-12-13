package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const defaultDownloadLimit = 32 << 20

// Fetcher 把 URL 下载为内容寻址引用；下载到的字节只进入 Store，不进入
// event/effect/outbox。
type Fetcher struct {
	Store    Store
	Client   *http.Client
	MaxBytes int64
	// UserAgent 非空时作为下载请求头。
	UserAgent string
}

// NewFetcher 创建下载器；store 必须非空。
func NewFetcher(store Store) *Fetcher {
	return &Fetcher{Store: store}
}

// Fetch 是 Fetcher 的包级便捷入口，适合适配器在入站阶段缓存媒体。
func Fetch(ctx context.Context, store Store, rawURL string, meta Meta) (Ref, error) {
	return (&Fetcher{Store: store}).Fetch(ctx, rawURL, meta)
}

// Fetch 下载 rawURL 并写入缓存。
//
// 只接受 http/https；超过 MaxBytes（默认 32MiB）时返回 ErrTooLarge。
func (f *Fetcher) Fetch(ctx context.Context, rawURL string, meta Meta) (Ref, error) {
	if f == nil || f.Store == nil {
		return Ref{}, errors.New("media: fetcher requires a store")
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return Ref{}, fmt.Errorf("media: parse url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return Ref{}, fmt.Errorf("media: unsupported url scheme %q", parsed.Scheme)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return Ref{}, err
	}
	if f.UserAgent != "" {
		req.Header.Set("User-Agent", f.UserAgent)
	}
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return Ref{}, fmt.Errorf("media: download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Ref{}, fmt.Errorf("media: download status %d", resp.StatusCode)
	}
	limit := f.MaxBytes
	if limit <= 0 {
		limit = defaultDownloadLimit
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return Ref{}, fmt.Errorf("media: read download: %w", err)
	}
	if int64(len(data)) > limit {
		return Ref{}, ErrTooLarge
	}
	if meta.MIME == "" {
		meta.MIME = resp.Header.Get("Content-Type")
		if parsedMediaType, _, parseErr := mime.ParseMediaType(meta.MIME); parseErr == nil {
			meta.MIME = parsedMediaType
		}
	}
	if meta.Name == "" {
		name := path.Base(parsed.Path)
		if name != "." && name != "/" {
			meta.Name = name
		}
	}
	meta.SourceURL = parsed.String()
	return f.Store.Put(ctx, data, meta)
}

// Resolver 是 transport.MediaResolver + 下载缓存的组合。
//
// 平台媒体 ID 先换成 URL，再按内容哈希落盘；同一媒体跨平台转发时只需要
// 一次解析/下载。
type Resolver struct {
	Store    Store
	Resolver transport.MediaResolver
	Client   *http.Client
	MaxBytes int64
}

// Resolve 把平台媒体 ID 解析并缓存为 Ref。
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
