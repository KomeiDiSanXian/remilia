package media

// rekey.go 实现媒体缓存 at-rest 密钥检查与离线/有界 rekey（#583）。
//
// Rekey 逐个对象读取、用旧 key 解密并校验内容 sha256，再以 active key 重新
// 加密并原子替换；local 后端保持 index/上传映射/TTL/元数据不变，object 后端
// 保持记录 header 与元数据不变并使用 If-Match 条件 PUT 避免覆盖并发更新。
// 支持 dry-run、取消后重跑、失败不破坏旧对象、重复执行幂等。

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// KeyReport 是媒体缓存对象 key 分布快照（不含密钥材料）。
type KeyReport struct {
	Backend           string         `json:"backend,omitempty"`
	ActiveKeyID       string         `json:"active_key_id,omitempty"`
	KeyIDs            []string       `json:"key_ids,omitempty"`
	Scanned           int            `json:"scanned"`
	Plaintext         int            `json:"plaintext"`
	LegacyFormat      int            `json:"legacy_format"`
	ByKeyID           map[string]int `json:"by_key_id,omitempty"`
	OldKeyObjects     int            `json:"old_key_objects"`
	UnknownKeyObjects int            `json:"unknown_key_objects"`
	Errors            int            `json:"errors,omitempty"`
}

func (r *KeyReport) observe(crypto objectCrypto, cls rawEncryptionClass) {
	r.Scanned++
	if cls.keyID != "" {
		if r.ByKeyID == nil {
			r.ByKeyID = make(map[string]int)
		}
		r.ByKeyID[cls.keyID]++
	}
	if !cls.encrypted {
		r.Plaintext++
		return
	}
	if cls.kind == "legacy" {
		r.LegacyFormat++
	}
	if cls.keyID != crypto.activeKeyID() {
		r.OldKeyObjects++
	}
	if !crypto.hasKey(cls.keyID) {
		r.UnknownKeyObjects++
	}
}

// RekeyOptions 控制 rekey 行为。
type RekeyOptions struct {
	// DryRun 只统计将迁移的对象并验证可解密/哈希，不写入任何对象。
	DryRun bool
}

// RekeyReport 是一次 rekey 的计数摘要。
type RekeyReport struct {
	Backend           string `json:"backend"`
	ActiveKeyID       string `json:"active_key_id,omitempty"`
	DryRun            bool   `json:"dry_run,omitempty"`
	Scanned           int    `json:"scanned"`
	Migrated          int    `json:"migrated"`
	AlreadyActive     int    `json:"already_active"`
	LegacyMigrated    int    `json:"legacy_migrated"`
	PlaintextMigrated int    `json:"plaintext_migrated"`
	Failed            int    `json:"failed"`
	OldKeyObjects     int    `json:"old_key_objects"`
}

// KeyReporter 是可选接口：报告对象 key 分布（local/object 实现）。
type KeyReporter interface {
	KeyReport(context.Context) (KeyReport, error)
}

// Rekeyer 是可选接口：把旧 key/明文对象迁移到 active key。
type Rekeyer interface {
	Rekey(context.Context, RekeyOptions) (RekeyReport, error)
}

// KeyReport 返回缓存内容对象的 key 分布。
func (c *Cache) KeyReport(ctx context.Context) (KeyReport, error) {
	if c == nil || c.Store == nil {
		return KeyReport{}, errors.New("media: cache has no store")
	}
	reporter, ok := c.Store.(KeyReporter)
	if !ok {
		return KeyReport{}, errors.New("media: store does not support key inspection")
	}
	return reporter.KeyReport(ctx)
}

// Rekey 把缓存内容对象迁移到 active key。
func (c *Cache) Rekey(ctx context.Context, opts RekeyOptions) (RekeyReport, error) {
	if c == nil || c.Store == nil {
		return RekeyReport{}, errors.New("media: cache has no store")
	}
	rekeyer, ok := c.Store.(Rekeyer)
	if !ok {
		return RekeyReport{}, errors.New("media: store does not support rekey")
	}
	return rekeyer.Rekey(ctx, opts)
}

func readRawClassFile(path string) (rawEncryptionClass, error) {
	f, err := os.Open(path)
	if err != nil {
		return rawEncryptionClass{}, err
	}
	defer f.Close()
	first := make([]byte, len(encryptMagicV2))
	n, readErr := io.ReadFull(f, first)
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return rawEncryptionClass{}, readErr
	}
	if n == 0 {
		return rawEncryptionClass{kind: "plaintext"}, nil
	}
	if n < len(first) {
		return rawEncryptionClass{kind: "plaintext"}, nil
	}
	if string(first) == string(encryptMagic) {
		return rawEncryptionClass{kind: "legacy", keyID: LegacyKeyID, encrypted: true}, nil
	}
	if string(first) != string(encryptMagicV2) {
		return rawEncryptionClass{kind: "plaintext"}, nil
	}
	lenBuf := make([]byte, 2)
	if _, err := io.ReadFull(f, lenBuf); err != nil {
		return rawEncryptionClass{}, fmt.Errorf("%w: encrypted object is truncated", ErrCorrupt)
	}
	keyIDLen := int(binary.BigEndian.Uint16(lenBuf))
	if keyIDLen <= 0 || keyIDLen > maxMediaKeyIDLen {
		return rawEncryptionClass{}, fmt.Errorf("%w: encrypted object has invalid key id header", ErrCorrupt)
	}
	keyID := make([]byte, keyIDLen)
	if _, err := io.ReadFull(f, keyID); err != nil {
		return rawEncryptionClass{}, fmt.Errorf("%w: encrypted object is truncated", ErrCorrupt)
	}
	if err := ValidateKeyID(string(keyID)); err != nil {
		return rawEncryptionClass{}, fmt.Errorf("%w: encrypted object has invalid key id header", ErrCorrupt)
	}
	return rawEncryptionClass{kind: "keyed", keyID: string(keyID), encrypted: true}, nil
}

// InspectFileKeys 只读扫描本地缓存索引与对象头，返回 key 分布；不创建目录、
// 不改写索引，供 doctor/诊断离线使用（#583）。
func InspectFileKeys(ctx context.Context, cfg Config) (KeyReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return KeyReport{}, err
	}
	crypto, err := newObjectCrypto(cfg)
	if err != nil {
		return KeyReport{}, err
	}
	if strings.TrimSpace(cfg.Dir) == "" {
		return KeyReport{}, errors.New("media: cache dir is required")
	}
	report := KeyReport{
		Backend:     "local",
		ActiveKeyID: crypto.activeKeyID(),
		KeyIDs:      crypto.keyIDs(),
	}
	raw, err := os.ReadFile(filepath.Join(cfg.Dir, indexFileName))
	if errors.Is(err, os.ErrNotExist) {
		return report, nil
	}
	if err != nil {
		return report, fmt.Errorf("media: read index: %w", err)
	}
	var idx indexFile
	if err := jsonx.Unmarshal(raw, &idx); err != nil {
		return report, fmt.Errorf("media: decode index: %w", err)
	}
	if idx.Version > indexVersion {
		return report, fmt.Errorf("media: unsupported index version %d", idx.Version)
	}
	hashes := make([]string, 0, len(idx.Entries))
	for rawHash := range idx.Entries {
		hash, err := canonicalHash(rawHash)
		if err != nil {
			// 非规范/非法索引键（含大小写、sha256: 前缀或 ../ 路径穿越）
			// 不拼接文件路径，直接计数跳过（#907）。
			report.Errors++
			continue
		}
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	store := &FileStore{cfg: cfg}
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		path, pathErr := store.objectPath(hash)
		if pathErr != nil {
			report.Errors++
			continue
		}
		cls, err := readRawClassFile(path)
		if err != nil {
			report.Errors++
			continue
		}
		report.observe(crypto, cls)
	}
	return report, nil
}

// KeyReport 返回本地文件缓存的对象 key 分布。
func (s *FileStore) KeyReport(ctx context.Context) (KeyReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return KeyReport{}, err
	}
	if s == nil {
		return KeyReport{}, ErrClosed
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return KeyReport{}, ErrClosed
	}
	hashes := make([]string, 0, len(s.entries))
	invalidEntries := 0
	for rawHash := range s.entries {
		hash, err := canonicalHash(rawHash)
		if err != nil {
			invalidEntries++
			continue
		}
		hashes = append(hashes, hash)
	}
	s.mu.Unlock()
	sort.Strings(hashes)
	report := KeyReport{
		Backend:     "local",
		ActiveKeyID: s.crypto.activeKeyID(),
		KeyIDs:      s.crypto.keyIDs(),
		Errors:      invalidEntries,
	}
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		path, pathErr := s.objectPath(hash)
		if pathErr != nil {
			report.Errors++
			continue
		}
		cls, err := readRawClassFile(path)
		if err != nil {
			report.Errors++
			continue
		}
		report.observe(s.crypto, cls)
	}
	return report, nil
}

// Rekey 把本地缓存对象迁移到 active key（#583）。
func (s *FileStore) Rekey(ctx context.Context, opts RekeyOptions) (RekeyReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil {
		return RekeyReport{}, ErrClosed
	}
	if !s.crypto.enabled() {
		return RekeyReport{}, fmt.Errorf("%w: media rekey requires media.encrypt_key or media.encryption", ErrNoKey)
	}
	if err := ctx.Err(); err != nil {
		return RekeyReport{}, err
	}
	initial, err := s.KeyReport(ctx)
	if err != nil {
		return RekeyReport{}, err
	}
	report := RekeyReport{
		Backend:       "local",
		ActiveKeyID:   s.crypto.activeKeyID(),
		DryRun:        opts.DryRun,
		OldKeyObjects: initial.OldKeyObjects,
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return report, ErrClosed
	}
	hashes := make([]string, 0, len(s.entries))
	for hash := range s.entries {
		hashes = append(hashes, hash)
	}
	s.mu.Unlock()
	sort.Strings(hashes)
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return report, ErrClosed
		}
		entry, ok := s.entries[hash]
		if !ok {
			s.mu.Unlock()
			continue
		}
		objPath, pathErr := s.objectPath(hash)
		if pathErr != nil {
			s.mu.Unlock()
			report.Failed++
			return report, pathErr
		}
		raw, err := os.ReadFile(objPath)
		if err != nil {
			s.mu.Unlock()
			report.Failed++
			return report, fmt.Errorf("media: rekey read object: %w", err)
		}
		report.Scanned++
		origCls, origClsErr := s.crypto.classifyRaw(raw)
		plain, cls, err := s.crypto.decodeAndVerify(raw, entry.Hash)
		if err != nil {
			s.mu.Unlock()
			report.Failed++
			if errors.Is(err, errHashMismatch) {
				return report, fmt.Errorf("%w: rekey content hash mismatch for %s", ErrCorrupt, entry.Hash)
			}
			return report, err
		}
		if cls.encrypted && cls.keyID == s.crypto.activeKeyID() {
			report.AlreadyActive++
			s.mu.Unlock()
			continue
		}
		if opts.DryRun {
			report.Migrated++
			if cls.kind == "legacy" {
				report.LegacyMigrated++
			}
			if cls.kind == "plaintext" {
				report.PlaintextMigrated++
			}
			s.mu.Unlock()
			continue
		}
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return report, err
		}
		newRaw, err := s.crypto.encrypt(plain)
		if err != nil {
			s.mu.Unlock()
			report.Failed++
			return report, err
		}
		if err := s.writeRawLocked(hash, newRaw); err != nil {
			s.mu.Unlock()
			report.Failed++
			return report, fmt.Errorf("media: rekey write object: %w", err)
		}
		if s.cfg.ObjectStore != nil {
			if err := s.cfg.ObjectStore.Put(ctx, s.entryRef(entry), newRaw); err != nil {
				restoreErr := s.writeRawLocked(hash, raw)
				s.mu.Unlock()
				report.Failed++
				return report, errors.Join(fmt.Errorf("media: rekey object mirror: %w", err), restoreErr)
			}
		}
		report.Migrated++
		if origClsErr == nil && origCls.encrypted && origCls.keyID != s.crypto.activeKeyID() {
			report.OldKeyObjects--
		}
		if cls.kind == "legacy" {
			report.LegacyMigrated++
		}
		if cls.kind == "plaintext" {
			report.PlaintextMigrated++
		}
		s.mu.Unlock()
		if s.afterRekeyObject != nil {
			s.afterRekeyObject()
		}
	}
	return report, nil
}

func (s *ObjectStore) objectRawPrefix(ctx context.Context, hash string, info ObjectInfo) ([]byte, error) {
	if _, err := canonicalHash(hash); err != nil {
		return nil, err
	}
	headerLen := 0
	if raw, ok := info.Metadata["remilia-header-length"]; ok {
		if n, err := parsePositiveInt(raw); err == nil && n <= maxRecordHeaderBytes {
			headerLen = n
		}
	}
	if headerLen == 0 {
		prefix, err := s.backend.getKeyRange(ctx, recordKeyForHash(hash), 0, objectRecordHeaderSize-1)
		if err != nil {
			return nil, err
		}
		if len(prefix.Data) != objectRecordHeaderSize || string(prefix.Data[:4]) != objectRecordMagic {
			return nil, fmt.Errorf("%w: invalid record envelope", ErrCorrupt)
		}
		headerLen = int(binary.BigEndian.Uint32(prefix.Data[4:8]))
		if headerLen <= 0 || headerLen > maxRecordHeaderBytes {
			return nil, fmt.Errorf("%w: invalid record header length", ErrCorrupt)
		}
	}
	rawStart := int64(objectRecordHeaderSize + headerLen)
	if info.Size < rawStart {
		return nil, fmt.Errorf("%w: invalid record header length", ErrCorrupt)
	}
	rawLen := info.Size - rawStart
	if rawLen <= 0 {
		return []byte{}, nil
	}
	want := min(rawLen, int64(len(encryptMagicV2)+2+maxMediaKeyIDLen))
	obj, err := s.backend.getKeyRange(ctx, recordKeyForHash(hash), rawStart, rawStart+want-1)
	if err != nil {
		if errors.Is(err, ErrBackendProtocol) || errors.Is(err, ErrTooLarge) {
			return nil, fmt.Errorf("%w: truncated or unreadable record body", ErrCorrupt)
		}
		return nil, err
	}
	return obj.Data, nil
}

func parsePositiveInt(raw string) (int, error) {
	n := 0
	if raw == "" {
		return 0, errors.New("empty")
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < '0' || c > '9' {
			return 0, errors.New("not a number")
		}
		n = n*10 + int(c-'0')
		if n > maxRecordHeaderBytes {
			return 0, errors.New("too large")
		}
	}
	if n <= 0 {
		return 0, errors.New("not positive")
	}
	return n, nil
}

func classifyRawPrefix(prefix []byte, totalLen int64) (rawEncryptionClass, error) {
	if totalLen <= 0 || len(prefix) == 0 {
		return rawEncryptionClass{kind: "plaintext"}, nil
	}
	if len(prefix) < len(encryptMagicV2) {
		return rawEncryptionClass{kind: "plaintext"}, nil
	}
	switch string(prefix[:len(encryptMagic)]) {
	case string(encryptMagic):
		return rawEncryptionClass{kind: "legacy", keyID: LegacyKeyID, encrypted: true}, nil
	case string(encryptMagicV2):
		if len(prefix) < len(encryptMagicV2)+2 {
			return rawEncryptionClass{}, fmt.Errorf("%w: encrypted object is truncated", ErrCorrupt)
		}
		keyIDLen := int(binary.BigEndian.Uint16(prefix[len(encryptMagicV2) : len(encryptMagicV2)+2]))
		if keyIDLen <= 0 || keyIDLen > maxMediaKeyIDLen {
			return rawEncryptionClass{}, fmt.Errorf("%w: encrypted object has invalid key id header", ErrCorrupt)
		}
		if len(prefix) < len(encryptMagicV2)+2+keyIDLen {
			return rawEncryptionClass{}, fmt.Errorf("%w: encrypted object is truncated", ErrCorrupt)
		}
		keyID := string(prefix[len(encryptMagicV2)+2 : len(encryptMagicV2)+2+keyIDLen])
		if err := ValidateKeyID(keyID); err != nil {
			return rawEncryptionClass{}, fmt.Errorf("%w: encrypted object has invalid key id header", ErrCorrupt)
		}
		return rawEncryptionClass{kind: "keyed", keyID: keyID, encrypted: true}, nil
	default:
		return rawEncryptionClass{kind: "plaintext"}, nil
	}
}

// KeyReport 返回共享对象存储内容对象的 key 分布。
func (s *ObjectStore) KeyReport(ctx context.Context) (KeyReport, error) {
	if err := s.checkOpen(ctx); err != nil {
		return KeyReport{}, err
	}
	items, err := s.backend.listKeys(ctx, "records/")
	if err != nil {
		return KeyReport{}, s.fail(err)
	}
	type item struct {
		key string
	}
	list := make([]item, 0, len(items))
	for _, info := range items {
		if hash := hashFromRecordKey(info.Key); hash != "" {
			list = append(list, item{key: info.Key})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].key < list[j].key })
	report := KeyReport{
		Backend:     "object",
		ActiveKeyID: s.crypto.activeKeyID(),
		KeyIDs:      s.crypto.keyIDs(),
	}
	for _, entry := range list {
		if err := ctx.Err(); err != nil {
			return report, objectContextError(err)
		}
		hash := hashFromRecordKey(entry.key)
		info, err := s.backend.headKey(ctx, entry.key)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return report, s.fail(err)
		}
		prefix, err := s.objectRawPrefix(ctx, hash, info)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			report.Errors++
			continue
		}
		cls, err := classifyRawPrefix(prefix, info.Size)
		if err != nil {
			report.Errors++
			continue
		}
		report.observe(s.crypto, cls)
	}
	return report, nil
}

// Rekey 把共享对象存储缓存对象迁移到 active key（#583）。
func (s *ObjectStore) Rekey(ctx context.Context, opts RekeyOptions) (RekeyReport, error) {
	if err := s.checkOpen(ctx); err != nil {
		return RekeyReport{}, err
	}
	if !s.crypto.enabled() {
		return RekeyReport{}, fmt.Errorf("%w: media rekey requires media.encrypt_key or media.encryption", ErrNoKey)
	}
	initial, err := s.KeyReport(ctx)
	if err != nil {
		return RekeyReport{}, err
	}
	report := RekeyReport{
		Backend:       "object",
		ActiveKeyID:   s.crypto.activeKeyID(),
		DryRun:        opts.DryRun,
		OldKeyObjects: initial.OldKeyObjects,
	}
	items, err := s.backend.listKeys(ctx, "records/")
	if err != nil {
		return report, s.fail(err)
	}
	hashes := make([]string, 0, len(items))
	for _, item := range items {
		if hash := hashFromRecordKey(item.Key); hash != "" {
			hashes = append(hashes, hash)
		}
	}
	sort.Strings(hashes)
	limit := int64(s.cfg.MaxBytes) + maxRecordHeaderBytes + 512
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return report, objectContextError(err)
		}
		if err := s.rekeyObject(ctx, hash, limit, opts, &report); err != nil {
			report.Failed++
			return report, err
		}
		if s.afterRekeyObject != nil {
			s.afterRekeyObject()
		}
	}
	return report, nil
}

func (s *ObjectStore) rekeyObject(ctx context.Context, hash string, limit int64, opts RekeyOptions, report *RekeyReport) error {
	if _, err := canonicalHash(hash); err != nil {
		return err
	}
	for range 3 {
		if err := ctx.Err(); err != nil {
			return objectContextError(err)
		}
		obj, err := s.backend.getKey(ctx, recordKeyForHash(hash), limit)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return s.fail(err)
		}
		entry, raw, err := decodeObjectRecord(obj.Data)
		if err != nil {
			return err
		}
		if entry.Hash != hash {
			return fmt.Errorf("%w: record hash mismatch", ErrCorrupt)
		}
		origCls, origClsErr := s.crypto.classifyRaw(raw)
		plain, cls, err := s.crypto.decodeAndVerify(raw, hash)
		if err != nil {
			if errors.Is(err, errHashMismatch) {
				return fmt.Errorf("%w: rekey content hash mismatch for %s", ErrCorrupt, hash)
			}
			return err
		}
		if cls.encrypted && cls.keyID == s.crypto.activeKeyID() {
			report.Scanned++
			report.AlreadyActive++
			return nil
		}
		if opts.DryRun {
			report.Scanned++
			report.Migrated++
			if cls.kind == "legacy" {
				report.LegacyMigrated++
			}
			if cls.kind == "plaintext" {
				report.PlaintextMigrated++
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return objectContextError(err)
		}
		newRaw, err := s.crypto.encrypt(plain)
		if err != nil {
			return err
		}
		body, metadata, err := encodeObjectRecord(entry, newRaw)
		if err != nil {
			return err
		}
		if err := s.backend.putKeyIfMatch(ctx, recordKeyForHash(hash), body, metadata, obj.Info.ETag); err != nil {
			if errors.Is(err, ErrPreconditionFailed) {
				continue
			}
			return s.fail(err)
		}
		report.Scanned++
		report.Migrated++
		if origClsErr == nil && origCls.encrypted && origCls.keyID != s.crypto.activeKeyID() {
			report.OldKeyObjects--
		}
		if cls.kind == "legacy" {
			report.LegacyMigrated++
		}
		if cls.kind == "plaintext" {
			report.PlaintextMigrated++
		}
		return nil
	}
	return fmt.Errorf("%w: concurrent update while rekeying %s", ErrPreconditionFailed, hash)
}
