package media

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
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
	// Kind / Name 是适配器可选的上传维度元数据（例如企业微信 media_id
	// 绑定上传类型 image/voice/video/file 与文件名）。旧缓存条目缺失元数据时
	// 调用方必须视为未命中并重新上传（#594）。
	Kind string `json:"kind,omitempty"`
	Name string `json:"name,omitempty"`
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
// object 非 nil 时映射存放在共享对象存储中（#432），与内容缓存跨节点共享。
type UploadCache struct {
	path   string
	ttl    time.Duration
	now    func() time.Time
	object keyClient

	mu      sync.Mutex
	entries map[string]uploadRecord
	closed  bool

	dirLockKey string
	dirLock    *dirTempMutex
	// afterPersistTempCreate 仅测试使用：上传缓存临时文件创建后、写入/rename 前
	// 调用（#907）；nil 时无行为变化。
	afterPersistTempCreate func(tmpPath string)

	hits   atomic.Uint64
	misses atomic.Uint64
	errors atomic.Uint64
}

type uploadRecord struct {
	UploadEntry
}

type uploadIndex struct {
	Version int                     `json:"version"`
	Entries map[string]uploadRecord `json:"entries"`
}

// uploadObjectValue 是共享对象存储中的单条上传映射（#432）。
type uploadObjectValue struct {
	Version  int         `json:"version"`
	Key      string      `json:"key,omitempty"`
	Platform string      `json:"platform,omitempty"`
	Account  string      `json:"account,omitempty"`
	Hash     string      `json:"hash,omitempty"`
	Entry    UploadEntry `json:"entry"`
}

// openObjectUploadCache 创建共享对象存储上传缓存。
func openObjectUploadCache(backend keyClient, cfg UploadCacheConfig) (*UploadCache, error) {
	if backend == nil {
		return nil, errors.New("media: upload cache object backend is required")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = defaultUploadCacheTTL
	}
	return &UploadCache{
		ttl:     ttl,
		now:     now,
		object:  backend,
		entries: make(map[string]uploadRecord),
	}, nil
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
	c.dirLockKey, c.dirLock = acquireDirTempLock(cfg.Dir)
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

// KeyScoped 返回带适配器作用域的缓存键（#594）。
//
// scope 为空时与 Key 完全一致，保持其他平台旧缓存兼容；非空时把 scope
// 摘要追加到内容键后，使类型/文件名等平台绑定维度互不覆盖。
func (c *UploadCache) KeyScoped(platform, account, hash, scope string) string {
	base := c.Key(platform, account, hash)
	if scope == "" {
		return base
	}
	return base + "/scope-" + HashBytes([]byte(scope))
}

// Lookup 查询未过期的上传结果；过期条目会被惰性删除。
func (c *UploadCache) Lookup(platform, account, hash string) (UploadEntry, bool) {
	return c.LookupContext(context.Background(), platform, account, hash)
}

// LookupScoped 查询带适配器作用域的上传结果（#594）。
func (c *UploadCache) LookupScoped(platform, account, hash, scope string) (UploadEntry, bool) {
	return c.LookupScopedContext(context.Background(), platform, account, hash, scope)
}

// LookupContext 查询未过期的上传结果；对象后端模式使用调用方 context。
func (c *UploadCache) LookupContext(ctx context.Context, platform, account, hash string) (UploadEntry, bool) {
	return c.LookupScopedContext(ctx, platform, account, hash, "")
}

// LookupScopedContext 查询未过期且属于指定作用域的缓存条目。
func (c *UploadCache) LookupScopedContext(ctx context.Context, platform, account, hash, scope string) (UploadEntry, bool) {
	if _, err := NormalizeHash(hash); err != nil {
		return UploadEntry{}, false
	}
	if c == nil {
		return UploadEntry{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.lookupKeyContext(ctx, c.KeyScoped(platform, account, hash, scope))
}

func (c *UploadCache) lookupKeyContext(ctx context.Context, key string) (UploadEntry, bool) {
	if c.object != nil {
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return UploadEntry{}, false
		}
		obj, err := c.object.getKey(ctx, uploadObjectKey(key), 64<<10)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				c.misses.Add(1)
				c.mu.Lock()
				delete(c.entries, key)
				c.mu.Unlock()
				return UploadEntry{}, false
			}
			c.errors.Add(1)
			return UploadEntry{}, false
		}
		entry, ok := decodeUploadObject(obj.Data)
		if !ok {
			_ = c.object.deleteKey(ctx, uploadObjectKey(key), obj.Info.ETag)
			c.misses.Add(1)
			return UploadEntry{}, false
		}
		if !entry.Expires.IsZero() && !c.now().Before(entry.Expires) {
			_ = c.object.deleteKey(ctx, uploadObjectKey(key), obj.Info.ETag)
			c.misses.Add(1)
			c.mu.Lock()
			delete(c.entries, key)
			c.mu.Unlock()
			return UploadEntry{}, false
		}
		c.hits.Add(1)
		c.mu.Lock()
		if !c.closed {
			c.entries[key] = uploadRecord{UploadEntry: entry}
		}
		c.mu.Unlock()
		return entry, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return UploadEntry{}, false
	}
	record, ok := c.entries[key]
	if !ok {
		c.misses.Add(1)
		return UploadEntry{}, false
	}
	if record.Expires.IsZero() || c.now().Before(record.Expires) {
		c.hits.Add(1)
		return record.UploadEntry, true
	}
	delete(c.entries, key)
	_ = c.persistLocked()
	c.misses.Add(1)
	return UploadEntry{}, false
}

func decodeUploadObject(raw []byte) (UploadEntry, bool) {
	var value uploadObjectValue
	if err := jsonx.Unmarshal(raw, &value); err != nil {
		return UploadEntry{}, false
	}
	if value.Version != 1 || (value.Entry.MediaID == "" && value.Entry.URL == "") {
		return UploadEntry{}, false
	}
	return value.Entry, true
}

// Remember 写入上传结果；value 可以是 media_id 或 URL。
func (c *UploadCache) Remember(platform, account, hash, value string) error {
	return c.RememberContext(context.Background(), platform, account, hash, value)
}

// RememberContext 写入上传结果；对象后端模式使用调用方 context。
func (c *UploadCache) RememberContext(ctx context.Context, platform, account, hash, value string) error {
	if value == "" {
		return errors.New("media: upload cache value is required")
	}
	entry := UploadEntry{MediaID: value}
	if isHTTPURL(value) {
		entry = UploadEntry{URL: value}
	}
	return c.RememberEntryContext(ctx, platform, account, hash, entry)
}

// RememberEntry 写入显式 media_id/URL；适用于平台同时返回两者的情况。
func (c *UploadCache) RememberEntry(platform, account, hash string, entry UploadEntry) error {
	return c.RememberEntryContext(context.Background(), platform, account, hash, entry)
}

// RememberEntryContext 写入显式 media_id/URL；对象后端模式使用调用方 context。
func (c *UploadCache) RememberEntryContext(ctx context.Context, platform, account, hash string, entry UploadEntry) error {
	return c.RememberEntryScopedContext(ctx, platform, account, hash, "", entry)
}

// RememberEntryScopedContext 写入带适配器作用域与元数据的显式条目（#594）。
func (c *UploadCache) RememberEntryScopedContext(ctx context.Context, platform, account, hash, scope string, entry UploadEntry) error {
	normalized, err := NormalizeHash(hash)
	if err != nil {
		return err
	}
	if entry.MediaID == "" && entry.URL == "" {
		return errors.New("media: upload cache entry requires media_id or url")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := c.KeyScoped(platform, account, normalized, scope)
	now := c.now()
	if entry.Created.IsZero() {
		entry.Created = now
	}
	if entry.Expires.IsZero() {
		entry.Expires = now.Add(c.ttl)
	}
	if c.object != nil {
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return ErrClosed
		}
		raw, err := jsonx.Marshal(uploadObjectValue{
			Version: 1, Key: key, Platform: platform, Account: account, Hash: normalized, Entry: entry,
		})
		if err != nil {
			c.errors.Add(1)
			return fmt.Errorf("media: encode upload mapping: %w", err)
		}
		if err := c.object.putKey(ctx, uploadObjectKey(key), raw, nil); err != nil {
			c.errors.Add(1)
			return err
		}
		c.mu.Lock()
		if !c.closed {
			c.entries[key] = uploadRecord{UploadEntry: entry}
		}
		c.mu.Unlock()
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.entries[key] = uploadRecord{UploadEntry: entry}
	if err := c.persistLocked(); err != nil {
		c.errors.Add(1)
		return err
	}
	return nil
}

// Invalidate 删除单个上传结果。
func (c *UploadCache) Invalidate(platform, account, hash string) error {
	return c.InvalidateContext(context.Background(), platform, account, hash)
}

// InvalidateContext 删除单个上传结果；对象后端模式使用调用方 context。
func (c *UploadCache) InvalidateContext(ctx context.Context, platform, account, hash string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	key := c.Key(platform, account, hash)
	if c.object != nil {
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return ErrClosed
		}
		if err := c.object.deleteKey(ctx, uploadObjectKey(key), ""); err != nil {
			c.errors.Add(1)
			return err
		}
		c.mu.Lock()
		delete(c.entries, key)
		c.mu.Unlock()
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if _, ok := c.entries[key]; !ok {
		return nil
	}
	delete(c.entries, key)
	if err := c.persistLocked(); err != nil {
		c.errors.Add(1)
		return err
	}
	return nil
}

// GC 删除过期上传结果并返回删除数量。
func (c *UploadCache) GC(now time.Time) int {
	removed, _ := c.GCContext(context.Background(), now)
	return removed
}

// GCContext 删除过期上传结果；返回删除数量与对象后端错误（本地缓存错误为 nil）。
func (c *UploadCache) GCContext(ctx context.Context, now time.Time) (int, error) {
	if c == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if now.IsZero() {
		now = c.now()
	}
	if c.object != nil {
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return 0, nil
		}
		items, err := c.object.listKeys(ctx, objectUploadPrefix)
		if err != nil {
			c.errors.Add(1)
			return 0, err
		}
		removed := 0
		var errs []error
		for _, item := range items {
			if err := ctx.Err(); err != nil {
				return removed, objectContextError(err)
			}
			obj, getErr := c.object.getKey(ctx, item.Key, 64<<10)
			if getErr != nil {
				if errors.Is(getErr, ErrNotFound) {
					continue
				}
				c.errors.Add(1)
				errs = append(errs, getErr)
				continue
			}
			value, ok := decodeUploadObjectValue(obj.Data)
			if !ok || (!value.Entry.Expires.IsZero() && !now.Before(value.Entry.Expires)) {
				if err := c.object.deleteKey(ctx, item.Key, obj.Info.ETag); err != nil {
					if errors.Is(err, ErrPreconditionFailed) || errors.Is(err, ErrNotFound) {
						continue
					}
					c.errors.Add(1)
					errs = append(errs, err)
					continue
				}
				removed++
				c.mu.Lock()
				delete(c.entries, value.Key)
				c.mu.Unlock()
			}
		}
		return removed, errors.Join(errs...)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, nil
	}
	removed := 0
	for key, record := range c.entries {
		if !record.Expires.IsZero() && !now.Before(record.Expires) {
			delete(c.entries, key)
			removed++
		}
	}
	if removed > 0 {
		if err := c.persistLocked(); err != nil {
			c.errors.Add(1)
			return removed, err
		}
	}
	return removed, nil
}

func decodeUploadObjectValue(raw []byte) (uploadObjectValue, bool) {
	var value uploadObjectValue
	if err := jsonx.Unmarshal(raw, &value); err != nil {
		return uploadObjectValue{}, false
	}
	if value.Version != 1 || (value.Entry.MediaID == "" && value.Entry.URL == "") {
		return uploadObjectValue{}, false
	}
	return value, true
}

// Len 返回当前节点已知的缓存条目数（包含尚未清理的过期项）。
func (c *UploadCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Stats 返回上传缓存命中/未命中/错误统计。
func (c *UploadCache) Stats() Stats {
	if c == nil {
		return Stats{}
	}
	return Stats{
		UploadHits:   c.hits.Load(),
		UploadMisses: c.misses.Load(),
		UploadErrors: c.errors.Load(),
	}
}

// Close 把缓存落盘并拒绝后续写入；对象后端模式只关闭本地句柄。
func (c *UploadCache) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.object != nil {
		releaseDirTempLock(c.dirLockKey)
		c.dirLockKey = ""
		return nil
	}
	err := c.persistLocked()
	releaseDirTempLock(c.dirLockKey)
	c.dirLockKey = ""
	return err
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
	maps.Copy(idx.Entries, c.entries)
	raw, err := jsonx.MarshalIndent(idx)
	if err != nil {
		return fmt.Errorf("media: encode upload cache: %w", err)
	}
	unlock := lockTempRead(c.dirLock)
	defer unlock()
	tmp, err := os.CreateTemp(filepath.Dir(c.path), ".uploads-*")
	if err != nil {
		return fmt.Errorf("media: create upload cache temp: %w", err)
	}
	tmpName := tmp.Name()
	if c.afterPersistTempCreate != nil {
		c.afterPersistTempCreate(tmpName)
	}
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
