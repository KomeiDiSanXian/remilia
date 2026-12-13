package media

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	uploadFileName        = "uploads.json"
	uploadIndexVersion    = 1
	defaultUploadCacheTTL = 24 * time.Hour
)

// UploadEntry 是某个平台/账号下已上传媒体的缓存值。
type UploadEntry struct {
	// MediaID 是平台媒体 ID（QQ/WeChat/Discord/Satori 等）。
	MediaID string `json:"media_id,omitempty"`
	// URL 是可发送/可下载的平台 URL；与 MediaID 至少有一个非空。
	URL string `json:"url,omitempty"`
	// Created/Expires 控制缓存保留时间。
	Created time.Time `json:"created,omitzero"`
	Expires time.Time `json:"expires,omitzero"`
}

// Value 返回可直接用于发送的媒体标识：优先 platform media ID。
func (e UploadEntry) Value() string {
	if e.MediaID != "" {
		return e.MediaID
	}
	return e.URL
}

// UploadCacheConfig 是上传缓存配置。
type UploadCacheConfig struct {
	// Dir 与内容缓存共用根目录；缓存文件为 <Dir>/uploads.json。
	Dir string
	// TTL 是上传结果保留时间；<=0 时默认 24h。
	TTL time.Duration
	// Now 覆盖时钟，测试使用。
	Now func() time.Time
}

// UploadCache 持久化 (platform, account, hash) -> media_id/URL。
//
// 缓存只减少重复上传，不参与正确性：文件损坏或丢失时回退为重新上传。
type UploadCache struct {
	path string
	ttl  time.Duration
	now  func() time.Time

	mu      sync.Mutex
	entries map[string]uploadRecord
	closed  bool
}

type uploadRecord struct {
	UploadEntry
}

type uploadIndex struct {
	Version int                     `json:"version"`
	Entries map[string]uploadRecord `json:"entries"`
}

// OpenUploadCache 打开上传缓存；文件损坏时隔离旧文件，以空缓存启动。
func OpenUploadCache(cfg UploadCacheConfig) (*UploadCache, error) {
	if cfg.Dir == "" {
		return nil, errors.New("media: upload cache dir is required")
	}
	if err := os.MkdirAll(cfg.Dir, dirPerm); err != nil {
		return nil, fmt.Errorf("media: create upload cache dir: %w", err)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = defaultUploadCacheTTL
	}
	c := &UploadCache{
		path:    filepath.Join(cfg.Dir, uploadFileName),
		ttl:     ttl,
		now:     now,
		entries: make(map[string]uploadRecord),
	}
	if err := c.load(); err != nil {
		return nil, err
	}
	return c, nil
}

// Key 返回平台/账号/内容哈希的稳定缓存键。
func (c *UploadCache) Key(platform, account, hash string) string {
	normalized, err := NormalizeHash(hash)
	if err != nil {
		normalized = hash
	}
	return url.PathEscape(platform) + "/" + url.PathEscape(account) + "/" + normalized
}

// Lookup 查询未过期的上传结果；过期条目会被惰性删除。
func (c *UploadCache) Lookup(platform, account, hash string) (UploadEntry, bool) {
	if _, err := NormalizeHash(hash); err != nil {
		return UploadEntry{}, false
	}
	key := c.Key(platform, account, hash)
	c.mu.Lock()
	defer c.mu.Unlock()
	record, ok := c.entries[key]
	if !ok {
		return UploadEntry{}, false
	}
	if record.Expires.IsZero() || c.now().Before(record.Expires) {
		return record.UploadEntry, true
	}
	delete(c.entries, key)
	_ = c.persistLocked()
	return UploadEntry{}, false
}

// Remember 写入上传结果；value 可以是 media_id 或 URL。
func (c *UploadCache) Remember(platform, account, hash, value string) error {
	if value == "" {
		return errors.New("media: upload cache value is required")
	}
	entry := UploadEntry{MediaID: value}
	if isHTTPURL(value) {
		entry = UploadEntry{URL: value}
	}
	return c.RememberEntry(platform, account, hash, entry)
}

// RememberEntry 写入显式 media_id/URL；适用于平台同时返回两者的情况。
func (c *UploadCache) RememberEntry(platform, account, hash string, entry UploadEntry) error {
	normalized, err := NormalizeHash(hash)
	if err != nil {
		return err
	}
	if entry.MediaID == "" && entry.URL == "" {
		return errors.New("media: upload cache entry requires media_id or url")
	}
	key := c.Key(platform, account, normalized)
	now := c.now()
	if entry.Created.IsZero() {
		entry.Created = now
	}
	if entry.Expires.IsZero() {
		entry.Expires = now.Add(c.ttl)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.entries[key] = uploadRecord{UploadEntry: entry}
	return c.persistLocked()
}

// Invalidate 删除单个上传结果。
func (c *UploadCache) Invalidate(platform, account, hash string) error {
	key := c.Key(platform, account, hash)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if _, ok := c.entries[key]; !ok {
		return nil
	}
	delete(c.entries, key)
	return c.persistLocked()
}

// GC 删除过期上传结果并返回删除数量。
func (c *UploadCache) GC(now time.Time) int {
	if now.IsZero() {
		now = c.now()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0
	}
	removed := 0
	for key, record := range c.entries {
		if !record.Expires.IsZero() && !now.Before(record.Expires) {
			delete(c.entries, key)
			removed++
		}
	}
	if removed > 0 {
		_ = c.persistLocked()
	}
	return removed
}

// Len 返回当前缓存条目数（包含尚未清理的过期项）。
func (c *UploadCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Close 把缓存落盘并拒绝后续写入。
func (c *UploadCache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.persistLocked()
}

func (c *UploadCache) load() error {
	raw, err := os.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("media: read upload cache: %w", err)
	}
	var idx uploadIndex
	if unmarshalErr := jsonx.Unmarshal(raw, &idx); unmarshalErr != nil {
		backup := fmt.Sprintf("%s.corrupt-%d", c.path, c.now().UnixNano())
		_ = os.Rename(c.path, backup)
		return nil
	}
	if idx.Version > uploadIndexVersion {
		return fmt.Errorf("media: unsupported upload cache version %d", idx.Version)
	}
	for key, record := range idx.Entries {
		if record.MediaID == "" && record.URL == "" {
			continue
		}
		c.entries[key] = record
	}
	return nil
}

func (c *UploadCache) persistLocked() error {
	idx := uploadIndex{Version: uploadIndexVersion, Entries: make(map[string]uploadRecord, len(c.entries))}
	for key, record := range c.entries {
		idx.Entries[key] = record
	}
	raw, err := jsonx.MarshalIndent(idx)
	if err != nil {
		return fmt.Errorf("media: encode upload cache: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), ".uploads-*")
	if err != nil {
		return fmt.Errorf("media: create upload cache temp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(filePerm); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, c.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("media: replace upload cache: %w", err)
	}
	return nil
}

func isHTTPURL(value string) bool {
	u, err := url.Parse(value)
	if err != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}
