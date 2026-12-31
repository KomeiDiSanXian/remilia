package media

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// indexFileName 是内容索引文件名，位于缓存根目录。
const indexFileName = "index.json"

// encryptMagic 标记加密对象；没有该前缀的对象按明文读取，便于开启加密后
// 继续使用历史缓存。
var encryptMagic = []byte("RMEDIAC1")

// plaintextEscapeMagic 标记经转义的明文对象（#906）：明文若以 RMEDIAC1、
// RMEDIAC2 或本前缀开头，未加密保存时加一层本前缀，避免被误判为密文。
var plaintextEscapeMagic = []byte("RMEDIAP1")

// Config 是文件缓存配置。
type Config struct {
	// Dir 是缓存根目录；对象位于 <Dir>/ab/cd/<sha256>。
	Dir string
	// MaxBytes 是索引对象的总字节上限；<=0 表示不限制。
	MaxBytes int64
	// MaxEntries 是对象条数上限；<=0 表示不限制。
	MaxEntries int
	// TTL 是对象从写入起算的保留时间；<=0 表示不过期。
	TTL time.Duration
	// UploadTTL 是 (platform, account, hash) -> media_id/URL 上传缓存的保留时间；
	// <=0 时使用默认 24h。仅在 NewCache 中生效。
	UploadTTL time.Duration
	// EncryptKey 是可选的历史单密钥 AES-GCM 密钥，长度必须是 16/24/32 字节。
	// 仅配置该字段时保持 RMEDIAC1 兼容写入；该密钥不会写入日志。
	EncryptKey []byte
	// Keyring 是多 key 加密配置（#583）；非 nil 时新写入使用 active key 的
	// RMEDIAC2 格式，旧 RMEDIAC1/旧 key 对象按头部 key id 解密。
	Keyring *Keyring
	// ObjectStore 是可选的镜像后端；本地文件仍然是权威缓存。
	ObjectStore Backend
	// Backend 选择缓存后端：local（默认）或 object（#432）。
	Backend string
	// ObjectStoreConfig 在 Backend=object 时配置共享 S3 兼容对象存储。
	ObjectStoreConfig *ObjectStoreConfig
	// Now 覆盖时钟，测试使用；nil 时使用 time.Now。
	Now func() time.Time
}

// FileStore 是本地文件系统实现的内容寻址缓存。
type FileStore struct {
	cfg       Config
	crypto    objectCrypto
	indexPath string
	now       func() time.Time

	mu      sync.Mutex
	entries map[string]Entry
	bytes   int64
	closed  bool

	dirLockKey string
	dirLock    *dirTempMutex

	hits      atomic.Uint64
	misses    atomic.Uint64
	evictions atomic.Uint64
	expired   atomic.Uint64

	inboundAttempts  atomic.Uint64
	inboundSuccesses atomic.Uint64
	inboundFailures  atomic.Uint64
	inboundCacheHits atomic.Uint64
	inboundBytes     atomic.Int64

	gcRuns    atomic.Uint64
	gcRemoved atomic.Uint64
	gcBytes   atomic.Int64
	gcExpired atomic.Uint64
	gcEvicted atomic.Uint64
	gcOrphans atomic.Uint64

	// afterRekeyObject 仅测试使用：每个对象迁移完成（已解锁）后调用，用于确定性取消/重跑测试。
	afterRekeyObject func()
	// afterTempCreate 仅测试使用：对象/索引临时文件创建后、写入/rename 前调用，用于
	// 确定性验证临时文件持有目录锁（#907）；nil 时无行为变化。
	afterTempCreate func(kind, tmpPath string)
}

type indexFile struct {
	Version int              `json:"version"`
	Entries map[string]Entry `json:"entries"`
}

// Open 打开或创建文件缓存。
//
// 索引损坏时会把旧文件重命名为 index.json.corrupt-<时间戳>，然后根据磁盘
// 上的对象重建索引；索引中指向缺失文件的条目会被丢弃。
func Open(cfg Config) (*FileStore, error) {
	if strings.TrimSpace(cfg.Dir) == "" {
		return nil, errors.New("media: cache dir is required")
	}
	if cfg.MaxBytes < 0 {
		return nil, errors.New("media: max_bytes must be >= 0")
	}
	if cfg.MaxEntries < 0 {
		return nil, errors.New("media: max_entries must be >= 0")
	}
	if cfg.TTL < 0 {
		return nil, errors.New("media: ttl must be >= 0")
	}
	crypto, err := newObjectCrypto(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Dir, dirPerm); err != nil {
		return nil, fmt.Errorf("media: create cache dir: %w", err)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	dirLockKey, dirLock := acquireDirTempLock(cfg.Dir)
	s := &FileStore{
		cfg:        cfg,
		crypto:     crypto,
		indexPath:  filepath.Join(cfg.Dir, indexFileName),
		now:        now,
		entries:    make(map[string]Entry),
		dirLockKey: dirLockKey,
		dirLock:    dirLock,
	}
	if err := s.loadIndex(); err != nil {
		releaseDirTempLock(s.dirLockKey)
		return nil, err
	}
	return s, nil
}

// Dir 返回缓存根目录。
func (s *FileStore) Dir() string { return s.cfg.Dir }

// BackendKind 返回后端类型标签（#432）。
func (s *FileStore) BackendKind() string { return "local" }

// Health 检查本地缓存状态（#432）。
func (s *FileStore) Health(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return nil
}

// Close 把索引（含内存中的访问时间/命中计数）落盘并拒绝后续操作。
func (s *FileStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	err := s.persistLocked()
	releaseDirTempLock(s.dirLockKey)
	s.dirLockKey = ""
	return err
}

// Put 写入内容；相同 sha256 的字节只占用一个条目。
func (s *FileStore) Put(ctx context.Context, data []byte, meta Meta) (Ref, error) {
	if err := ctx.Err(); err != nil {
		return Ref{}, err
	}
	hash := HashBytes(data)
	ref := Ref{Hash: hash, Size: int64(len(data)), MIME: meta.MIME, Name: meta.Name}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Ref{}, ErrClosed
	}
	now := s.now()
	if entry, ok := s.entries[hash]; ok {
		if entry.Expires.IsZero() || entry.Expires.After(now) {
			s.markAccess(&entry, now)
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
			s.entries[hash] = entry
			if err := s.persistLocked(); err != nil {
				return Ref{}, err
			}
			return s.entryRef(entry), nil
		}
		// TTL 已过：同一份内容重新出现时刷新保留时间，旧条目不能重复计数。
		s.bytes -= entry.Size
		if s.bytes < 0 {
			s.bytes = 0
		}
		delete(s.entries, hash)
	}
	if s.cfg.MaxBytes > 0 && ref.Size > s.cfg.MaxBytes {
		return Ref{}, ErrTooLarge
	}
	if err := s.makeRoomLocked(now, hash, ref.Size, 1); err != nil {
		return Ref{}, err
	}

	raw, err := s.crypto.encrypt(data)
	if err != nil {
		return Ref{}, err
	}
	if err := s.writeRawLocked(hash, raw); err != nil {
		return Ref{}, err
	}
	if s.cfg.ObjectStore != nil {
		if err := s.cfg.ObjectStore.Put(ctx, ref, raw); err != nil {
			if p, pathErr := s.objectPath(hash); pathErr == nil {
				_ = os.Remove(p)
			}
			return Ref{}, fmt.Errorf("media: object store put: %w", err)
		}
	}
	s.bytes += ref.Size
	s.entries[hash] = Entry{
		Ref:       ref,
		Created:   now,
		Accessed:  now,
		Expires:   s.expiry(now),
		SourceURL: meta.SourceURL,
		SourceKey: meta.SourceKey,
	}
	if err := s.trimLocked(now, hash); err != nil {
		return Ref{}, err
	}
	if err := s.persistLocked(); err != nil {
		return Ref{}, err
	}
	return ref, nil
}

// Get 读取完整内容并更新最近访问时间。
func (s *FileStore) Get(ctx context.Context, ref Ref) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, _, err := s.readLocked(ctx, ref)
	return data, err
}

// Open 打开内容流。
//
// 未启用加密且本地对象存在时返回文件句柄；否则（加密、后端回源）返回内存流。
func (s *FileStore) Open(ctx context.Context, ref Ref) (io.ReadCloser, error) {
	normalized, err := normalizeRef(ref)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	entry, ok := s.entries[normalized.Hash]
	if !ok {
		s.misses.Add(1)
		return nil, ErrNotFound
	}
	now := s.now()
	if s.expiredLocked(entry, now) {
		s.removeLocalLocked(normalized.Hash, true)
		_ = s.persistLocked()
		s.misses.Add(1)
		return nil, ErrNotFound
	}
	if !s.crypto.enabled() {
		objPath, pathErr := s.objectPath(normalized.Hash)
		if pathErr != nil {
			return nil, pathErr
		}
		if f, openErr := os.Open(objPath); openErr == nil {
			head := make([]byte, len(encryptMagic))
			n, readErr := io.ReadFull(f, head)
			readable := readErr == nil || errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF)
			reserved := n >= len(head) &&
				(bytes.Equal(head, encryptMagic) || bytes.Equal(head, encryptMagicV2) || bytes.Equal(head, plaintextEscapeMagic))
			verified := false
			if readable && !reserved {
				if _, seekErr := f.Seek(0, io.SeekStart); seekErr == nil {
					if verifyErr := verifyFileHash(f, normalized.Hash); verifyErr == nil {
						if _, seekErr := f.Seek(0, io.SeekStart); seekErr == nil {
							verified = true
						}
					}
				}
			}
			if verified {
				s.recordHitLocked(&entry, now)
				return f, nil
			}
			// 保留 magic 前缀/转义明文、损坏或不完整读取统一交给 readLocked：
			// 由其完成解码、hash 校验、隔离与镜像修复（#906）。
			_ = f.Close()
		}
	}
	data, _, readErr := s.readLocked(ctx, ref)
	if readErr != nil {
		return nil, readErr
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// Stat 返回条目元数据。
func (s *FileStore) Stat(ctx context.Context, ref Ref) (Entry, error) {
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return Entry{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Entry{}, ErrClosed
	}
	entry, ok := s.entries[normalized.Hash]
	if !ok {
		s.misses.Add(1)
		return Entry{}, ErrNotFound
	}
	now := s.now()
	if s.expiredLocked(entry, now) {
		s.removeLocalLocked(normalized.Hash, true)
		_ = s.persistLocked()
		s.misses.Add(1)
		return Entry{}, ErrNotFound
	}
	s.recordHitLocked(&entry, now)
	return entry, nil
}

// Delete 删除本地对象、后端镜像与索引条目。
func (s *FileStore) Delete(ctx context.Context, ref Ref) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	normalized, err := normalizeRef(ref)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if _, ok := s.entries[normalized.Hash]; !ok {
		return ErrNotFound
	}
	var errs []error
	objPath, err := s.objectPath(normalized.Hash)
	if err != nil {
		return err
	}
	if err := os.Remove(objPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	if s.cfg.ObjectStore != nil {
		if err := s.cfg.ObjectStore.Delete(ctx, normalized); err != nil {
			errs = append(errs, err)
		}
	}
	entry := s.entries[normalized.Hash]
	s.bytes -= entry.Size
	if s.bytes < 0 {
		s.bytes = 0
	}
	delete(s.entries, normalized.Hash)
	if err := s.persistLocked(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// LookupURL 按来源 URL 查找已经缓存的对象；用于 URL 尚未过期时避免二次下载。
func (s *FileStore) LookupURL(ctx context.Context, rawURL string) (Ref, bool) {
	if err := ctx.Err(); err != nil || rawURL == "" {
		return Ref{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, entry := range s.entries {
		if entry.SourceURL == rawURL && !s.expiredLocked(entry, now) {
			return s.entryRef(entry), true
		}
	}
	return Ref{}, false
}

// LookupKey 按入站来源键查找已经缓存的对象（#433）；过期条目不命中。
func (s *FileStore) LookupKey(ctx context.Context, key string) (Ref, bool) {
	if err := ctx.Err(); err != nil || key == "" {
		return Ref{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, entry := range s.entries {
		if entry.SourceKey == key && !s.expiredLocked(entry, now) {
			return s.entryRef(entry), true
		}
	}
	return Ref{}, false
}

func (s *FileStore) inboundAttempt()            { s.inboundAttempts.Add(1) }
func (s *FileStore) inboundFailure()            { s.inboundFailures.Add(1) }
func (s *FileStore) inboundCacheHit()           { s.inboundCacheHits.Add(1) }
func (s *FileStore) inboundSuccess(bytes int64) { s.inboundSuccesses.Add(1); s.inboundBytes.Add(bytes) }

// GC 删除过期条目、执行容量淘汰并清理没有索引的孤儿对象。
func (s *FileStore) GC(ctx context.Context, now time.Time) (GCResult, error) {
	if err := ctx.Err(); err != nil {
		return GCResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return GCResult{}, ErrClosed
	}
	if now.IsZero() {
		now = s.now()
	}
	var result GCResult
	for hash, entry := range s.entries {
		if s.expiredLocked(entry, now) {
			s.bytes -= entry.Size
			delete(s.entries, hash)
			if p, pathErr := s.objectPath(hash); pathErr == nil {
				_ = os.Remove(p)
			}
			if s.cfg.ObjectStore != nil {
				_ = s.cfg.ObjectStore.Delete(ctx, s.entryRef(entry))
			}
			result.Expired++
			result.Removed++
			result.Bytes += entry.Size
			s.expired.Add(1)
		}
	}
	result.Evicted = s.evictOverLimitLocked(now, "")
	result.Removed += result.Evicted
	result.Orphans = s.gcOrphansLocked()
	result.Removed += result.Orphans
	s.gcRuns.Add(1)
	s.gcRemoved.Add(uint64(result.Removed))
	s.gcBytes.Add(result.Bytes)
	s.gcExpired.Add(uint64(result.Expired))
	s.gcEvicted.Add(uint64(result.Evicted))
	s.gcOrphans.Add(uint64(result.Orphans))
	if err := s.persistLocked(); err != nil {
		return result, err
	}
	return result, nil
}

// Stats 返回统计快照。
func (s *FileStore) Stats() Stats {
	s.mu.Lock()
	entries := len(s.entries)
	bytes := s.bytes
	s.mu.Unlock()
	return Stats{
		Entries:          entries,
		Bytes:            bytes,
		MaxBytes:         s.cfg.MaxBytes,
		MaxEntries:       s.cfg.MaxEntries,
		Hits:             s.hits.Load(),
		Misses:           s.misses.Load(),
		Evictions:        s.evictions.Load(),
		Expired:          s.expired.Load(),
		InboundAttempts:  s.inboundAttempts.Load(),
		InboundSuccess:   s.inboundSuccesses.Load(),
		InboundFailures:  s.inboundFailures.Load(),
		InboundCacheHits: s.inboundCacheHits.Load(),
		InboundBytes:     s.inboundBytes.Load(),
		Backend:          "local",
		GCRuns:           s.gcRuns.Load(),
		GCRemoved:        s.gcRemoved.Load(),
		GCBytes:          s.gcBytes.Load(),
		GCExpired:        s.gcExpired.Load(),
		GCEvicted:        s.gcEvicted.Load(),
		GCOrphans:        s.gcOrphans.Load(),
	}
}

// EntrySnapshot 返回当前缓存条目副本（按 hash 排序，#430 控制面只读列表）。
func (s *FileStore) EntrySnapshot() []Entry {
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

// readLocked 读取并解密对象；调用方必须持有 s.mu。
//
// 本地读取必须校验明文 sha256；损坏时隔离本地对象并尝试从对象后端镜像
// 恢复（#906）。读路径绝不删除对象后端镜像：只有确认的后端 ErrNotFound 才
// 移除本地索引条目，瞬时后端错误保留条目与镜像并返回包装后的错误。
func (s *FileStore) readLocked(ctx context.Context, ref Ref) ([]byte, Entry, error) {
	normalized, err := normalizeRef(ref)
	if err != nil {
		return nil, Entry{}, err
	}
	if s.closed {
		return nil, Entry{}, ErrClosed
	}
	hash := normalized.Hash
	entry, ok := s.entries[hash]
	if !ok {
		s.misses.Add(1)
		return nil, Entry{}, ErrNotFound
	}
	now := s.now()
	if s.expiredLocked(entry, now) {
		s.removeLocalLocked(hash, true)
		_ = s.persistLocked()
		s.misses.Add(1)
		return nil, Entry{}, ErrNotFound
	}
	objPath, pathErr := s.objectPath(hash)
	if pathErr != nil {
		return nil, Entry{}, pathErr
	}
	raw, localErr := os.ReadFile(objPath)
	if localErr == nil {
		plain, _, verifyErr := s.crypto.decodeAndVerify(raw, hash)
		if verifyErr == nil {
			s.recordHitLocked(&entry, now)
			return plain, entry, nil
		}
		if errors.Is(verifyErr, errHashMismatch) {
			return s.healCorruptLocalLocked(ctx, normalized, entry, now, verifyErr)
		}
		// 密文格式/密钥错误返回 typed error，不自动隔离删除本地对象。
		return nil, Entry{}, verifyErr
	}
	if !errors.Is(localErr, fs.ErrNotExist) {
		return s.restoreUnavailableLocalLocked(ctx, normalized, entry, now, fmt.Errorf("media: read local object: %w", localErr))
	}
	return s.restoreMissingLocalLocked(ctx, normalized, entry, now)
}

// restoreMissingLocalLocked 处理本地对象缺失：回源镜像或按未命中清理（#906）。
func (s *FileStore) restoreMissingLocalLocked(ctx context.Context, normalized Ref, entry Entry, now time.Time) ([]byte, Entry, error) {
	hash := normalized.Hash
	if s.cfg.ObjectStore == nil {
		s.removeLocalLocked(hash, false)
		_ = s.persistLocked()
		s.misses.Add(1)
		return nil, Entry{}, ErrNotFound
	}
	raw, getErr := s.cfg.ObjectStore.Get(ctx, normalized)
	if getErr != nil {
		if errors.Is(getErr, ErrNotFound) {
			// 确认镜像也不存在：只移除本地元数据，绝不调用后端 Delete。
			s.removeLocalLocked(hash, false)
			_ = s.persistLocked()
			s.misses.Add(1)
			return nil, Entry{}, ErrNotFound
		}
		// 瞬时/其他后端错误：保留索引条目与镜像，交由调用方重试。
		return nil, Entry{}, fmt.Errorf("media: object store get: %w", getErr)
	}
	plain, _, verifyErr := s.crypto.decodeAndVerify(raw, hash)
	if verifyErr != nil {
		return nil, Entry{}, fmt.Errorf("media: object store read object: %w", verifyErr)
	}
	// 原子写回本地缓存；写回失败不阻断本次有效字节的返回。
	_ = s.writeRawLocked(hash, raw)
	s.recordHitLocked(&entry, now)
	return plain, entry, nil
}

// restoreUnavailableLocalLocked 处理本地对象非缺失类读取错误（#906）。
func (s *FileStore) restoreUnavailableLocalLocked(ctx context.Context, normalized Ref, entry Entry, now time.Time, localErr error) ([]byte, Entry, error) {
	if s.cfg.ObjectStore == nil {
		return nil, Entry{}, localErr
	}
	raw, getErr := s.cfg.ObjectStore.Get(ctx, normalized)
	if getErr != nil {
		if errors.Is(getErr, ErrNotFound) {
			return nil, Entry{}, localErr
		}
		return nil, Entry{}, errors.Join(localErr, fmt.Errorf("media: object store get: %w", getErr))
	}
	plain, _, verifyErr := s.crypto.decodeAndVerify(raw, normalized.Hash)
	if verifyErr != nil {
		return nil, Entry{}, errors.Join(localErr, fmt.Errorf("media: object store read object: %w", verifyErr))
	}
	_ = s.writeRawLocked(normalized.Hash, raw)
	s.recordHitLocked(&entry, now)
	return plain, entry, nil
}

// healCorruptLocalLocked 隔离损坏的本地对象并尝试从镜像恢复（#906）。
func (s *FileStore) healCorruptLocalLocked(ctx context.Context, normalized Ref, entry Entry, now time.Time, corruptErr error) ([]byte, Entry, error) {
	hash := normalized.Hash
	// 隔离（删除）损坏本地文件，防止继续被服务。
	if p, pathErr := s.objectPath(hash); pathErr == nil {
		_ = os.Remove(p)
	}
	if s.cfg.ObjectStore == nil {
		s.removeEntryLocked(hash, false)
		_ = s.persistLocked()
		s.misses.Add(1)
		return nil, Entry{}, corruptErr
	}
	raw, getErr := s.cfg.ObjectStore.Get(ctx, normalized)
	if getErr != nil {
		if errors.Is(getErr, ErrNotFound) {
			s.removeEntryLocked(hash, false)
			_ = s.persistLocked()
			s.misses.Add(1)
			return nil, Entry{}, corruptErr
		}
		// 瞬时后端错误：保留元数据条目与镜像，不把损坏字节当作未命中删除。
		return nil, Entry{}, errors.Join(corruptErr, fmt.Errorf("media: object store get: %w", getErr))
	}
	plain, _, verifyErr := s.crypto.decodeAndVerify(raw, hash)
	if verifyErr != nil {
		return nil, Entry{}, errors.Join(corruptErr, fmt.Errorf("media: object store read object: %w", verifyErr))
	}
	_ = s.writeRawLocked(hash, raw)
	s.recordHitLocked(&entry, now)
	return plain, entry, nil
}

// verifyFileHash 流式校验文件内容 sha256，避免把大对象整体读入内存（#906）。
func verifyFileHash(f *os.File, expected string) error {
	h := sha256.New()
	buf := make([]byte, 32*1024)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != expected {
		return fmt.Errorf("%w: %w", ErrCorrupt, errHashMismatch)
	}
	return nil
}

// markAccess 更新最近访问时间，不影响命中计数；由下一次结构变更写入或 Close
// 一并落盘（#896）。
func (s *FileStore) markAccess(entry *Entry, now time.Time) {
	entry.Accessed = now
}

// recordHitLocked 更新内存中的访问时间与命中计数（#896）。
//
// 读命中不重写索引：结构变更、GC、修复或 Close 时会把累计的访问元数据随
// 完整索引一起同步落盘。进程崩溃可能丢失最近未落盘的命中计数，但对象字节、
// TTL、MIME/Name 与来源索引仍保持原有持久化语义。
func (s *FileStore) recordHitLocked(entry *Entry, now time.Time) {
	s.hits.Add(1)
	entry.Accessed = now
	entry.Hits++
	s.entries[entry.Hash] = *entry
}

// expiry 返回写入时间的 TTL 截止点；TTL 为 0 时返回零值。
func (s *FileStore) expiry(now time.Time) time.Time {
	if s.cfg.TTL <= 0 {
		return time.Time{}
	}
	return now.Add(s.cfg.TTL)
}

func (s *FileStore) expiredLocked(entry Entry, now time.Time) bool {
	return !entry.Expires.IsZero() && !now.Before(entry.Expires)
}

// entryRef 复制条目的公开引用字段。
func (s *FileStore) entryRef(entry Entry) Ref {
	return Ref{Hash: entry.Hash, Size: entry.Size, MIME: entry.MIME, Name: entry.Name}
}

// objectPath 返回内容的分片路径 <dir>/ab/cd/<hash>。
//
// 只接受规范的小写 64 位十六进制 sha256；带前缀、大写、空白、短 hash 或路径
// 分隔符/traversal 的输入返回 ErrInvalidHash，绝不拼接越界路径（#907）。
func (s *FileStore) objectPath(hash string) (string, error) {
	if _, err := canonicalHash(hash); err != nil {
		return "", err
	}
	return filepath.Join(s.cfg.Dir, hash[:shardLen], hash[shardLen:shardLen*shardParts], hash), nil
}

// makeRoomLocked 在写入前按 LRU 腾出容量。
func (s *FileStore) makeRoomLocked(now time.Time, protect string, needBytes int64, needEntries int) error {
	_ = now
	if s.cfg.MaxBytes > 0 && needBytes > s.cfg.MaxBytes {
		return ErrTooLarge
	}
	for s.overLimit(s.bytes+needBytes, len(s.entries)+needEntries) {
		victim, ok := s.oldestLocked(protect, len(s.entries) > 1)
		if !ok {
			break
		}
		s.removeLocked(victim, false)
	}
	if s.overLimit(s.bytes+needBytes, len(s.entries)+needEntries) {
		return ErrTooLarge
	}
	return nil
}

func (s *FileStore) overLimit(bytes int64, entries int) bool {
	if s.cfg.MaxBytes > 0 && bytes > s.cfg.MaxBytes {
		return true
	}
	return s.cfg.MaxEntries > 0 && entries > s.cfg.MaxEntries
}

// trimLocked 在 Put 完成后再次执行容量限制，保护刚写入的对象。
func (s *FileStore) trimLocked(now time.Time, protect string) error {
	_ = now
	for s.overLimit(s.bytes, len(s.entries)) {
		victim, ok := s.oldestLocked(protect, len(s.entries) > 1)
		if !ok {
			break
		}
		s.removeLocked(victim, false)
	}
	return nil
}

// evictOverLimitLocked 在 GC 中执行容量淘汰。
func (s *FileStore) evictOverLimitLocked(now time.Time, protect string) int {
	_ = now
	count := 0
	for s.overLimit(s.bytes, len(s.entries)) {
		victim, ok := s.oldestLocked(protect, len(s.entries) > 1)
		if !ok {
			break
		}
		s.removeLocked(victim, false)
		count++
	}
	return count
}

// oldestLocked 返回访问时间最早的条目；allowProtect 为 false 时不排除 protect。
func (s *FileStore) oldestLocked(protect string, allowProtect bool) (string, bool) {
	var victim string
	var oldest time.Time
	for hash, entry := range s.entries {
		if allowProtect && protect != "" && hash == protect {
			continue
		}
		accessed := entry.Accessed
		if accessed.IsZero() {
			accessed = entry.Created
		}
		if victim == "" || accessed.Before(oldest) || (accessed.Equal(oldest) && hash < victim) {
			victim = hash
			oldest = accessed
		}
	}
	return victim, victim != ""
}

// removeEntryLocked 只移除内存索引条目与容量计数，不触碰文件/后端镜像。
func (s *FileStore) removeEntryLocked(hash string, expired bool) (Entry, bool) {
	entry, ok := s.entries[hash]
	if !ok {
		return Entry{}, false
	}
	s.bytes -= entry.Size
	if s.bytes < 0 {
		s.bytes = 0
	}
	delete(s.entries, hash)
	if expired {
		s.expired.Add(1)
	} else {
		s.evictions.Add(1)
	}
	return entry, true
}

// removeLocalLocked 删除本地对象与索引条目，但不删除对象后端镜像（#906）。
// 用于读路径的过期/缺失/损坏清理，读操作从不破坏权威镜像。
func (s *FileStore) removeLocalLocked(hash string, expired bool) {
	if _, ok := s.removeEntryLocked(hash, expired); !ok {
		return
	}
	if p, err := s.objectPath(hash); err == nil {
		_ = os.Remove(p)
	}
}

// removeLocked 删除条目及其本地/后端对象（写路径淘汰与显式清理使用）。
func (s *FileStore) removeLocked(hash string, expired bool) {
	entry, ok := s.removeEntryLocked(hash, expired)
	if !ok {
		return
	}
	if p, err := s.objectPath(hash); err == nil {
		_ = os.Remove(p)
	}
	if s.cfg.ObjectStore != nil {
		_ = s.cfg.ObjectStore.Delete(context.Background(), s.entryRef(entry))
	}
}

// writeRawLocked 原子写入对象：临时文件 + fsync + rename，权限 0600。
func (s *FileStore) writeRawLocked(hash string, raw []byte) error {
	target, err := s.objectPath(hash)
	if err != nil {
		return err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return fmt.Errorf("media: create shard dir: %w", err)
	}
	unlock := lockTempRead(s.dirLock)
	defer unlock()
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("media: create temp object: %w", err)
	}
	tmpName := tmp.Name()
	if s.afterTempCreate != nil {
		s.afterTempCreate("object", tmpName)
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
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	// Windows 上目录 fsync 不可用；文件本身已经 Sync。
	_ = syncDir(dir)
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// loadIndex 读取索引；损坏时隔离旧文件并按对象重建。
func (s *FileStore) loadIndex() error {
	raw, err := os.ReadFile(s.indexPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("media: read index: %w", err)
	}
	var idx indexFile
	if unmarshalErr := jsonx.Unmarshal(raw, &idx); unmarshalErr != nil {
		s.quarantineIndex()
		return s.rebuildIndex()
	}
	if idx.Version > indexVersion {
		return fmt.Errorf("media: unsupported index version %d", idx.Version)
	}
	removed := false
	for hash, entry := range idx.Entries {
		normalized, normalizeErr := NormalizeHash(hash)
		if normalizeErr != nil || normalized != hash {
			delete(idx.Entries, hash)
			removed = true
			continue
		}
		if entry.Hash == "" {
			entry.Hash = hash
		}
		objPath, pathErr := s.objectPath(hash)
		if pathErr != nil {
			delete(idx.Entries, hash)
			removed = true
			continue
		}
		if _, statErr := os.Stat(objPath); statErr != nil {
			// 配置镜像时保留缺失本地对象的条目，读取时可从镜像恢复（#906）；
			// 纯本地缓存仍在打开时丢弃缺失文件条目。
			if s.cfg.ObjectStore == nil {
				delete(idx.Entries, hash)
				removed = true
				continue
			}
		}
		if entry.Created.IsZero() {
			entry.Created = s.now()
		}
		if entry.Accessed.IsZero() {
			entry.Accessed = entry.Created
		}
		idx.Entries[hash] = entry
	}
	s.entries = idx.Entries
	if s.entries == nil {
		s.entries = make(map[string]Entry)
	}
	for _, entry := range s.entries {
		s.bytes += entry.Size
	}
	if removed {
		return s.persistLocked()
	}
	return nil
}

// quarantineIndex 把损坏的索引改名，避免覆盖后无法排查。
func (s *FileStore) quarantineIndex() {
	backup := fmt.Sprintf("%s.corrupt-%d", s.indexPath, s.now().UnixNano())
	_ = os.Rename(s.indexPath, backup)
}

// rebuildIndex 扫描分片目录重建索引。
func (s *FileStore) rebuildIndex() error {
	now := s.now()
	entries := make(map[string]Entry)
	err := filepath.WalkDir(s.cfg.Dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !isObjectName(d.Name()) {
			return nil
		}
		rel, relErr := filepath.Rel(s.cfg.Dir, p)
		if relErr != nil {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) != shardLen+1 {
			return nil
		}
		if parts[0] != d.Name()[:shardLen] || parts[1] != d.Name()[shardLen:shardLen*shardParts] {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		created := info.ModTime()
		if created.IsZero() {
			created = now
		}
		entry := Entry{
			Hash: d.Name(), Size: info.Size(),
			Created:  created,
			Accessed: created,
			Expires:  expiryFor(created, s.cfg.TTL),
		}
		if !s.crypto.enabled() {
			entry.MIME, entry.Name = sniffFile(p)
		}
		entries[d.Name()] = entry
		return nil
	})
	if err != nil {
		return fmt.Errorf("media: rebuild index: %w", err)
	}
	s.entries = entries
	s.bytes = 0
	for _, entry := range entries {
		s.bytes += entry.Size
	}
	return s.persistLocked()
}

func expiryFor(created time.Time, ttl time.Duration) time.Time {
	if ttl <= 0 {
		return time.Time{}
	}
	return created.Add(ttl)
}

// sniffFile 用内容嗅探 MIME；对象文件名固定为 hash，无法从扩展名判断。
func sniffFile(p string) (mime, name string) {
	f, err := os.Open(p)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, _ := io.ReadFull(f, buf)
	if n <= 0 {
		return "", ""
	}
	return http.DetectContentType(buf[:n]), ""
}

// gcOrphansLocked 删除分片目录下没有索引的 hash 文件和残留临时文件。
//
// 扫描/删除期间持有目录写锁，与 FileStore/UploadCache 的临时文件提交读锁互斥，
// 不会删除正在 CreateTemp → rename 的 .tmp-*/.index-*/.uploads-* 文件（#907）。
func (s *FileStore) gcOrphansLocked() int {
	unlock := lockTempWrite(s.dirLock)
	defer unlock()
	removed := 0
	_ = filepath.WalkDir(s.cfg.Dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".tmp-") || strings.HasPrefix(name, ".index-") || strings.HasPrefix(name, ".uploads-") {
			if err := os.Remove(p); err == nil {
				removed++
			}
			return nil
		}
		if !isObjectName(name) {
			return nil
		}
		if _, ok := s.entries[name]; !ok {
			if err := os.Remove(p); err == nil {
				removed++
			}
		}
		return nil
	})
	return removed
}

// isObjectName 判断文件名是否像 64 位十六进制 sha256。
func isObjectName(name string) bool {
	if len(name) != sha256HexSize {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}

// persistLocked 原子写入索引：临时文件 + fsync + rename。
//
// 只在结构变更（Put/元数据刷新/Delete/GC/惰性过期清理/修复）与 Close 时调用；
// 读命中仅更新内存元数据，不在这里触发整表排序/序列化/fsync（#896）。
func (s *FileStore) persistLocked() error {
	hashes := make([]string, 0, len(s.entries))
	for hash := range s.entries {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	idx := indexFile{Version: indexVersion, Entries: make(map[string]Entry, len(hashes))}
	for _, hash := range hashes {
		idx.Entries[hash] = s.entries[hash]
	}
	raw, err := jsonx.MarshalIndent(idx)
	if err != nil {
		return fmt.Errorf("media: encode index: %w", err)
	}
	if err := os.MkdirAll(s.cfg.Dir, dirPerm); err != nil {
		return err
	}
	unlock := lockTempRead(s.dirLock)
	defer unlock()
	tmp, err := os.CreateTemp(s.cfg.Dir, ".index-*")
	if err != nil {
		return fmt.Errorf("media: create index temp: %w", err)
	}
	tmpName := tmp.Name()
	if s.afterTempCreate != nil {
		s.afterTempCreate("index", tmpName)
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
	if err := os.Rename(tmpName, s.indexPath); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("media: replace index: %w", err)
	}
	return nil
}

// encryptData 使用 AES-256-GCM 加密；输出为 magic|nonce|ciphertext。
func encryptData(key, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(encryptMagic)+len(nonce)+len(plain)+gcm.Overhead())
	out = append(out, encryptMagic...)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plain, nil)
	return out, nil
}

// decryptData 解密 encryptData 的输出；明文对象原样返回，兼容后开加密。
func decryptData(key, raw []byte) ([]byte, error) {
	if !bytes.HasPrefix(raw, encryptMagic) {
		return raw, nil
	}
	if len(key) == 0 {
		return nil, ErrNoKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	rest := raw[len(encryptMagic):]
	if len(rest) < gcm.NonceSize() {
		return nil, fmt.Errorf("%w: media: encrypted object is truncated", ErrCorrupt)
	}
	nonce := rest[:gcm.NonceSize()]
	plain, err := gcm.Open(nil, nonce, rest[gcm.NonceSize():], nil)
	if err != nil {
		return nil, fmt.Errorf("%w: media: decrypt object: %w", ErrWrongKey, err)
	}
	return plain, nil
}

// 编译期断言：FileStore 必须实现 Store。
var _ Store = (*FileStore)(nil)
