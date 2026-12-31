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
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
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
	// ErrCorrupt 表示对象存储中的字节与内容寻址 hash 不一致（或记录损坏）。
	ErrCorrupt = errors.New("media: object content is corrupt")
	// ErrBackendUnavailable 表示对象存储暂时不可用（网络错误、5xx 重试耗尽等）。
	ErrBackendUnavailable = errors.New("media: object store unavailable")
	// ErrBackendAuth 表示对象存储拒绝了配置的凭据（HTTP 401/403）。
	ErrBackendAuth = errors.New("media: object store authentication failed")
	// ErrBackendTimeout 表示对象存储请求超时或调用方 deadline 到期。
	ErrBackendTimeout = errors.New("media: object store request timed out")
	// ErrBackendProtocol 表示对象存储返回了无法解析或不符合协议的响应。
	ErrBackendProtocol = errors.New("media: object store protocol error")
	// ErrPreconditionFailed 表示条件删除/写入因对象 ETag 已变化而被拒绝。
	ErrPreconditionFailed = errors.New("media: object store precondition failed")
	// ErrInvalidConfig 表示媒体后端配置无效。
	ErrInvalidConfig = errors.New("media: invalid config")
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

	// 后端与 GC/上传缓存统计（#432）；用于 metrics 与 admin 统计。
	Backend       string `json:"backend,omitempty"`
	BackendErrors uint64 `json:"backend_errors,omitempty"`
	GCRuns        uint64 `json:"gc_runs,omitempty"`
	GCRemoved     uint64 `json:"gc_removed,omitempty"`
	GCBytes       int64  `json:"gc_bytes,omitempty"`
	GCExpired     uint64 `json:"gc_expired,omitempty"`
	GCEvicted     uint64 `json:"gc_evicted,omitempty"`
	GCOrphans     uint64 `json:"gc_orphans,omitempty"`
	UploadHits    uint64 `json:"upload_hits,omitempty"`
	UploadMisses  uint64 `json:"upload_misses,omitempty"`
	UploadErrors  uint64 `json:"upload_errors,omitempty"`

	// 入站下载/解密统计（#433）；由 media.InboundDownloader 在 FileStore 上累加。
	InboundAttempts  uint64 `json:"inbound_attempts,omitempty"`
	InboundSuccess   uint64 `json:"inbound_success,omitempty"`
	InboundFailures  uint64 `json:"inbound_failures,omitempty"`
	InboundCacheHits uint64 `json:"inbound_cache_hits,omitempty"`
	InboundBytes     int64  `json:"inbound_bytes,omitempty"`
}

// GCResult 是一次垃圾回收的结果。
type GCResult struct {
	// Removed 是删除的对象总数（过期 + 超限 + 孤儿 + 过期上传映射）。
	Removed       int   `json:"removed"`
	Bytes         int64 `json:"bytes"`
	Expired       int   `json:"expired"`
	Evicted       int   `json:"evicted"`
	Orphans       int   `json:"orphans"`
	UploadRemoved int   `json:"upload_removed,omitempty"`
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

// ObjectInfo 是一个对象存储条目的元数据（#432）。
type ObjectInfo struct {
	Ref          Ref               `json:"ref"`
	Key          string            `json:"key,omitempty"`
	Size         int64             `json:"size"`
	LastModified time.Time         `json:"last_modified,omitzero"`
	ETag         string            `json:"etag,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

// ObjectBackend 是带 list/stat/health 的对象存储扩展接口（#432）。
//
// List 按内容 hash 前缀列出内容寻址对象；prefix 为空表示全部。
// Delete 对不存在的对象保持幂等（返回 nil）；Get/Stat 对缺失对象返回 ErrNotFound。
type ObjectBackend interface {
	Backend
	Stat(ctx context.Context, ref Ref) (ObjectInfo, error)
	List(ctx context.Context, prefix string) ([]ObjectInfo, error)
	Health(ctx context.Context) error
	Close() error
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

// canonicalHash 只接受已经规范化的 64 位小写十六进制 sha256（不接受前缀、
// 大写、空白或路径分隔符），用于任何会拼接到文件路径或对象 key 的 hash。
func canonicalHash(hash string) (string, error) {
	normalized, err := NormalizeHash(hash)
	if err != nil || normalized != hash {
		return "", ErrInvalidHash
	}
	return normalized, nil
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

// DecodeKey 解析 encrypt_key 与 media.encryption 密钥材料，返回 16/24/32
// 字节密钥；错误信息不会包含密钥本身。
//
// 支持大小写不敏感的显式前缀 hex:、base64:、raw:。无前缀时按确定性顺序解析
// （与 envelope.DecodeKey #604 一致）：
//  1. 合法 hex 且解码后为 16/24/32 字节；
//  2. 合法 base64（标准/Raw/URL）且解码后为 16/24/32 字节；
//  3. 恰好 16/24/32 字节的字面原文（仅在不是合法 hex/base64 密钥时）。
//
// 因此 32 位十六进制字符串按 16 字节 hex 解析，32 位 base64 字母表字符串按
// 24 字节 base64 解析；需要字面 32 字节原文时必须使用 raw: 前缀，需要把纯
// hex 文本按 base64 解析时必须使用 base64: 前缀。
func DecodeKey(encoded string) ([]byte, error) {
	s := strings.TrimSpace(encoded)
	if s == "" {
		return nil, nil
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "hex:"):
		key, err := hex.DecodeString(strings.TrimSpace(s[len("hex:"):]))
		if err != nil {
			return nil, errors.New("media: encrypt_key is not valid hex")
		}
		return validateKey(key)
	case strings.HasPrefix(lower, "base64:"):
		return decodeBase64Key(s[len("base64:"):])
	case strings.HasPrefix(lower, "raw:"):
		return validateKey([]byte(s[len("raw:"):]))
	}
	if key, err := hex.DecodeString(s); err == nil {
		if _, ok := keyLengthOK(len(key)); ok {
			return key, nil
		}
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
	if len(s) == 16 || len(s) == 24 || len(s) == 32 {
		return []byte(s), nil
	}
	return nil, errors.New("media: encrypt_key must be hex/base64/raw with 16, 24 or 32 bytes (use hex:/base64:/raw: prefix when ambiguous)")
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

	// #628：同一个 Cache 复用一个 InboundDownloader，保证跨调用并发去重，
	// 不再每次 DownloadInbound 创建一次性包装器。
	inboundMu         sync.Mutex
	inboundDownloader transport.MediaDownloader
	inbound           *InboundDownloader
}

// NewCache 在同一个目录打开内容缓存与上传缓存。
//
// 这是适配器/插件最常用的构造入口；只需要内容缓存时也可以分别调用 Open
// 与 OpenUploadCache。Backend="object" 时使用 S3 兼容共享对象存储（#432）。
func NewCache(cfg Config) (*Cache, error) {
	backend := strings.ToLower(strings.TrimSpace(cfg.Backend))
	if backend == "" && cfg.ObjectStoreConfig != nil {
		backend = "object"
	}
	switch backend {
	case "", "local":
		return openLocalCache(cfg)
	case "object":
		return openObjectCache(cfg)
	default:
		return nil, fmt.Errorf("%w: unsupported media backend %q", ErrInvalidConfig, cfg.Backend)
	}
}

func openLocalCache(cfg Config) (*Cache, error) {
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

// Stats 返回底层存储统计，并合并上传缓存与 GC 计数。
func (c *Cache) Stats() Stats {
	if c == nil || c.Store == nil {
		return Stats{}
	}
	stats := c.Store.Stats()
	if stats.Backend == "" {
		if kind, ok := c.Store.(interface{ BackendKind() string }); ok {
			stats.Backend = kind.BackendKind()
		}
	}
	if c.Uploads != nil {
		upload := c.Uploads.Stats()
		stats.UploadHits = upload.UploadHits
		stats.UploadMisses = upload.UploadMisses
		stats.UploadErrors = upload.UploadErrors
	}
	return stats
}

// Health 检查媒体后端是否可用（#432）。本地存储只检查未关闭；对象后端执行
// 只读连通性探测；错误已脱敏，不会包含凭据或 endpoint。
func (c *Cache) Health(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if c.Store == nil {
		return nil
	}
	if h, ok := c.Store.(interface{ Health(context.Context) error }); ok {
		return h.Health(ctx)
	}
	return nil
}

// EntrySnapshot 返回底层存储的条目元数据快照（不含字节与敏感来源 URL，#430）。
func (c *Cache) EntrySnapshot() []Entry {
	if c == nil || c.Store == nil {
		return nil
	}
	if lister, ok := c.Store.(interface{ EntrySnapshot() []Entry }); ok {
		return lister.EntrySnapshot()
	}
	return nil
}

// GC 清理底层存储与上传缓存。
func (c *Cache) GC(ctx context.Context, now time.Time) (GCResult, error) {
	if c == nil {
		return GCResult{}, nil
	}
	var uploadRemoved int
	var uploadErr error
	if c.Uploads != nil {
		uploadRemoved, uploadErr = c.Uploads.GCContext(ctx, now)
	}
	if c.Store == nil {
		return GCResult{UploadRemoved: uploadRemoved}, uploadErr
	}
	result, storeErr := c.Store.GC(ctx, now)
	result.UploadRemoved = uploadRemoved
	if result.UploadRemoved > 0 {
		result.Removed += result.UploadRemoved
	}
	return result, errors.Join(uploadErr, storeErr)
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
