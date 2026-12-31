package media

// 共享对象存储内容缓存（backend: object，#432）。
//
// 每个内容条目是对象存储中的单个记录对象：
//
//	records/ab/cd/<sha256> = "RMDO" | uint32 headerLen | JSON(objectRecord) | raw bytes
//
// 对象字节与元数据在同一个 S3 PUT 中原子提交，因此 partial upload 不会变成可见
// 条目；读取时校验 sha256，缺失/损坏分别返回 ErrNotFound / ErrCorrupt。
// 上传缓存映射存放在 uploads/ 下（见 uploads.go），来源查找索引在 lookup/ 下，
// 访问时间/命中计数在 access/ 下（非关键辅助数据，写入失败不影响主流程）。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	objectRecordMagic      = "RMDO"
	objectRecordHeaderSize = 8
	maxRecordHeaderBytes   = 1 << 20
	objectUploadPrefix     = "uploads/"
)

// errObjectDecrypt 标记解密/认证失败（可能是密文损坏或密钥不一致）。
// 这类错误归类为 ErrCorrupt 但不自动隔离删除对象，避免错误密钥误删共享数据。
var errObjectDecrypt = errors.New("media: object decrypt failed")

type objectRecord struct {
	Version int   `json:"version"`
	Entry   Entry `json:"entry"`
}

type accessRecord struct {
	Accessed int64  `json:"accessed"`
	Hits     uint64 `json:"hits"`
}

type lookupRef struct {
	Hash string `json:"hash"`
}

// ObjectStore 是基于 S3 兼容对象存储的内容寻址缓存（#432）。
//
// 它实现 Store、LookupURL、LookupKey 与 Health；内容元数据与字节同对象原子
// 提交，跨节点共享同一 bucket/prefix。
type ObjectStore struct {
	cfg     Config
	crypto  objectCrypto
	backend keyClient
	now     func() time.Time

	mu      sync.Mutex
	entries map[string]Entry
	bytes   int64
	closed  atomic.Bool

	hits      atomic.Uint64
	misses    atomic.Uint64
	evictions atomic.Uint64
	expired   atomic.Uint64
	errors    atomic.Uint64

	gcRuns    atomic.Uint64
	gcRemoved atomic.Uint64
	gcBytes   atomic.Int64
	gcExpired atomic.Uint64
	gcEvicted atomic.Uint64
	gcOrphans atomic.Uint64

	inboundAttempts  atomic.Uint64
	inboundSuccesses atomic.Uint64
	inboundFailures  atomic.Uint64
	inboundCacheHits atomic.Uint64
	inboundBytes     atomic.Int64

	// afterRekeyObject 仅测试使用：每个对象 key 扫描/迁移处理完成后调用，用于确定性取消测试。
	afterRekeyObject func()
}

var _ Store = (*ObjectStore)(nil)

// OpenObjectStore 打开共享对象存储内容缓存。构造过程只做静态校验，不访问网络。
func OpenObjectStore(cfg Config) (*ObjectStore, error) {
	if cfg.ObjectStoreConfig == nil {
		return nil, fmt.Errorf("%w: object_store config is required", ErrInvalidConfig)
	}
	if cfg.MaxBytes < 0 {
		return nil, fmt.Errorf("%w: max_bytes must be >= 0", ErrInvalidConfig)
	}
	if cfg.MaxEntries < 0 {
		return nil, fmt.Errorf("%w: max_entries must be >= 0", ErrInvalidConfig)
	}
	if cfg.TTL < 0 {
		return nil, fmt.Errorf("%w: ttl must be >= 0", ErrInvalidConfig)
	}
	if cfg.MaxBytes == 0 {
		cfg.MaxBytes = defaultObjectMaxBytes
	}
	objectCfg := *cfg.ObjectStoreConfig
	// 记录对象包含 1MiB 以内的 header 前缀与加密开销；传输层上限略高于明文上限。
	if cfg.MaxBytes > 0 {
		objectCfg.MaxBytes = cfg.MaxBytes + maxRecordHeaderBytes + 512
	}
	backend, err := NewS3Backend(objectCfg)
	if err != nil {
		return nil, err
	}
	return newObjectStore(cfg, backend)
}

func newObjectStore(cfg Config, backend keyClient) (*ObjectStore, error) {
	if backend == nil {
		return nil, fmt.Errorf("%w: object backend is required", ErrInvalidConfig)
	}
	crypto, err := newObjectCrypto(cfg)
	if err != nil {
		if errors.Is(err, ErrInvalidConfig) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	if cfg.MaxBytes == 0 {
		cfg.MaxBytes = defaultObjectMaxBytes
	}
	_ = err
	return &ObjectStore{
		cfg:     cfg,
		crypto:  crypto,
		backend: backend,
		now:     now,
		entries: make(map[string]Entry),
	}, nil
}

// openObjectCache 构造共享对象后端 + 共享上传缓存（#432）。
func openObjectCache(cfg Config) (*Cache, error) {
	store, err := OpenObjectStore(cfg)
	if err != nil {
		return nil, err
	}
	uploads, err := openObjectUploadCache(store.backend, UploadCacheConfig{TTL: cfg.UploadTTL, Now: cfg.Now})
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return &Cache{Store: store, Uploads: uploads}, nil
}

// BackendKind 返回后端类型标签。
func (s *ObjectStore) BackendKind() string { return "object" }

// Close 关闭对象后端；幂等。条目已随 PUT 持久化，无需回写索引。
func (s *ObjectStore) Close() error {
	if s == nil {
		return nil
	}
	if s.closed.Swap(true) {
		return nil
	}
	if s.backend != nil {
		return s.backend.close()
	}
	return nil
}

// Health 执行只读后端健康探测（HEAD bucket）。
func (s *ObjectStore) Health(ctx context.Context) error {
	if s == nil || s.closed.Load() {
		return ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return objectContextError(err)
	}
	return s.backend.health(ctx)
}

func (s *ObjectStore) checkOpen(ctx context.Context) error {
	if s == nil || s.closed.Load() {
		return ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return objectContextError(err)
	}
	return nil
}

func (s *ObjectStore) fail(err error) error {
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrClosed) {
		s.errors.Add(1)
	}
	return err
}

func recordKeyForHash(hash string) string {
	return "records/" + hash[:2] + "/" + hash[2:4] + "/" + hash
}

func hashFromRecordKey(key string) string {
	key = strings.TrimPrefix(key, "records/")
	parts := strings.Split(key, "/")
	if len(parts) != 3 {
		return ""
	}
	hash := parts[2]
	if normalized, err := NormalizeHash(hash); err != nil || normalized != hash {
		return ""
	}
	if parts[0] != hash[:2] || parts[1] != hash[2:4] {
		return ""
	}
	return hash
}

func accessKeyForHash(hash string) string {
	return "access/" + hash + ".json"
}

func lookupIndexKey(kind, value string) string {
	sum := sha256.Sum256([]byte(value))
	return "lookup/" + kind + "/" + hex.EncodeToString(sum[:]) + ".json"
}

func uploadObjectKey(cacheKey string) string {
	sum := sha256.Sum256([]byte(cacheKey))
	hexKey := hex.EncodeToString(sum[:])
	return objectUploadPrefix + hexKey[:2] + "/" + hexKey + ".json"
}

func hashFromAccessKey(key string) string {
	key = strings.TrimPrefix(key, "access/")
	key = strings.TrimSuffix(key, ".json")
	if normalized, err := NormalizeHash(key); err != nil || normalized != key {
		return ""
	}
	return key
}

func unixNanoOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func timeFromUnixNano(n int64) time.Time {
	if n <= 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func entryExpired(entry Entry, now time.Time) bool {
	return !entry.Expires.IsZero() && !now.Before(entry.Expires)
}

func encodeObjectRecord(entry Entry, raw []byte) ([]byte, map[string]string, error) {
	rec := objectRecord{Version: 1, Entry: entry}
	header, err := jsonx.Marshal(rec)
	if err != nil {
		return nil, nil, fmt.Errorf("media: encode object record: %w", err)
	}
	if len(header) == 0 || len(header) > maxRecordHeaderBytes {
		return nil, nil, ErrTooLarge
	}
	body := make([]byte, objectRecordHeaderSize+len(header)+len(raw))
	copy(body[:4], objectRecordMagic)
	binary.BigEndian.PutUint32(body[4:8], uint32(len(header)))
	copy(body[8:], header)
	copy(body[8+len(header):], raw)
	metadata := map[string]string{
		"remilia-version":       "1",
		"remilia-header-length": strconv.Itoa(len(header)),
		"remilia-size":          strconv.FormatInt(entry.Size, 10),
		"remilia-created":       strconv.FormatInt(unixNanoOrZero(entry.Created), 10),
		"remilia-accessed":      strconv.FormatInt(unixNanoOrZero(entry.Accessed), 10),
		"remilia-expires":       strconv.FormatInt(unixNanoOrZero(entry.Expires), 10),
	}
	return body, metadata, nil
}

func decodeObjectRecordHeader(header []byte) (objectRecord, error) {
	var rec objectRecord
	if err := jsonx.Unmarshal(header, &rec); err != nil {
		return objectRecord{}, fmt.Errorf("%w: invalid record header", ErrCorrupt)
	}
	if rec.Version != 1 || rec.Entry.Hash == "" {
		return objectRecord{}, fmt.Errorf("%w: unsupported record header", ErrCorrupt)
	}
	if normalized, err := NormalizeHash(rec.Entry.Hash); err != nil || normalized != rec.Entry.Hash {
		return objectRecord{}, fmt.Errorf("%w: invalid record hash", ErrCorrupt)
	}
	return rec, nil
}

func decodeObjectRecord(body []byte) (Entry, []byte, error) {
	if len(body) < objectRecordHeaderSize || string(body[:4]) != objectRecordMagic {
		return Entry{}, nil, fmt.Errorf("%w: invalid record envelope", ErrCorrupt)
	}
	headerLen := int(binary.BigEndian.Uint32(body[4:8]))
	if headerLen <= 0 || headerLen > maxRecordHeaderBytes || headerLen > len(body)-objectRecordHeaderSize {
		return Entry{}, nil, fmt.Errorf("%w: invalid record header length", ErrCorrupt)
	}
	rec, err := decodeObjectRecordHeader(body[8 : 8+headerLen])
	if err != nil {
		return Entry{}, nil, err
	}
	return rec.Entry, body[8+headerLen:], nil
}

// compactEntryFromInfo 从 HEAD 响应头恢复生命周期元数据（GC 不需要读取大对象）。
func compactEntryFromInfo(hash string, info ObjectInfo) (Entry, bool) {
	if info.Metadata == nil || info.Metadata["remilia-version"] != "1" {
		return Entry{}, false
	}
	parseTime := func(key string) (time.Time, bool) {
		raw, ok := info.Metadata[key]
		if !ok {
			return time.Time{}, false
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return time.Time{}, false
		}
		return timeFromUnixNano(n), true
	}
	sizeRaw, ok := info.Metadata["remilia-size"]
	if !ok {
		return Entry{}, false
	}
	size, err := strconv.ParseInt(sizeRaw, 10, 64)
	if err != nil || size < 0 {
		return Entry{}, false
	}
	created, ok := parseTime("remilia-created")
	if !ok {
		return Entry{}, false
	}
	accessed, ok := parseTime("remilia-accessed")
	if !ok {
		return Entry{}, false
	}
	expires, ok := parseTime("remilia-expires")
	if !ok {
		return Entry{}, false
	}
	return Entry{
		Hash: hash, Size: size,
		Created:  created,
		Accessed: accessed,
		Expires:  expires,
	}, true
}

func (s *ObjectStore) readAccess(ctx context.Context, hash string) (time.Time, uint64, bool) {
	obj, err := s.backend.getKey(ctx, accessKeyForHash(hash), 64<<10)
	if err != nil {
		return time.Time{}, 0, false
	}
	var rec accessRecord
	if err := jsonx.Unmarshal(obj.Data, &rec); err != nil {
		return time.Time{}, 0, false
	}
	return timeFromUnixNano(rec.Accessed), rec.Hits, true
}

func (s *ObjectStore) writeAccess(ctx context.Context, hash string, accessed time.Time, hits uint64) {
	raw, err := jsonx.Marshal(accessRecord{Accessed: accessed.UnixNano(), Hits: hits})
	if err == nil {
		_ = s.backend.putKey(ctx, accessKeyForHash(hash), raw, nil)
	}
}

func (s *ObjectStore) putLookupIndex(ctx context.Context, indexKey, hash string) error {
	raw, err := jsonx.Marshal(lookupRef{Hash: hash})
	if err != nil {
		return err
	}
	return s.backend.putKey(ctx, indexKey, raw, nil)
}

func (s *ObjectStore) writeLookupIndex(ctx context.Context, kind, value, hash string) {
	_ = s.putLookupIndex(ctx, lookupIndexKey(kind, value), hash)
}

// readLookupIndexHash 读取 lookup 索引当前指向的 hash 与 ETag。
// 索引缺失、损坏或 hash 非法时 found 为 false（损坏条目交由 GC 清理）。
func (s *ObjectStore) readLookupIndexHash(ctx context.Context, indexKey string) (hash, etag string, found bool, err error) {
	obj, err := s.backend.getKey(ctx, indexKey, 64<<10)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	var ref lookupRef
	if err := jsonx.Unmarshal(obj.Data, &ref); err != nil {
		return "", obj.Info.ETag, false, nil
	}
	normalized, normalizeErr := NormalizeHash(ref.Hash)
	if normalizeErr != nil {
		return "", obj.Info.ETag, false, nil
	}
	return normalized, obj.Info.ETag, true, nil
}

// lookupTargetLive 判断 hash 对应记录存在、未过期且满足 match。
func (s *ObjectStore) lookupTargetLive(ctx context.Context, hash string, match func(Entry) bool) (bool, error) {
	head, err := s.backend.headKey(ctx, recordKeyForHash(hash))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	entry, _, err := s.readRecordHeader(ctx, hash, &head)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrCorrupt) {
			return false, nil
		}
		return false, err
	}
	if entryExpired(entry, s.now()) || !match(entry) {
		return false, nil
	}
	return true, nil
}

// newerLookupCandidate 定义共享查找键的确定性替代顺序：
// Created 较新优先，其次 Accessed 较新，最后 hash 字典序较小优先（#572）。
func newerLookupCandidate(bestHash string, best Entry, hash string, entry Entry) bool {
	if bestHash == "" {
		return true
	}
	if !entry.Created.Equal(best.Created) {
		return entry.Created.After(best.Created)
	}
	if !entry.Accessed.Equal(best.Accessed) {
		return entry.Accessed.After(best.Accessed)
	}
	return hash < bestHash
}

// findLookupReplacement 查找除 excludeHash 外仍存活且满足 match 的确定性替代项。
func (s *ObjectStore) findLookupReplacement(ctx context.Context, excludeHash string, match func(Entry) bool) (string, error) {
	records, err := s.backend.listKeys(ctx, "records/")
	if err != nil {
		return "", err
	}
	now := s.now()
	bestHash := ""
	var best Entry
	for _, item := range records {
		if err := ctx.Err(); err != nil {
			return "", objectContextError(err)
		}
		hash := hashFromRecordKey(item.Key)
		if hash == "" || hash == excludeHash {
			continue
		}
		head, headErr := s.backend.headKey(ctx, recordKeyForHash(hash))
		if headErr != nil {
			if errors.Is(headErr, ErrNotFound) {
				continue
			}
			return "", headErr
		}
		entry, _, headerErr := s.readRecordHeader(ctx, hash, &head)
		if headerErr != nil {
			if errors.Is(headerErr, ErrNotFound) || errors.Is(headerErr, ErrCorrupt) {
				continue
			}
			return "", headerErr
		}
		if entryExpired(entry, now) || !match(entry) {
			continue
		}
		if newerLookupCandidate(bestHash, best, hash, entry) {
			bestHash, best = hash, entry
		}
	}
	return bestHash, nil
}

// removeLookupIndexKeyIfOwner 仅在索引仍指向 hash 时用 ETag 条件删除；412 重试。
func (s *ObjectStore) removeLookupIndexKeyIfOwner(ctx context.Context, indexKey, hash string) error {
	for range 5 {
		current, etag, found, err := s.readLookupIndexHash(ctx, indexKey)
		if err != nil {
			return err
		}
		if !found || current != hash {
			return nil
		}
		err = s.backend.deleteKey(ctx, indexKey, etag)
		if err == nil || errors.Is(err, ErrNotFound) {
			return nil
		}
		if errors.Is(err, ErrPreconditionFailed) {
			continue
		}
		return err
	}
	return ErrPreconditionFailed
}

// removeLookupIndexIfOwner 在索引仍指向 hash 时条件移除：
// 存在其他存活匹配对象则确定性改指向替代项，否则 ETag 条件删除，避免误删共享键索引（#572）。
func (s *ObjectStore) removeLookupIndexIfOwner(ctx context.Context, kind, value, hash string, match func(Entry) bool) error {
	if kind == "" || value == "" || hash == "" {
		return nil
	}
	indexKey := lookupIndexKey(kind, value)
	for range 5 {
		current, etag, found, err := s.readLookupIndexHash(ctx, indexKey)
		if err != nil {
			return err
		}
		if !found || current != hash {
			return nil
		}
		live, liveErr := s.lookupTargetLive(ctx, hash, match)
		if liveErr != nil {
			return liveErr
		}
		if live {
			return nil
		}
		replacement, findErr := s.findLookupReplacement(ctx, hash, match)
		if findErr != nil {
			return findErr
		}
		if replacement != "" {
			if err := s.putLookupIndex(ctx, indexKey, replacement); err != nil {
				return err
			}
			replacementLive, verifyErr := s.lookupTargetLive(ctx, replacement, match)
			if verifyErr == nil && !replacementLive {
				_ = s.removeLookupIndexIfOwner(ctx, kind, value, replacement, match)
			}
			return nil
		}
		err = s.backend.deleteKey(ctx, indexKey, etag)
		if err == nil || errors.Is(err, ErrNotFound) {
			// 同一 hash 被并发 Put 重建时索引内容/ETag 可能相同；删除后确认目标仍存活则恢复索引（#572）。
			live, liveErr := s.lookupTargetLive(ctx, hash, match)
			if liveErr == nil && live {
				_ = s.putLookupIndex(ctx, indexKey, hash)
			}
			return nil
		}
		if errors.Is(err, ErrPreconditionFailed) {
			continue
		}
		return err
	}
	return ErrPreconditionFailed
}

// readRecordHeader 通过 HEAD + 单次 Range GET 读取记录 header（不下载内容字节）。
func (s *ObjectStore) readRecordHeader(ctx context.Context, hash string, info *ObjectInfo) (Entry, ObjectInfo, error) {
	if info == nil {
		head, err := s.backend.headKey(ctx, recordKeyForHash(hash))
		if err != nil {
			return Entry{}, ObjectInfo{}, err
		}
		info = &head
	}
	headerLen := 0
	if raw, ok := info.Metadata["remilia-header-length"]; ok {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= maxRecordHeaderBytes {
			headerLen = n
		}
	}
	var header []byte
	mapRangeCorrupt := func(err error) error {
		if errors.Is(err, ErrBackendProtocol) || errors.Is(err, ErrTooLarge) {
			return fmt.Errorf("%w: truncated or unreadable record header", ErrCorrupt)
		}
		return err
	}
	if headerLen > 0 {
		obj, err := s.backend.getKeyRange(ctx, recordKeyForHash(hash), objectRecordHeaderSize, int64(objectRecordHeaderSize+headerLen-1))
		if err != nil {
			return Entry{}, ObjectInfo{}, mapRangeCorrupt(err)
		}
		if obj.Info.ETag != "" {
			info.ETag = obj.Info.ETag
		}
		if obj.Info.LastModified.After(info.LastModified) {
			info.LastModified = obj.Info.LastModified
		}
		header = obj.Data
	} else {
		prefix, err := s.backend.getKeyRange(ctx, recordKeyForHash(hash), 0, objectRecordHeaderSize-1)
		if err != nil {
			return Entry{}, ObjectInfo{}, mapRangeCorrupt(err)
		}
		if len(prefix.Data) != objectRecordHeaderSize || string(prefix.Data[:4]) != objectRecordMagic {
			return Entry{}, ObjectInfo{}, fmt.Errorf("%w: invalid record magic", ErrCorrupt)
		}
		headerLen = int(binary.BigEndian.Uint32(prefix.Data[4:8]))
		if headerLen <= 0 || headerLen > maxRecordHeaderBytes {
			return Entry{}, ObjectInfo{}, fmt.Errorf("%w: invalid record header length", ErrCorrupt)
		}
		obj, err := s.backend.getKeyRange(ctx, recordKeyForHash(hash), objectRecordHeaderSize, int64(objectRecordHeaderSize+headerLen-1))
		if err != nil {
			return Entry{}, ObjectInfo{}, mapRangeCorrupt(err)
		}
		if obj.Info.ETag != "" {
			info.ETag = obj.Info.ETag
		}
		header = obj.Data
	}
	rec, err := decodeObjectRecordHeader(header)
	if err != nil {
		return Entry{}, ObjectInfo{}, err
	}
	if normalized, err := NormalizeHash(rec.Entry.Hash); err != nil || normalized != hash {
		return Entry{}, ObjectInfo{}, fmt.Errorf("%w: record hash mismatch", ErrCorrupt)
	}
	return rec.Entry, *info, nil
}

// loadEntry 读取完整元数据，并叠加 access sidecar 的访问时间/命中计数。
func (s *ObjectStore) loadEntry(ctx context.Context, hash string) (Entry, ObjectInfo, bool, error) {
	info, err := s.backend.headKey(ctx, recordKeyForHash(hash))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Entry{}, ObjectInfo{}, false, nil
		}
		return Entry{}, ObjectInfo{}, false, err
	}
	entry, info, err := s.readRecordHeader(ctx, hash, &info)
	if err != nil {
		return Entry{}, ObjectInfo{}, false, err
	}
	if accessed, hits, ok := s.readAccess(ctx, hash); ok {
		entry.Accessed = accessed
		entry.Hits = hits
	}
	return entry, info, true, nil
}

func (s *ObjectStore) putLocalLocked(entry Entry) {
	old, ok := s.entries[entry.Hash]
	if ok {
		s.bytes -= old.Size
	} else {
		s.entries[entry.Hash] = entry
	}
	s.bytes += entry.Size
	if s.bytes < 0 {
		s.bytes = 0
	}
	s.entries[entry.Hash] = entry
}

func (s *ObjectStore) removeLocalLocked(hash string) {
	if entry, ok := s.entries[hash]; ok {
		s.bytes -= entry.Size
		if s.bytes < 0 {
			s.bytes = 0
		}
		delete(s.entries, hash)
	}
}

func (s *ObjectStore) touchLocal(entry Entry) {
	s.mu.Lock()
	if !s.closed.Load() {
		s.putLocalLocked(entry)
	}
	s.mu.Unlock()
}

// Put 写入内容；单对象原子 PUT，相同 hash 幂等。
func (s *ObjectStore) Put(ctx context.Context, data []byte, meta Meta) (Ref, error) {
	if err := s.checkOpen(ctx); err != nil {
		return Ref{}, err
	}
	hash := HashBytes(data)
	size := int64(len(data))
	if s.cfg.MaxBytes > 0 && size > s.cfg.MaxBytes {
		return Ref{}, s.fail(ErrTooLarge)
	}
	now := s.now()
	existing, _, found, err := s.loadEntry(ctx, hash)
	if err != nil {
		if errors.Is(err, ErrCorrupt) {
			// 损坏记录不阻止重新写入正确内容：忽略旧记录。
			found = false
		} else {
			return Ref{}, s.fail(err)
		}
	}
	entry := Entry{
		Hash: hash, Size: size, MIME: meta.MIME, Name: meta.Name,
		Created:   now,
		Accessed:  now,
		Expires:   expiryFor(now, s.cfg.TTL),
		SourceURL: meta.SourceURL,
		SourceKey: meta.SourceKey,
	}
	hits := uint64(0)
	oldEntry := existing
	if found && !entryExpired(existing, now) {
		entry = existing
		entry.Hash = hash
		entry.Size = size
		if meta.MIME != "" {
			entry.MIME = meta.MIME
		}
		if meta.Name != "" {
			entry.Name = meta.Name
		}
		if meta.SourceURL != "" {
			entry.SourceURL = meta.SourceURL
		}
		if meta.SourceKey != "" {
			entry.SourceKey = meta.SourceKey
		}
		entry.Accessed = now
		hits = entry.Hits
	}
	raw, err := s.crypto.encrypt(data)
	if err != nil {
		return Ref{}, s.fail(err)
	}
	body, metadata, err := encodeObjectRecord(entry, raw)
	if err != nil {
		return Ref{}, s.fail(err)
	}
	if err := s.backend.putKey(ctx, recordKeyForHash(hash), body, metadata); err != nil {
		return Ref{}, s.fail(err)
	}
	s.writeAccess(ctx, hash, now, hits)
	if oldEntry.SourceURL != "" && oldEntry.SourceURL != entry.SourceURL {
		oldURL := oldEntry.SourceURL
		_ = s.removeLookupIndexIfOwner(ctx, "url", oldURL, hash, func(e Entry) bool { return e.SourceURL == oldURL })
	}
	if oldEntry.SourceKey != "" && oldEntry.SourceKey != entry.SourceKey {
		oldKey := oldEntry.SourceKey
		_ = s.removeLookupIndexIfOwner(ctx, "source", oldKey, hash, func(e Entry) bool { return e.SourceKey == oldKey })
	}
	if entry.SourceURL != "" {
		s.writeLookupIndex(ctx, "url", entry.SourceURL, hash)
	}
	if entry.SourceKey != "" {
		s.writeLookupIndex(ctx, "source", entry.SourceKey, hash)
	}
	// 与并发 Delete/GC 竞争时记录可能已被删除：条件清理刚写入的悬空索引指针（#572）。
	if _, headErr := s.backend.headKey(ctx, recordKeyForHash(hash)); errors.Is(headErr, ErrNotFound) {
		if entry.SourceURL != "" {
			urlValue := entry.SourceURL
			_ = s.removeLookupIndexIfOwner(ctx, "url", urlValue, hash, func(e Entry) bool { return e.SourceURL == urlValue })
		}
		if entry.SourceKey != "" {
			keyValue := entry.SourceKey
			_ = s.removeLookupIndexIfOwner(ctx, "source", keyValue, hash, func(e Entry) bool { return e.SourceKey == keyValue })
		}
	}
	s.touchLocal(entry)
	s.enforcePutLimits(ctx, hash)
	return entryCopyRef(entry), nil
}

// enforcePutLimits 在本地镜像显示超限时扫描共享对象并做 LRU 淘汰。
//
// 跨节点写入可能让单节点本地镜像暂时未超限而全局已超限；后台 GC 会兜底，
// 但单节点/测试写入路径在每次 Put 后按本地投影检查，超限即淘汰最旧对象。
func (s *ObjectStore) enforcePutLimits(ctx context.Context, protect string) {
	if s.cfg.MaxBytes <= 0 && s.cfg.MaxEntries <= 0 {
		return
	}
	s.mu.Lock()
	overLocal := (s.cfg.MaxBytes > 0 && s.bytes > s.cfg.MaxBytes) ||
		(s.cfg.MaxEntries > 0 && len(s.entries) > s.cfg.MaxEntries)
	s.mu.Unlock()
	if !overLocal {
		return
	}
	records, err := s.backend.listKeys(ctx, "records/")
	if err != nil {
		s.errors.Add(1)
		return
	}
	type victim struct {
		hash     string
		size     int64
		accessed time.Time
		etag     string
	}
	var victims []victim
	totalBytes := int64(0)
	totalEntries := 0
	for _, item := range records {
		if ctx.Err() != nil {
			return
		}
		hash := hashFromRecordKey(item.Key)
		if hash == "" {
			continue
		}
		head, headErr := s.backend.headKey(ctx, recordKeyForHash(hash))
		if headErr != nil {
			continue
		}
		entry, ok := compactEntryFromInfo(hash, head)
		if !ok {
			entry, head, headErr = s.readRecordHeader(ctx, hash, &head)
			if headErr != nil {
				continue
			}
		}
		if accessObj, ok := s.accessRecord(ctx, hash); ok {
			entry.Accessed = timeFromUnixNano(accessObj.Accessed)
		}
		totalBytes += entry.Size
		totalEntries++
		if hash != protect {
			victims = append(victims, victim{
				hash: hash, size: entry.Size, accessed: entry.Accessed, etag: head.ETag,
			})
		}
	}
	overLimit := func() bool {
		return (s.cfg.MaxBytes > 0 && totalBytes > s.cfg.MaxBytes) ||
			(s.cfg.MaxEntries > 0 && totalEntries > s.cfg.MaxEntries)
	}
	sort.Slice(victims, func(i, j int) bool {
		if !victims[i].accessed.Equal(victims[j].accessed) {
			return victims[i].accessed.Before(victims[j].accessed)
		}
		return victims[i].hash < victims[j].hash
	})
	for _, victim := range victims {
		if !overLimit() {
			break
		}
		if ctx.Err() != nil {
			return
		}
		if err := s.backend.deleteKey(ctx, recordKeyForHash(victim.hash), victim.etag); err != nil {
			if errors.Is(err, ErrPreconditionFailed) || errors.Is(err, ErrNotFound) {
				continue
			}
			s.errors.Add(1)
			continue
		}
		totalBytes -= victim.size
		totalEntries--
		s.evictions.Add(1)
		s.mu.Lock()
		s.removeLocalLocked(victim.hash)
		s.mu.Unlock()
		_ = s.backend.deleteKey(ctx, accessKeyForHash(victim.hash), "")
	}
}

func entryCopyRef(entry Entry) Ref {
	return Ref{Hash: entry.Hash, Size: entry.Size, MIME: entry.MIME, Name: entry.Name}
}

// fetchAndVerify 读取记录对象全文并校验 hash。
func (s *ObjectStore) fetchAndVerify(ctx context.Context, hash string, entry Entry, info ObjectInfo) ([]byte, ObjectInfo, error) {
	limit := s.cfg.MaxBytes + maxRecordHeaderBytes + 512
	obj, err := s.backend.getKey(ctx, recordKeyForHash(hash), limit)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	if obj.Info.ETag != "" {
		info.ETag = obj.Info.ETag
	}
	if obj.Info.LastModified.After(info.LastModified) {
		info.LastModified = obj.Info.LastModified
	}
	recEntry, raw, err := decodeObjectRecord(obj.Data)
	if err != nil {
		return nil, info, err
	}
	if recEntry.Hash != hash {
		return nil, info, fmt.Errorf("%w: record hash mismatch", ErrCorrupt)
	}
	plain, _, err := s.crypto.decodeAndVerify(raw, hash)
	if err != nil {
		if errors.Is(err, ErrNoKey) || errors.Is(err, ErrUnknownKey) {
			return nil, info, err
		}
		if errors.Is(err, errHashMismatch) {
			// 内容 hash 不一致（非认证解密失败）同样可隔离删除。
			return nil, info, err
		}
		return nil, info, fmt.Errorf("%w: %w: %w", ErrCorrupt, errObjectDecrypt, err)
	}
	return plain, info, nil
}

func (s *ObjectStore) quarantine(ctx context.Context, hash string, etag string) {
	if etag == "" {
		return
	}
	_ = s.backend.deleteKey(ctx, recordKeyForHash(hash), etag)
	s.mu.Lock()
	s.removeLocalLocked(hash)
	s.mu.Unlock()
}

// Get 读取并校验对象；缺失/过期按未命中处理，损坏返回 ErrCorrupt。
func (s *ObjectStore) Get(ctx context.Context, ref Ref) ([]byte, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return nil, err
	}
	hash := normalized.Hash
	now := s.now()
	head, err := s.backend.headKey(ctx, recordKeyForHash(hash))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			s.misses.Add(1)
			s.mu.Lock()
			s.removeLocalLocked(hash)
			s.mu.Unlock()
			return nil, ErrNotFound
		}
		return nil, s.fail(err)
	}
	entry, compactOK := compactEntryFromInfo(hash, head)
	if compactOK && entryExpired(entry, now) {
		s.expireRecord(ctx, hash, head.ETag)
		s.misses.Add(1)
		return nil, ErrNotFound
	}
	entry, info, err := s.readRecordHeader(ctx, hash, &head)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			s.misses.Add(1)
			return nil, ErrNotFound
		}
		if errors.Is(err, ErrCorrupt) {
			s.quarantine(ctx, hash, head.ETag)
			return nil, s.fail(err)
		}
		return nil, s.fail(err)
	}
	if entryExpired(entry, now) {
		s.expireRecord(ctx, hash, head.ETag)
		s.misses.Add(1)
		return nil, ErrNotFound
	}
	plain, info, err := s.fetchAndVerify(ctx, hash, entry, info)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			s.misses.Add(1)
			s.mu.Lock()
			s.removeLocalLocked(hash)
			s.mu.Unlock()
			return nil, ErrNotFound
		}
		if errors.Is(err, ErrCorrupt) && !errors.Is(err, errObjectDecrypt) {
			s.quarantine(ctx, hash, info.ETag)
		}
		return nil, s.fail(err)
	}
	if accessed, hits, ok := s.readAccess(ctx, hash); ok {
		entry.Accessed = accessed
		entry.Hits = hits
	}
	entry.Hits++
	entry.Accessed = now
	s.hits.Add(1)
	s.writeAccess(ctx, hash, now, entry.Hits)
	s.touchLocal(entry)
	return plain, nil
}

// Open 打开内容流（对象后端有界读取后返回内存流；受 max_bytes 限制）。
func (s *ObjectStore) Open(ctx context.Context, ref Ref) (io.ReadCloser, error) {
	data, err := s.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// Stat 返回条目元数据；过期/缺失按未命中处理。
func (s *ObjectStore) Stat(ctx context.Context, ref Ref) (Entry, error) {
	if err := s.checkOpen(ctx); err != nil {
		return Entry{}, err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return Entry{}, err
	}
	hash := normalized.Hash
	now := s.now()
	head, err := s.backend.headKey(ctx, recordKeyForHash(hash))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			s.misses.Add(1)
			s.mu.Lock()
			s.removeLocalLocked(hash)
			s.mu.Unlock()
			return Entry{}, ErrNotFound
		}
		return Entry{}, s.fail(err)
	}
	if compact, ok := compactEntryFromInfo(hash, head); ok && entryExpired(compact, now) {
		s.expireRecord(ctx, hash, head.ETag)
		s.misses.Add(1)
		return Entry{}, ErrNotFound
	}
	entry, info, err := s.readRecordHeader(ctx, hash, &head)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			s.misses.Add(1)
			return Entry{}, ErrNotFound
		}
		if errors.Is(err, ErrCorrupt) {
			s.quarantine(ctx, hash, head.ETag)
		}
		return Entry{}, s.fail(err)
	}
	if entryExpired(entry, now) {
		s.expireRecord(ctx, hash, head.ETag)
		s.misses.Add(1)
		return Entry{}, ErrNotFound
	}
	if accessed, hits, ok := s.readAccess(ctx, hash); ok {
		entry.Accessed = accessed
		entry.Hits = hits
	}
	entry.Hits++
	entry.Accessed = now
	s.hits.Add(1)
	s.writeAccess(ctx, hash, now, entry.Hits)
	s.touchLocal(entry)
	_ = info
	return entry, nil
}

// expireRecord 条件删除过期记录（If-Match 防止删除并发写入的新对象）。
func (s *ObjectStore) expireRecord(ctx context.Context, hash, etag string) {
	if err := s.backend.deleteKey(ctx, recordKeyForHash(hash), etag); err != nil {
		if errors.Is(err, ErrPreconditionFailed) || errors.Is(err, ErrNotFound) {
			return
		}
		s.errors.Add(1)
		return
	}
	s.expired.Add(1)
	s.mu.Lock()
	s.removeLocalLocked(hash)
	s.mu.Unlock()
	_ = s.backend.deleteKey(ctx, accessKeyForHash(hash), "")
}

// Delete 删除对象；不存在返回 ErrNotFound（与 FileStore 行为一致）。
func (s *ObjectStore) Delete(ctx context.Context, ref Ref) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return err
	}
	hash := normalized.Hash
	for range 3 {
		head, err := s.backend.headKey(ctx, recordKeyForHash(hash))
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrNotFound
			}
			return s.fail(err)
		}
		var entry Entry
		if parsed, _, headerErr := s.readRecordHeader(ctx, hash, &head); headerErr == nil {
			entry = parsed
		}
		if err := s.backend.deleteKey(ctx, recordKeyForHash(hash), head.ETag); err != nil {
			if errors.Is(err, ErrPreconditionFailed) {
				continue
			}
			if errors.Is(err, ErrNotFound) {
				return ErrNotFound
			}
			return s.fail(err)
		}
		s.mu.Lock()
		s.removeLocalLocked(hash)
		s.mu.Unlock()
		_ = s.backend.deleteKey(ctx, accessKeyForHash(hash), "")
		if entry.SourceURL != "" {
			urlValue := entry.SourceURL
			_ = s.removeLookupIndexIfOwner(ctx, "url", urlValue, hash, func(e Entry) bool { return e.SourceURL == urlValue })
		}
		if entry.SourceKey != "" {
			keyValue := entry.SourceKey
			_ = s.removeLookupIndexIfOwner(ctx, "source", keyValue, hash, func(e Entry) bool { return e.SourceKey == keyValue })
		}
		return nil
	}
	return s.fail(ErrPreconditionFailed)
}

// LookupURL 按来源 URL 查找未过期对象（共享索引）。
func (s *ObjectStore) LookupURL(ctx context.Context, rawURL string) (Ref, bool) {
	if rawURL == "" {
		return Ref{}, false
	}
	return s.lookupIndex(ctx, "url", rawURL, func(e Entry) bool { return e.SourceURL == rawURL })
}

// LookupKey 按入站来源键查找未过期对象（共享索引，#433）。
func (s *ObjectStore) LookupKey(ctx context.Context, key string) (Ref, bool) {
	if key == "" {
		return Ref{}, false
	}
	return s.lookupIndex(ctx, "source", key, func(e Entry) bool { return e.SourceKey == key })
}

func (s *ObjectStore) lookupIndex(ctx context.Context, kind, value string, match func(Entry) bool) (Ref, bool) {
	if s == nil || s.closed.Load() || ctx == nil {
		return Ref{}, false
	}
	if err := ctx.Err(); err != nil {
		return Ref{}, false
	}
	obj, err := s.backend.getKey(ctx, lookupIndexKey(kind, value), 64<<10)
	if err != nil {
		return Ref{}, false
	}
	var ref lookupRef
	if err := jsonx.Unmarshal(obj.Data, &ref); err != nil {
		return Ref{}, false
	}
	hash, err := NormalizeHash(ref.Hash)
	if err != nil {
		return Ref{}, false
	}
	head, err := s.backend.headKey(ctx, recordKeyForHash(hash))
	if err != nil {
		return Ref{}, false
	}
	entry, _, err := s.readRecordHeader(ctx, hash, &head)
	if err != nil || entryExpired(entry, s.now()) || !match(entry) {
		return Ref{}, false
	}
	return entryCopyRef(entry), true
}

// GC 清理过期对象、执行 LRU 容量淘汰并清理孤儿访问/查找索引。
//
// 记录对象是单对象原子删除，所有删除都携带 HEAD 得到的 ETag（If-Match），
// 因此并发 Put/刷新会触发 412 并跳过，不会删除新写入/引用中的对象。
func (s *ObjectStore) GC(ctx context.Context, now time.Time) (GCResult, error) {
	if err := s.checkOpen(ctx); err != nil {
		return GCResult{}, err
	}
	if now.IsZero() {
		now = s.now()
	}
	s.gcRuns.Add(1)
	var result GCResult

	records, err := s.backend.listKeys(ctx, "records/")
	if err != nil {
		return result, s.fail(err)
	}
	accessInfo := map[string]ObjectInfo{}
	if accessList, listErr := s.backend.listKeys(ctx, "access/"); listErr == nil {
		for _, item := range accessList {
			if hash := hashFromAccessKey(item.Key); hash != "" {
				accessInfo[hash] = item
			}
		}
	}

	type gcRecord struct {
		hash  string
		info  ObjectInfo
		entry Entry
	}
	remaining := make(map[string]gcRecord, len(records))
	initialHashes := make(map[string]struct{}, len(records))
	for _, item := range records {
		if err := ctx.Err(); err != nil {
			return result, objectContextError(err)
		}
		hash := hashFromRecordKey(item.Key)
		if hash == "" {
			continue
		}
		initialHashes[hash] = struct{}{}
		head, headErr := s.backend.headKey(ctx, recordKeyForHash(hash))
		if headErr != nil {
			if errors.Is(headErr, ErrNotFound) {
				continue
			}
			return result, s.fail(headErr)
		}
		entry, ok := compactEntryFromInfo(hash, head)
		if !ok {
			entry, head, headErr = s.readRecordHeader(ctx, hash, &head)
			if headErr != nil {
				if errors.Is(headErr, ErrNotFound) {
					continue
				}
				// 损坏记录留待诊断；GC 不误删其他对象。
				continue
			}
		}
		if accessObj, ok := s.accessRecord(ctx, hash); ok {
			entry.Accessed = timeFromUnixNano(accessObj.Accessed)
			entry.Hits = accessObj.Hits
		}
		remaining[hash] = gcRecord{hash: hash, info: head, entry: entry}
	}

	totalBytes := int64(0)
	for _, rec := range remaining {
		totalBytes += rec.entry.Size
	}
	removedHashes := make(map[string]struct{})

	// 1) 过期删除（条件删除 ETag）。
	for hash, rec := range remaining {
		if !entryExpired(rec.entry, now) {
			continue
		}
		if err := s.backend.deleteKey(ctx, recordKeyForHash(hash), rec.info.ETag); err != nil {
			if errors.Is(err, ErrPreconditionFailed) || errors.Is(err, ErrNotFound) {
				continue
			}
			return result, s.fail(err)
		}
		delete(remaining, hash)
		removedHashes[hash] = struct{}{}
		result.Expired++
		result.Bytes += rec.entry.Size
		totalBytes -= rec.entry.Size
		s.expired.Add(1)
		s.mu.Lock()
		s.removeLocalLocked(hash)
		s.mu.Unlock()
		_ = s.backend.deleteKey(ctx, accessKeyForHash(hash), "")
	}

	// 2) LRU 容量淘汰。
	overLimit := func() bool {
		if s.cfg.MaxBytes > 0 && totalBytes > s.cfg.MaxBytes {
			return true
		}
		return s.cfg.MaxEntries > 0 && len(remaining) > s.cfg.MaxEntries
	}
	for overLimit() {
		if err := ctx.Err(); err != nil {
			return result, objectContextError(err)
		}
		victims := make([]gcRecord, 0, len(remaining))
		for _, rec := range remaining {
			victims = append(victims, rec)
		}
		sort.Slice(victims, func(i, j int) bool {
			ai, aj := victims[i].entry.Accessed, victims[j].entry.Accessed
			if ai.IsZero() {
				ai = victims[i].entry.Created
			}
			if aj.IsZero() {
				aj = victims[j].entry.Created
			}
			if !ai.Equal(aj) {
				return ai.Before(aj)
			}
			return victims[i].hash < victims[j].hash
		})
		deleted := false
		for _, victim := range victims {
			err := s.backend.deleteKey(ctx, recordKeyForHash(victim.hash), victim.info.ETag)
			if errors.Is(err, ErrPreconditionFailed) || errors.Is(err, ErrNotFound) {
				// 并发刷新改变了 ETag：跳过该对象（它仍有引用/新写入）。
				continue
			}
			if err != nil {
				return result, s.fail(err)
			}
			delete(remaining, victim.hash)
			removedHashes[victim.hash] = struct{}{}
			result.Evicted++
			result.Bytes += victim.entry.Size
			totalBytes -= victim.entry.Size
			s.evictions.Add(1)
			s.mu.Lock()
			s.removeLocalLocked(victim.hash)
			s.mu.Unlock()
			_ = s.backend.deleteKey(ctx, accessKeyForHash(victim.hash), "")
			deleted = true
			break
		}
		if !deleted {
			break
		}
	}

	// 3) 孤儿 access/lookup 索引清理。
	for hash, access := range accessInfo {
		if _, ok := remaining[hash]; ok {
			continue
		}
		if _, removed := removedHashes[hash]; removed {
			continue
		}
		head, headErr := s.backend.headKey(ctx, recordKeyForHash(hash))
		if headErr == nil {
			_ = head
			continue
		}
		if !errors.Is(headErr, ErrNotFound) {
			continue
		}
		if err := s.backend.deleteKey(ctx, accessKeyForHash(hash), access.ETag); err == nil {
			result.Orphans++
		}
	}
	type gcLookupItem struct {
		kind string
		key  string
		obj  keyObject
	}
	var lookupItems []gcLookupItem
	for _, spec := range []struct {
		kind   string
		prefix string
	}{
		{kind: "url", prefix: "lookup/url/"},
		{kind: "source", prefix: "lookup/source/"},
	} {
		lookups, listErr := s.backend.listKeys(ctx, spec.prefix)
		if listErr != nil {
			continue
		}
		for _, item := range lookups {
			if err := ctx.Err(); err != nil {
				return result, objectContextError(err)
			}
			obj, getErr := s.backend.getKey(ctx, item.Key, 64<<10)
			if getErr != nil {
				continue
			}
			lookupItems = append(lookupItems, gcLookupItem{kind: spec.kind, key: item.Key, obj: obj})
		}
	}
	if len(lookupItems) > 0 {
		const (
			lookupMetaMissing = iota
			lookupMetaLive
			lookupMetaUnavailable
		)
		type gcLookupMeta struct {
			entry  Entry
			status int
		}
		metaCache := make(map[string]gcLookupMeta, len(remaining))
		loadMeta := func(hash string) gcLookupMeta {
			if cached, ok := metaCache[hash]; ok {
				return cached
			}
			var out gcLookupMeta
			head, headErr := s.backend.headKey(ctx, recordKeyForHash(hash))
			switch {
			case errors.Is(headErr, ErrNotFound):
				out.status = lookupMetaMissing
			case headErr != nil:
				out.status = lookupMetaUnavailable
			default:
				entry, _, headerErr := s.readRecordHeader(ctx, hash, &head)
				switch {
				case errors.Is(headerErr, ErrNotFound), errors.Is(headerErr, ErrCorrupt):
					out.status = lookupMetaMissing
				case headerErr != nil:
					out.status = lookupMetaUnavailable
				default:
					out.entry = entry
					out.status = lookupMetaLive
				}
			}
			metaCache[hash] = out
			return out
		}
		type gcLookupCandidate struct {
			hash  string
			entry Entry
		}
		candidates := map[string][]gcLookupCandidate{}
		for hash := range remaining {
			meta := loadMeta(hash)
			if meta.status != lookupMetaLive || entryExpired(meta.entry, now) {
				continue
			}
			if meta.entry.SourceURL != "" {
				k := lookupIndexKey("url", meta.entry.SourceURL)
				candidates[k] = append(candidates[k], gcLookupCandidate{hash: hash, entry: meta.entry})
			}
			if meta.entry.SourceKey != "" {
				k := lookupIndexKey("source", meta.entry.SourceKey)
				candidates[k] = append(candidates[k], gcLookupCandidate{hash: hash, entry: meta.entry})
			}
		}
		lookupEntryMatches := func(kind, indexKey string, entry Entry) bool {
			switch kind {
			case "url":
				return entry.SourceURL != "" && lookupIndexKey("url", entry.SourceURL) == indexKey
			case "source":
				return entry.SourceKey != "" && lookupIndexKey("source", entry.SourceKey) == indexKey
			default:
				return false
			}
		}
		for _, item := range lookupItems {
			if err := ctx.Err(); err != nil {
				return result, objectContextError(err)
			}
			var ref lookupRef
			currentHash := ""
			indexValid := jsonx.Unmarshal(item.obj.Data, &ref) == nil
			if indexValid {
				normalized, normErr := NormalizeHash(ref.Hash)
				if normErr == nil {
					currentHash = normalized
				} else {
					indexValid = false
				}
			}
			currentValid := false
			if indexValid {
				meta := loadMeta(currentHash)
				switch meta.status {
				case lookupMetaUnavailable:
					// 后端瞬时错误不当作孤儿删除，保留给下次 GC。
					continue
				case lookupMetaLive:
					if !entryExpired(meta.entry, now) && lookupEntryMatches(item.kind, item.key, meta.entry) {
						currentValid = true
					}
				}
			}
			if currentValid {
				continue
			}
			bestHash := ""
			var bestEntry Entry
			for _, cand := range candidates[item.key] {
				if cand.hash == currentHash {
					continue
				}
				if newerLookupCandidate(bestHash, bestEntry, cand.hash, cand.entry) {
					bestHash, bestEntry = cand.hash, cand.entry
				}
			}
			if bestHash != "" {
				if err := s.putLookupIndex(ctx, item.key, bestHash); err != nil {
					if ctx.Err() != nil {
						return result, objectContextError(ctx.Err())
					}
					continue
				}
				live, liveErr := s.lookupTargetLive(ctx, bestHash, func(e Entry) bool {
					return lookupEntryMatches(item.kind, item.key, e)
				})
				if liveErr == nil && !live {
					_ = s.removeLookupIndexKeyIfOwner(ctx, item.key, bestHash)
				}
				result.Orphans++
				continue
			}
			if err := s.backend.deleteKey(ctx, item.key, item.obj.Info.ETag); err == nil {
				result.Orphans++
				if indexValid {
					live, liveErr := s.lookupTargetLive(ctx, currentHash, func(e Entry) bool {
						return lookupEntryMatches(item.kind, item.key, e)
					})
					if liveErr == nil && live {
						_ = s.putLookupIndex(ctx, item.key, currentHash)
					}
				}
			} else if ctx.Err() != nil {
				return result, objectContextError(ctx.Err())
			}
		}
	}

	result.Removed = result.Expired + result.Evicted + result.Orphans
	s.gcRemoved.Add(uint64(result.Removed))
	s.gcBytes.Add(result.Bytes)
	s.gcExpired.Add(uint64(result.Expired))
	s.gcEvicted.Add(uint64(result.Evicted))
	s.gcOrphans.Add(uint64(result.Orphans))

	// 刷新本地镜像（保留 GC 期间并发新增的本地条目）。
	s.mu.Lock()
	if !s.closed.Load() {
		newEntries := make(map[string]Entry, len(remaining)+len(s.entries))
		for hash, rec := range remaining {
			newEntries[hash] = rec.entry
		}
		for hash, entry := range s.entries {
			if _, seen := initialHashes[hash]; !seen {
				newEntries[hash] = entry
			}
		}
		s.entries = newEntries
		s.bytes = 0
		for _, entry := range newEntries {
			s.bytes += entry.Size
		}
	}
	s.mu.Unlock()
	return result, nil
}

func (s *ObjectStore) accessRecord(ctx context.Context, hash string) (accessRecord, bool) {
	obj, err := s.backend.getKey(ctx, accessKeyForHash(hash), 64<<10)
	if err != nil {
		return accessRecord{}, false
	}
	var rec accessRecord
	if err := jsonx.Unmarshal(obj.Data, &rec); err != nil {
		return accessRecord{}, false
	}
	return rec, true
}

// Stats 返回缓存统计（对象数/字节/命中/错误/GC/入站）。
func (s *ObjectStore) Stats() Stats {
	if s == nil {
		return Stats{}
	}
	s.mu.Lock()
	entries := len(s.entries)
	bytesLen := s.bytes
	s.mu.Unlock()
	return Stats{
		Entries:          entries,
		Bytes:            bytesLen,
		MaxBytes:         s.cfg.MaxBytes,
		MaxEntries:       s.cfg.MaxEntries,
		Hits:             s.hits.Load(),
		Misses:           s.misses.Load(),
		Evictions:        s.evictions.Load(),
		Expired:          s.expired.Load(),
		Backend:          "object",
		BackendErrors:    s.errors.Load(),
		GCRuns:           s.gcRuns.Load(),
		GCRemoved:        s.gcRemoved.Load(),
		GCBytes:          s.gcBytes.Load(),
		GCExpired:        s.gcExpired.Load(),
		GCEvicted:        s.gcEvicted.Load(),
		GCOrphans:        s.gcOrphans.Load(),
		InboundAttempts:  s.inboundAttempts.Load(),
		InboundSuccess:   s.inboundSuccesses.Load(),
		InboundFailures:  s.inboundFailures.Load(),
		InboundCacheHits: s.inboundCacheHits.Load(),
		InboundBytes:     s.inboundBytes.Load(),
	}
}

// EntrySnapshot 返回当前对象缓存条目副本（按 hash 排序，#430 控制面只读列表）。
func (s *ObjectStore) EntrySnapshot() []Entry {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	out := make([]Entry, 0, len(s.entries))
	for _, entry := range s.entries {
		out = append(out, entry)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Hash < out[j].Hash })
	return out
}

// 入站统计钩子（与 FileStore 一致，#433）。
func (s *ObjectStore) inboundAttempt() { s.inboundAttempts.Add(1) }
func (s *ObjectStore) inboundFailure() { s.inboundFailures.Add(1) }
func (s *ObjectStore) inboundCacheHit() {
	s.inboundCacheHits.Add(1)
}
func (s *ObjectStore) inboundSuccess(bytes int64) {
	s.inboundSuccesses.Add(1)
	s.inboundBytes.Add(bytes)
}
