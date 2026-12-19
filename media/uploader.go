package media

import (
	"context"
	"errors"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Uploader 在 transport.MediaUploader 之上增加内容寻址缓存与上传结果缓存。
//
// 平台适配器仍然实现自己的 UploadMedia；调用方只需把适配器包一层：
//
//	up := media.NewUploader(media.UploaderConfig{Store: store, Cache: cache, Uploader: adapter})
//	id, err := up.Upload(ctx, platform, account, transport.Media{Hash: hash})
//
// 相同 (platform, account, sha256) 只会调用一次适配器；跨平台转发时可以用
// Hash 从 Store 取回字节，不再依赖可能已经过期的平台 URL。
type Uploader struct {
	Store    Store
	Cache    *UploadCache
	Uploader transport.MediaUploader
	Fetcher  *Fetcher
}

// UploaderFunc 让函数满足 transport.MediaUploader。
//
// 适配器在包装内部上传路径时使用它，避免包装器递归调用自身：
//
//	wrapper, _ := media.NewUploader(media.UploaderConfig{
//	    Store: cache.Store, Cache: cache.Uploads,
//	    Uploader: media.UploaderFunc(func(ctx context.Context, m transport.Media) (string, error) {
//	        return adapter.uploadRaw(ctx, m)
//	    }),
//	})
type UploaderFunc func(context.Context, transport.Media) (string, error)

// UploadMedia 实现 transport.MediaUploader。
func (f UploaderFunc) UploadMedia(ctx context.Context, m transport.Media) (string, error) {
	return f(ctx, m)
}

// UploaderConfig 是 Uploader 的构造参数。
type UploaderConfig struct {
	Store    Store
	Cache    *UploadCache
	Uploader transport.MediaUploader
	// Fetcher 覆盖 URL 下载器；nil 时按 Store 创建。
	Fetcher *Fetcher
}

// NewUploader 创建上传包装器。
func NewUploader(cfg UploaderConfig) (*Uploader, error) {
	if cfg.Uploader == nil {
		return nil, errors.New("media: transport.MediaUploader is required")
	}
	if cfg.Store == nil && cfg.Cache == nil {
		return nil, errors.New("media: uploader requires a store or upload cache")
	}
	return &Uploader{
		Store:    cfg.Store,
		Cache:    cfg.Cache,
		Uploader: cfg.Uploader,
		Fetcher:  cfg.Fetcher,
	}, nil
}

// Uploader 返回绑定到该缓存的上传包装器。
func (c *Cache) Uploader(up transport.MediaUploader) *Uploader {
	wrapper, err := NewUploader(UploaderConfig{
		Store:    c.Store,
		Cache:    c.Uploads,
		Uploader: up,
	})
	if err != nil {
		return nil
	}
	return wrapper
}

// Upload 是包级便捷入口，等价于构造临时 Uploader 后调用其 Upload。
func Upload(ctx context.Context, store Store, cache *UploadCache, uploader transport.MediaUploader, platform, account string, m transport.Media) (string, error) {
	wrapper, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: uploader})
	if err != nil {
		return "", err
	}
	return wrapper.Upload(ctx, platform, account, m)
}

// Upload 返回平台媒体 ID/URL；命中缓存时不会调用适配器。
func (u *Uploader) Upload(ctx context.Context, platform, account string, m transport.Media) (string, error) {
	if u == nil || u.Uploader == nil {
		return "", errors.New("media: uploader is not configured")
	}
	if platform == "" || account == "" {
		return "", errors.New("media: platform and account are required")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// #377：hash 已知时先查上传缓存。内容可能已被 GC/TTL 驱逐，但缓存的
	// platform media_id/URL 仍足以完成发送，不能先让 Store.Get 报 not found。
	if m.Hash != "" && u.Cache != nil {
		normalized, err := NormalizeHash(m.Hash)
		if err != nil {
			return "", err
		}
		if value, ok := u.cachedValue(ctx, platform, account, normalized); ok {
			return value, nil
		}
	}
	hash, data, err := u.resolve(ctx, m)
	if err != nil {
		return "", err
	}
	if value, ok := u.cachedValue(ctx, platform, account, hash); ok {
		return value, nil
	}
	if data == nil && u.Store != nil {
		data, err = u.Store.Get(ctx, Ref{Hash: hash})
		if err != nil {
			return "", err
		}
	}
	if data == nil {
		return "", fmt.Errorf("media: no bytes for %s", hash)
	}
	out, err := u.Uploader.UploadMedia(ctx, transport.Media{
		Data: data,
		URL:  m.URL,
		MIME: m.MIME,
		Name: m.Name,
		Size: int64(len(data)),
		Hash: hash,
	})
	if err != nil {
		return "", err
	}
	if out == "" {
		return "", errors.New("media: uploader returned an empty media id")
	}
	if u.Cache != nil {
		// 缓存写失败只影响下次是否重复上传，不影响本次发送。
		_ = u.Cache.RememberContext(ctx, platform, account, hash, out)
	}
	return out, nil
}

// cachedValue 查询上传缓存中可直接发送的 media_id/URL；哈希非法或未命中返回 false。
func (u *Uploader) cachedValue(ctx context.Context, platform, account, hash string) (string, bool) {
	if u == nil || u.Cache == nil || hash == "" {
		return "", false
	}
	entry, ok := u.Cache.LookupContext(ctx, platform, account, hash)
	if !ok {
		return "", false
	}
	value := entry.Value()
	if value == "" {
		return "", false
	}
	return value, true
}

// resolve 返回内容哈希与对应字节；必要时下载 URL 并写入缓存。
func (u *Uploader) resolve(ctx context.Context, m transport.Media) (string, []byte, error) {
	if len(m.Data) != 0 {
		hash := HashBytes(m.Data)
		if u.Store != nil {
			// 缓存是辅助能力：写缓存失败（磁盘满/权限等）不阻断本次上传。
			if ref, err := u.Store.Put(ctx, m.Data, Meta{MIME: m.MIME, Name: m.Name, SourceURL: m.URL}); err == nil {
				hash = ref.Hash
			}
		}
		return hash, m.Data, nil
	}
	hash := ""
	if m.Hash != "" {
		normalized, err := NormalizeHash(m.Hash)
		if err != nil {
			return "", nil, err
		}
		hash = normalized
	}
	if hash == "" && m.URL != "" {
		if finder, ok := u.Store.(interface {
			LookupURL(context.Context, string) (Ref, bool)
		}); ok {
			if ref, found := finder.LookupURL(ctx, m.URL); found {
				hash = ref.Hash
			}
		}
	}
	if hash != "" && u.Store != nil {
		data, err := u.Store.Get(ctx, Ref{Hash: hash})
		if err == nil {
			return hash, data, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return "", nil, err
		}
	}
	if m.URL != "" {
		fetcher := u.Fetcher
		if fetcher == nil {
			fetcher = &Fetcher{Store: u.Store}
		}
		ref, err := fetcher.Fetch(ctx, m.URL, Meta{MIME: m.MIME, Name: m.Name})
		if err != nil {
			return "", nil, err
		}
		if u.Store == nil {
			return ref.Hash, nil, nil
		}
		data, err := u.Store.Get(ctx, ref)
		if err != nil {
			return "", nil, err
		}
		return ref.Hash, data, nil
	}
	if hash != "" {
		return "", nil, ErrNotFound
	}
	return "", nil, errors.New("media: media requires data, hash or url")
}
