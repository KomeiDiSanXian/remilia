package control

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// DefaultIdempotencyTTL 是幂等记录默认保留时间。
const DefaultIdempotencyTTL = 24 * time.Hour

// 幂等记录总量上限；超限时丢弃最旧的记录，避免文件无界增长。
const maxIdempotencyRecords = 10000

// IdempotencyRecord 缓存一次写请求的状态、脱敏后的响应体与可重放响应头。
//
// Headers 是选择性保存的响应头（至少包含 ETag），值在保存前已脱敏（#919）；
// 旧版本记录缺少该字段时按空 map 处理，保持 schema 向后兼容。
type IdempotencyRecord struct {
	Key         string            `json:"key"`
	RequestHash string            `json:"request_hash"`
	Status      int               `json:"status"`
	Body        string            `json:"body"`
	BodyHash    string            `json:"body_hash"`
	Headers     map[string]string `json:"headers,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
}

// IdempotencyStore 是 Idempotency-Key 的持久化接口。
//
// Get 只返回未过期记录；Put 负责覆盖旧记录并做容量控制。
type IdempotencyStore interface {
	Get(key string) (IdempotencyRecord, bool)
	Put(record IdempotencyRecord) error
}

// MemoryIdempotencyStore 是进程内实现，用于测试或文件不可用时回退。
type MemoryIdempotencyStore struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	records map[string]IdempotencyRecord
}

// NewMemoryIdempotencyStore 创建内存幂等存储；ttl<=0 时使用 24h。
func NewMemoryIdempotencyStore(ttl time.Duration) *MemoryIdempotencyStore {
	return newMemoryIdempotencyStore(ttl, time.Now)
}

func newMemoryIdempotencyStore(ttl time.Duration, now func() time.Time) *MemoryIdempotencyStore {
	if ttl <= 0 {
		ttl = DefaultIdempotencyTTL
	}
	if now == nil {
		now = time.Now
	}
	return &MemoryIdempotencyStore{
		ttl:     ttl,
		now:     now,
		records: make(map[string]IdempotencyRecord),
	}
}

// Get 返回未过期记录。
func (m *MemoryIdempotencyStore) Get(key string) (IdempotencyRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[key]
	if !ok {
		return IdempotencyRecord{}, false
	}
	if m.expired(record) {
		delete(m.records, key)
		return IdempotencyRecord{}, false
	}
	return record, true
}

// Put 写入记录并清理过期项。
func (m *MemoryIdempotencyStore) Put(record IdempotencyRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	m.records[record.Key] = record
	return nil
}

func (m *MemoryIdempotencyStore) expired(record IdempotencyRecord) bool {
	return !record.CreatedAt.Add(m.ttl).After(m.now())
}

func (m *MemoryIdempotencyStore) pruneLocked() {
	for key, record := range m.records {
		if m.expired(record) {
			delete(m.records, key)
		}
	}
	if len(m.records) < maxIdempotencyRecords {
		return
	}
	type entry struct {
		key string
		at  time.Time
	}
	entries := make([]entry, 0, len(m.records))
	for key, record := range m.records {
		entries = append(entries, entry{key: key, at: record.CreatedAt})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].at.Before(entries[j].at) })
	for i := 0; i < len(entries)-maxIdempotencyRecords+1; i++ {
		delete(m.records, entries[i].key)
	}
}

type idempotencyFile struct {
	Version int                          `json:"version"`
	Records map[string]IdempotencyRecord `json:"records"`
}

// FileIdempotencyStore 把幂等记录持久化到单个 JSON 文件（原子替换写入）。
//
// admin 是单进程低写入量场景；每次 Put 都会重写整个文件，记录数由
// maxIdempotencyRecords 限制。
type FileIdempotencyStore struct {
	mu      sync.Mutex
	path    string
	ttl     time.Duration
	now     func() time.Time
	records map[string]IdempotencyRecord
}

// OpenFileIdempotencyStore 打开（或创建）幂等记录文件。
//
// 文件不存在时初始化为空；文件损坏时返回错误，调用方应回退到内存存储而不是
// 静默丢弃已有记录。
func OpenFileIdempotencyStore(path string, ttl time.Duration) (*FileIdempotencyStore, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("control: idempotency path is required")
	}
	if ttl <= 0 {
		ttl = DefaultIdempotencyTTL
	}
	store := &FileIdempotencyStore{
		path:    path,
		ttl:     ttl,
		now:     time.Now,
		records: make(map[string]IdempotencyRecord),
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return nil, fmt.Errorf("control: idempotency dir: %w", err)
			}
			return store, nil
		}
		return nil, fmt.Errorf("control: read idempotency store: %w", err)
	}
	if len(raw) == 0 {
		return store, nil
	}
	var data idempotencyFile
	if err := jsonx.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("control: decode idempotency store: %w", err)
	}
	for key, record := range data.Records {
		if record.Key == "" {
			record.Key = key
		}
		store.records[key] = record
	}
	store.pruneLocked()
	return store, nil
}

// Path 返回幂等文件路径。
func (f *FileIdempotencyStore) Path() string {
	if f == nil {
		return ""
	}
	return f.path
}

// Get 返回未过期记录。
func (f *FileIdempotencyStore) Get(key string) (IdempotencyRecord, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	record, ok := f.records[key]
	if !ok {
		return IdempotencyRecord{}, false
	}
	if f.expiredLocked(record) {
		delete(f.records, key)
		return IdempotencyRecord{}, false
	}
	return record, true
}

// Put 持久化一条记录。
func (f *FileIdempotencyStore) Put(record IdempotencyRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruneLocked()
	f.records[record.Key] = record
	return f.saveLocked()
}

func (f *FileIdempotencyStore) expiredLocked(record IdempotencyRecord) bool {
	return !record.CreatedAt.Add(f.ttl).After(f.now())
}

func (f *FileIdempotencyStore) pruneLocked() {
	for key, record := range f.records {
		if f.expiredLocked(record) {
			delete(f.records, key)
		}
	}
	if len(f.records) < maxIdempotencyRecords {
		return
	}
	type entry struct {
		key string
		at  time.Time
	}
	entries := make([]entry, 0, len(f.records))
	for key, record := range f.records {
		entries = append(entries, entry{key: key, at: record.CreatedAt})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].at.Before(entries[j].at) })
	for i := 0; i < len(entries)-maxIdempotencyRecords+1; i++ {
		delete(f.records, entries[i].key)
	}
}

func (f *FileIdempotencyStore) saveLocked() error {
	raw, err := jsonx.MarshalIndent(idempotencyFile{Version: 1, Records: f.records})
	if err != nil {
		return fmt.Errorf("control: encode idempotency store: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return fmt.Errorf("control: idempotency dir: %w", err)
	}
	dir := filepath.Dir(f.path)
	temp, err := os.CreateTemp(dir, ".admin-idempotency-*")
	if err != nil {
		return fmt.Errorf("control: create idempotency temp: %w", err)
	}
	tempName := temp.Name()
	defer func() { _ = os.Remove(tempName) }()
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return fmt.Errorf("control: chmod idempotency temp: %w", err)
	}
	if _, err := temp.Write(raw); err != nil {
		_ = temp.Close()
		return fmt.Errorf("control: write idempotency store: %w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("control: sync idempotency store: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("control: close idempotency temp: %w", err)
	}
	if err := os.Rename(tempName, f.path); err != nil {
		return fmt.Errorf("control: replace idempotency store: %w", err)
	}
	return nil
}

// hashString 返回 SHA-256 的十六进制表示。
func hashString(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
