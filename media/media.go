// Package media 提供 v2 的内容寻址媒体缓存（#238）。
//
// 媒体字节按 sha256(内容) 去重后保存在本地文件系统的分片目录中，可选的
// Backend 用于镜像到对象存储。缓存只保存媒体字节与引用元数据；effect/outbox
// 只携带 hash/URL/平台媒体 ID，永远不会写入媒体字节。
package media

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

var (
	// ErrNotFound 表示缓存中没有该内容。
	ErrNotFound = errors.New("media: not found")
	// ErrTooLarge 表示单个对象超过 max_bytes，或者下载超过上限。
	ErrTooLarge = errors.New("media: object exceeds max_bytes")
	// ErrInvalidHash 表示引用中的 hash 不是 sha256 十六进制摘要。
	ErrInvalidHash = errors.New("media: invalid sha256 hash")
	// ErrNoKey 表示缓存内容已加密，但当前配置没有提供 encrypt_key。
	ErrNoKey = errors.New("media: cache is encrypted but no encrypt_key is configured")
	// ErrClosed 表示缓存已经关闭。
	ErrClosed = errors.New("media: store closed")
)

const (
	hashPrefix    = "sha256:"
	indexVersion  = 1
	dirPerm       = 0o700
	filePerm      = 0o600
	shardLen      = 2
	shardParts    = 2
	sha256HexSize = 2 * sha256.Size
)

// Ref 是内容寻址的媒体引用。
//
// Hash 是 64 位十六进制 sha256 摘要（不含 "sha256:" 前缀）；读写时也接受
// 带前缀的历史写法。Size 是可选的字节数，MIME/Name 是可选的展示元数据。
type Ref struct {
	Hash string `json:"hash"`
	Size int64  `json:"size,omitempty"`
	MIME string `json:"mime,omitempty"`
	Name string `json:"name,omitempty"`
}

// Meta 是写入缓存时可选的元数据。
type Meta struct {
	MIME string
	Name string
	// SourceURL 记录对象最近一次下载/引用来源，供 Uploader 在 URL 未过期
	// 但尚未知 hash 时复用；它不是平台媒体 ID。
	SourceURL string
	// SourceKey 是可选的入站来源索引键（#433，由 InboundDownloader 生成，
	// 通常是不含密钥明文的摘要），用于同一来源重复下载时命中内容缓存。
	SourceKey string
}

// Entry 是缓存条目快照。
type Entry struct {
	Ref
	Created   time.Time `json:"created,omitzero"`
	Accessed  time.Time `json:"accessed,omitzero"`
	Expires   time.Time `json:"expires,omitzero"`
	Hits      uint64    `json:"hits,omitempty"`
	SourceURL string    `json:"source_url,omitempty"`
	SourceKey string    `json:"source_key,omitempty"`
}

// Stats 是缓存统计快照，供 metrics/诊断使用。
type Stats struct {
	Entries    int    `json:"entries"`
	Bytes      int64  `json:"bytes"`
	MaxBytes   int64  `json:"max_bytes,omitempty"`
	MaxEntries int    `json:"max_entries,omitempty"`
	Hits       uint64 `json:"hits"`
	Misses     uint64 `json:"misses"`
	Evictions  uint64 `json:"evictions"`
	Expired    uint64 `json:"expired"`

	// 入站下载/解密统计（#433）；由 media.InboundDownloader 在 FileStore 上累加。
	InboundAttempts  uint64 `json:"inbound_attempts,omitempty"`
	InboundSuccess   uint64 `json:"inbound_success,omitempty"`
	InboundFailures  uint64 `json:"inbound_failures,omitempty"`
	InboundCacheHits uint64 `json:"inbound_cache_hits,omitempty"`
	InboundBytes     int64  `json:"inbound_bytes,omitempty"`
}

// GCResult 是一次垃圾回收的结果。
type GCResult struct {
	// Removed 是删除的对象总数（过期 + 超限 + 孤儿）。
	Removed int   `json:"removed"`
	Bytes   int64 `json:"bytes"`
	Expired int   `json:"expired"`
	Evicted int   `json:"evicted"`
	Orphans int   `json:"orphans"`
}

// Backend 是可选的对象存储后端（例如 S3/OSS 适配器）。
//
// Put 接收的是已经按 at-rest 配置处理过的字节（加密开启时为密文）；
// 实现只要保证按 Ref.Hash 存取即可，不需要理解内容。
type Backend interface {
	Put(ctx context.Context, ref Ref, data []byte) error
	Get(ctx context.Context, ref Ref) ([]byte, error)
	Delete(ctx context.Context, ref Ref) error
}

// Store 是内容寻址媒体缓存接口。
type Store interface {
	Put(ctx context.Context, data []byte, meta Meta) (Ref, error)
	Get(ctx context.Context, ref Ref) ([]byte, error)
	Open(ctx context.Context, ref Ref) (io.ReadCloser, error)
	Stat(ctx context.Context, ref Ref) (Entry, error)
	Delete(ctx context.Context, ref Ref) error
	GC(ctx context.Context, now time.Time) (GCResult, error)
	Stats() Stats
}

// HashBytes 返回内容的小写十六进制 sha256 摘要。
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// NormalizeHash 把 hash 归一化为 64 位小写十六进制；接受可选的 "sha256:" 前缀。
func NormalizeHash(hash string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(hash))
	h = strings.TrimPrefix(h, hashPrefix)
	if len(h) != sha256HexSize {
		return "", ErrInvalidHash
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", ErrInvalidHash
	}
	return h, nil
}

// normalizeRef 校验并归一化引用；不修改原引用。
func normalizeRef(ref Ref) (Ref, error) {
	hash, err := NormalizeHash(ref.Hash)
	if err != nil {
		return Ref{}, err
	}
	ref.Hash = hash
	return ref, nil
}

// DecodeKey 解析 encrypt_key 配置。
//
// 支持 base64（标准/Raw/URL 变体）、hex，以及长度正好是 16/24/32 字节的
// 原始字符串。错误信息不会包含密钥本身。
func DecodeKey(encoded string) ([]byte, error) {
	s := strings.TrimSpace(encoded)
	if s == "" {
		return nil, nil
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "hex:"):
		key, err := hex.DecodeString(s[len("hex:"):])
		if err != nil {
			return nil, errors.New("media: encrypt_key is not valid hex")
		}
		return validateKey(key)
	case strings.HasPrefix(lower, "base64:"):
		return decodeBase64Key(s[len("base64:"):])
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if key, err := enc.DecodeString(s); err == nil {
			if _, ok := keyLengthOK(len(key)); ok {
				return key, nil
			}
		}
	}
	if key, err := hex.DecodeString(s); err == nil {
		if _, ok := keyLengthOK(len(key)); ok {
			return key, nil
		}
	}
	if len(s) == 16 || len(s) == 24 || len(s) == 32 {
		return []byte(s), nil
	}
	return nil, errors.New("media: encrypt_key must be base64/hex with 16, 24 or 32 decoded bytes")
}

func decodeBase64Key(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		if key, err := enc.DecodeString(strings.TrimSpace(s)); err == nil {
			return validateKey(key)
		}
	}
	return nil, errors.New("media: encrypt_key is not valid base64")
}

func validateKey(key []byte) ([]byte, error) {
	if _, ok := keyLengthOK(len(key)); !ok {
		return nil, fmt.Errorf("media: encrypt_key must decode to 16, 24 or 32 bytes, got %d", len(key))
	}
	return key, nil
}

func keyLengthOK(n int) (int, bool) {
	switch n {
	case 16, 24, 32:
		return n, true
	default:
		return 0, false
	}
}

// Cache 组合内容寻址存储与平台上传缓存。
//
// 插件通过 plugin.ServiceMedia 拿到的是 *media.Cache，可以同时使用
// Store 与 Uploads；运行时只依赖 Store 接口。
type Cache struct {
	Store   Store
	Uploads *UploadCache
}

// NewCache 在同一个目录打开内容缓存与上传缓存。
//
// 这是适配器/插件最常用的构造入口；只需要内容缓存时也可以分别调用 Open
// 与 OpenUploadCache。
func NewCache(cfg Config) (*Cache, error) {
	store, err := Open(cfg)
	if err != nil {
		return nil, err
	}
	uploads, err := OpenUploadCache(UploadCacheConfig{
		Dir: cfg.Dir,
		TTL: cfg.UploadTTL,
		Now: cfg.Now,
	})
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return &Cache{Store: store, Uploads: uploads}, nil
}

// Stats 返回底层存储统计。
func (c *Cache) Stats() Stats {
	if c == nil || c.Store == nil {
		return Stats{}
	}
	return c.Store.Stats()
}

// GC 清理底层存储与上传缓存。
func (c *Cache) GC(ctx context.Context, now time.Time) (GCResult, error) {
	if c == nil {
		return GCResult{}, nil
	}
	if c.Uploads != nil {
		c.Uploads.GC(now)
	}
	if c.Store == nil {
		return GCResult{}, nil
	}
	return c.Store.GC(ctx, now)
}

// Close 刷新索引并关闭上传缓存；底层文件存储没有常驻句柄。
func (c *Cache) Close() error {
	if c == nil {
		return nil
	}
	var errs []error
	if closer, ok := c.Store.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if c.Uploads != nil {
		if err := c.Uploads.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
