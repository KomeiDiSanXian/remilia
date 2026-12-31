// Package dlqfile 实现 JSONL 死信文件的有界保留、原子轮转/压缩与流式统计。
//
// 语义：
//   - 追加前先修复无换行结尾的撕裂尾行，避免后续记录与半帧拼接；
//   - 超过 max_bytes/max_records/max_age 时在同一目录写临时文件、fsync 后
//     原子 rename 替换，失败时保留原文件；
//   - 可选 ArchiveDir 把被移除的完整记录写入归档文件，并按 MaxArchives
//     只保留最新归档；
//   - 读取/压缩全程流式处理，不把整份文件读入内存。
package dlqfile

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	DefaultMaxBytes     int64 = 256 << 20
	DefaultMaxRecords         = 100000
	DefaultMaxAge             = 30 * 24 * time.Hour
	DefaultMaxArchives        = 3
	DefaultMaxListLimit       = 10000
)

var (
	// ErrRecordTooLarge 表示单条记录本身超过 max_bytes，拒绝写入/裁剪以
	// 避免静默丢失或无限增长。
	ErrRecordTooLarge = errors.New("dlq: record exceeds max_bytes retention limit")
	// ErrListLimitExceeded 表示列表读取超过显式/默认记录上限。
	ErrListLimitExceeded = errors.New("dlq: list record limit exceeded")
)

// TimeFunc 从一行 JSONL 记录中提取时间；提取失败表示畸形记录。
type TimeFunc func(line []byte) (time.Time, error)

// Policy 是 DLQ 文件的保留/轮转策略。
//
// 零值经 Normalize 后使用有界默认值。Disabled=true 表示显式关闭全部保留限制；
// 单个维度的负值在 Normalize 后表示关闭该维度。
type Policy struct {
	Disabled    bool          `json:"disabled,omitempty"`
	MaxBytes    int64         `json:"max_bytes"`
	MaxRecords  int           `json:"max_records"`
	MaxAge      time.Duration `json:"max_age"`
	ArchiveDir  string        `json:"archive_dir,omitempty"`
	MaxArchives int           `json:"max_archives,omitempty"`
}

// DefaultPolicy 返回有界默认策略（256 MiB / 100000 条 / 30 天）。
func DefaultPolicy() Policy {
	return Policy{
		MaxBytes:    DefaultMaxBytes,
		MaxRecords:  DefaultMaxRecords,
		MaxAge:      DefaultMaxAge,
		MaxArchives: DefaultMaxArchives,
	}
}

// DisabledPolicy 返回显式关闭保留限制的策略。
func DisabledPolicy() Policy {
	return Policy{Disabled: true}
}

// Normalize 补齐默认值并把负值维度转换为无限制（0）。
func (p Policy) Normalize() Policy {
	if p.Disabled {
		return Policy{Disabled: true}
	}
	if p.MaxBytes == 0 {
		p.MaxBytes = DefaultMaxBytes
	} else if p.MaxBytes < 0 {
		p.MaxBytes = 0
	}
	if p.MaxRecords == 0 {
		p.MaxRecords = DefaultMaxRecords
	} else if p.MaxRecords < 0 {
		p.MaxRecords = 0
	}
	if p.MaxAge == 0 {
		p.MaxAge = DefaultMaxAge
	} else if p.MaxAge < 0 {
		p.MaxAge = 0
	}
	if strings.TrimSpace(p.ArchiveDir) == "" {
		p.ArchiveDir = ""
	} else if p.MaxArchives <= 0 {
		p.MaxArchives = DefaultMaxArchives
	}
	return p
}

// Enabled 报告策略是否至少启用一个限制维度。
func (p Policy) Enabled() bool {
	p = p.Normalize()
	if p.Disabled {
		return false
	}
	return p.MaxBytes > 0 || p.MaxRecords > 0 || p.MaxAge > 0
}

// Stats 是一份 DLQ JSONL 文件的流式统计。
type Stats struct {
	Oldest      time.Time `json:"oldest,omitzero"`
	Newest      time.Time `json:"newest,omitzero"`
	Path        string    `json:"path"`
	Bytes       int64     `json:"bytes"`
	Records     int       `json:"records"`
	Malformed   int       `json:"malformed"`
	completeEnd int64
	Exists      bool `json:"exists"`
	TornTail    bool `json:"torn_tail"`
}

// ScanFile 流式扫描 JSONL 文件，不把整份文件载入内存。
func ScanFile(path string, lineTime TimeFunc) (Stats, error) {
	stats := Stats{Path: path}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return stats, nil
		}
		return stats, fmt.Errorf("dlq: stat %s: %w", path, err)
	}
	if info.IsDir() {
		return stats, fmt.Errorf("dlq: open: %s is a directory", path)
	}
	stats.Exists = true
	stats.Bytes = info.Size()
	f, err := os.Open(path)
	if err != nil {
		return stats, fmt.Errorf("dlq: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 64<<10)
	var consumed int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			if errors.Is(readErr, io.EOF) && !bytes.HasSuffix(line, []byte("\n")) {
				stats.TornTail = true
				break
			}
			consumed += int64(len(line))
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				stats.Records++
				if lineTime != nil {
					if ts, tErr := lineTime(trimmed); tErr != nil {
						stats.Malformed++
					} else if !ts.IsZero() {
						if stats.Oldest.IsZero() || ts.Before(stats.Oldest) {
							stats.Oldest = ts
						}
						if stats.Newest.IsZero() || ts.After(stats.Newest) {
							stats.Newest = ts
						}
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return stats, fmt.Errorf("dlq: read %s: %w", path, readErr)
		}
	}
	stats.completeEnd = consumed
	return stats, nil
}

// AppendLine 追加一行并 fsync（不执行保留策略；调用方通常使用 Writer）。
func AppendLine(path string, line []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("dlq: mkdir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("dlq: open: %w", err)
	}
	payload := make([]byte, 0, len(line)+1)
	payload = append(payload, line...)
	payload = append(payload, '\n')
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		return fmt.Errorf("dlq: write: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("dlq: fsync: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("dlq: close: %w", err)
	}
	return nil
}

// Writer 串行化同一文件的有界追加、撕裂尾修复与压缩轮转。
type Writer struct {
	mu          sync.Mutex
	path        string
	policy      Policy
	now         func() time.Time
	lineTime    TimeFunc
	initialized bool
	records     int
	bytes       int64
	oldest      time.Time
	newest      time.Time
	tornTail    bool
}

// NewWriter 创建有界 DLQ 写入器；policy 零值使用有界默认策略。
func NewWriter(path string, policy Policy, now func() time.Time, lineTime TimeFunc) *Writer {
	if now == nil {
		now = time.Now
	}
	return &Writer{
		path:     path,
		policy:   policy.Normalize(),
		now:      now,
		lineTime: lineTime,
	}
}

// Path 返回写入文件路径。
func (w *Writer) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}

func (w *Writer) clock() time.Time {
	if w.now == nil {
		return time.Now()
	}
	return w.now()
}

func (w *Writer) ensureInitLocked() error {
	if w.initialized {
		return nil
	}
	if info, err := os.Stat(w.path); err == nil && info.IsDir() {
		return fmt.Errorf("dlq: open: %s is a directory", w.path)
	}
	stats, err := ScanFile(w.path, w.lineTime)
	if err != nil {
		return err
	}
	if stats.TornTail {
		// 撕裂尾是无换行结尾的半帧，追加前截断到最后完整记录边界；不让后续
		// 记录与半帧拼接成畸形行。
		if err := truncateAt(w.path, stats.completeEnd); err != nil {
			return err
		}
		stats, err = ScanFile(w.path, w.lineTime)
		if err != nil {
			return err
		}
	}
	w.records = stats.Records
	w.bytes = stats.Bytes
	w.oldest = stats.Oldest
	w.newest = stats.Newest
	w.tornTail = stats.TornTail
	w.initialized = true
	return nil
}

func truncateAt(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("dlq: open for torn-tail repair: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Truncate(size); err != nil {
		return fmt.Errorf("dlq: truncate torn tail: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("dlq: fsync torn-tail repair: %w", err)
	}
	return nil
}

func (w *Writer) refreshLocked(stats Stats) {
	w.records = stats.Records
	w.bytes = stats.Bytes
	w.oldest = stats.Oldest
	w.newest = stats.Newest
	w.tornTail = stats.TornTail
	w.initialized = true
}

func (w *Writer) needsCompactLocked(p Policy) bool {
	if p.Disabled {
		return false
	}
	if p.MaxBytes > 0 && w.bytes > p.MaxBytes {
		return true
	}
	if p.MaxRecords > 0 && w.records > p.MaxRecords {
		return true
	}
	if p.MaxAge > 0 && !w.oldest.IsZero() && w.clock().Sub(w.oldest) > p.MaxAge {
		return true
	}
	return false
}

// Append 追加一条记录（不含换行）并执行保留策略。
func (w *Writer) Append(line []byte) error {
	if w == nil || w.path == "" {
		return errors.New("dlq: writer path is required")
	}
	line = bytes.TrimRight(line, "\r\n")
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureInitLocked(); err != nil {
		return err
	}
	p := w.policy.Normalize()
	if !p.Disabled && p.MaxBytes > 0 && int64(len(line)+1) > p.MaxBytes {
		return fmt.Errorf("%w: %d bytes > max_bytes %d", ErrRecordTooLarge, len(line)+1, p.MaxBytes)
	}
	if err := AppendLine(w.path, line); err != nil {
		return err
	}
	w.bytes += int64(len(line) + 1)
	w.records++
	if w.lineTime != nil {
		if ts, err := w.lineTime(line); err == nil && !ts.IsZero() {
			if w.oldest.IsZero() || ts.Before(w.oldest) {
				w.oldest = ts
			}
			if w.newest.IsZero() || ts.After(w.newest) {
				w.newest = ts
			}
		}
	}
	if !w.needsCompactLocked(p) {
		return nil
	}
	stats, err := CompactFile(w.path, p, w.now, w.lineTime)
	if err != nil {
		return err
	}
	w.refreshLocked(stats)
	return nil
}

// Stats 流式返回当前文件统计。
func (w *Writer) Stats() (Stats, error) {
	if w == nil || w.path == "" {
		return Stats{}, errors.New("dlq: writer path is required")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureInitLocked(); err != nil {
		return Stats{}, err
	}
	return ScanFile(w.path, w.lineTime)
}

// Prune 按策略原子裁剪文件，并用裁剪结果刷新写入器缓存统计。
func (w *Writer) Prune(policy Policy) (Stats, error) {
	if w == nil || w.path == "" {
		return Stats{}, errors.New("dlq: writer path is required")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if policy == (Policy{}) {
		policy = w.policy
	}
	stats, err := CompactFile(w.path, policy, w.clock, w.lineTime)
	if err != nil {
		return Stats{}, err
	}
	w.refreshLocked(stats)
	return stats, nil
}

// PruneFile 按策略原子压缩/轮转 JSONL 文件并返回压缩后的统计。
func PruneFile(path string, policy Policy, now func() time.Time, lineTime TimeFunc) (Stats, error) {
	if strings.TrimSpace(path) == "" {
		return Stats{}, errors.New("dlq: path is required")
	}
	return CompactFile(path, policy, now, lineTime)
}

// CompactFile 执行有界裁剪（max_bytes/max_records/max_age）与可选归档。
func CompactFile(path string, policy Policy, now func() time.Time, lineTime TimeFunc) (Stats, error) {
	stats, err := ScanFile(path, lineTime)
	if err != nil {
		return Stats{}, err
	}
	p := policy.Normalize()
	if !stats.Exists {
		// 文件不存在：若存在撕裂尾概念不适用，直接返回空统计。
		return stats, nil
	}
	if now == nil {
		now = time.Now
	}
	// 即使保留限制全部关闭，也修复撕裂尾（半帧不构成可读记录）。
	if p.Disabled {
		if stats.TornTail {
			if err := truncateAt(path, stats.completeEnd); err != nil {
				return Stats{}, err
			}
			return ScanFile(path, lineTime)
		}
		return stats, nil
	}
	skipCount := 0
	if p.MaxRecords > 0 && stats.Records > p.MaxRecords {
		skipCount = stats.Records - p.MaxRecords
	}
	var cutoff time.Time
	if p.MaxAge > 0 {
		cutoff = now().Add(-p.MaxAge)
	}
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	temp, err := os.CreateTemp(dir, "."+base+"-rotate-*.tmp")
	if err != nil {
		return Stats{}, fmt.Errorf("dlq: create rotation temp: %w", err)
	}
	tempPath := temp.Name()
	cleanupPaths := []string{tempPath}
	cleanup := func() {
		for _, candidate := range cleanupPaths {
			if candidate != "" {
				_ = os.Remove(candidate)
			}
		}
	}
	closed := false
	closeTemp := func() error {
		if closed {
			return nil
		}
		closed = true
		if err := temp.Chmod(0o600); err != nil {
			_ = temp.Close()
			return fmt.Errorf("dlq: chmod rotation temp: %w", err)
		}
		if err := temp.Sync(); err != nil {
			_ = temp.Close()
			return fmt.Errorf("dlq: fsync rotation temp: %w", err)
		}
		if err := temp.Close(); err != nil {
			return fmt.Errorf("dlq: close rotation temp: %w", err)
		}
		return nil
	}

	var archive *archiveWriter
	defer func() {
		if archive != nil {
			archive.abort()
		}
	}()
	archiveLine := func(raw []byte) error {
		if strings.TrimSpace(p.ArchiveDir) == "" {
			return nil
		}
		if archive == nil {
			a, err := newArchiveWriter(p.ArchiveDir, base, now(), p.MaxArchives)
			if err != nil {
				return err
			}
			archive = a
		}
		return archive.writeLine(raw)
	}

	src, err := os.Open(path)
	if err != nil {
		_ = temp.Close()
		cleanup()
		return Stats{}, fmt.Errorf("dlq: open for compaction: %w", err)
	}
	reader := bufio.NewReaderSize(src, 64<<10)
	var keptBytes int64
	recordIndex := 0
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 && bytes.HasSuffix(line, []byte("\n")) {
			raw := append([]byte(nil), line...)
			trimmed := bytes.TrimSpace(raw)
			drop := false
			if len(trimmed) == 0 {
				drop = true
			} else {
				recordIndex++
				if recordIndex <= skipCount {
					drop = true
				} else if !cutoff.IsZero() && lineTime != nil {
					if ts, tErr := lineTime(trimmed); tErr == nil && !ts.IsZero() && ts.Before(cutoff) {
						drop = true
					}
				}
			}
			if drop {
				if len(trimmed) > 0 {
					if err := archiveLine(raw); err != nil {
						_ = src.Close()
						_ = temp.Close()
						cleanup()
						return Stats{}, err
					}
				}
			} else {
				if _, err := temp.Write(raw); err != nil {
					_ = src.Close()
					_ = temp.Close()
					cleanup()
					return Stats{}, fmt.Errorf("dlq: write rotation temp: %w", err)
				}
				keptBytes += int64(len(raw))
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			_ = src.Close()
			_ = temp.Close()
			cleanup()
			return Stats{}, fmt.Errorf("dlq: read for compaction: %w", readErr)
		}
	}
	if err := src.Close(); err != nil {
		_ = temp.Close()
		cleanup()
		return Stats{}, fmt.Errorf("dlq: close source: %w", err)
	}
	if err := closeTemp(); err != nil {
		cleanup()
		return Stats{}, err
	}

	finalTemp := tempPath
	if p.MaxBytes > 0 && keptBytes > p.MaxBytes {
		trimmedPath, err := trimToMaxBytes(path, tempPath, keptBytes-p.MaxBytes, dir, base, p.MaxBytes, archiveLine)
		if err != nil {
			cleanup()
			return Stats{}, err
		}
		cleanupPaths = append(cleanupPaths, trimmedPath)
		finalTemp = trimmedPath
	}

	// 归档在替换活跃文件前完成，避免“已丢弃但未归档”的窗口。
	if archive != nil {
		if err := archive.finish(); err != nil {
			cleanup()
			return Stats{}, err
		}
		archive = nil
	}
	if err := os.Rename(finalTemp, path); err != nil {
		cleanup()
		return Stats{}, fmt.Errorf("dlq: replace rotated file: %w", err)
	}
	for _, candidate := range cleanupPaths {
		if candidate != "" && candidate != finalTemp {
			_ = os.Remove(candidate)
		}
	}
	cleanupPaths = nil
	return ScanFile(path, lineTime)
}

// trimToMaxBytes 从已写完的临时文件头部移除最旧的整行，直到满足字节上限。
// 返回新的临时文件路径（原临时文件保留给 cleanup 调用方清理）。
func trimToMaxBytes(originalPath, tempPath string, cut int64, dir, base string, maxBytes int64, archiveLine func([]byte) error) (string, error) {
	in, err := os.Open(tempPath)
	if err != nil {
		return "", fmt.Errorf("dlq: open rotation temp for trim: %w", err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.CreateTemp(dir, "."+base+"-trim-*.tmp")
	if err != nil {
		return "", fmt.Errorf("dlq: create trim temp: %w", err)
	}
	outPath := out.Name()
	cleanupOut := func() {
		_ = out.Close()
		_ = os.Remove(outPath)
	}
	reader := bufio.NewReaderSize(in, 64<<10)
	removed := int64(0)
	keptLines := 0
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 && bytes.HasSuffix(line, []byte("\n")) {
			if removed < cut {
				removed += int64(len(line))
				if err := archiveLine(append([]byte(nil), line...)); err != nil {
					cleanupOut()
					return "", err
				}
			} else {
				if maxBytes > 0 && int64(len(line)) > maxBytes {
					cleanupOut()
					return "", fmt.Errorf("%w: %d bytes > max_bytes %d", ErrRecordTooLarge, len(line), maxBytes)
				}
				if _, err := out.Write(line); err != nil {
					cleanupOut()
					return "", fmt.Errorf("dlq: write trim temp: %w", err)
				}
				keptLines++
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			cleanupOut()
			return "", fmt.Errorf("dlq: read rotation temp for trim: %w", readErr)
		}
	}
	if keptLines == 0 && cut > 0 {
		cleanupOut()
		return "", fmt.Errorf("%w: newest record exceeds max_bytes %d", ErrRecordTooLarge, maxBytes)
	}
	if err := out.Chmod(0o600); err != nil {
		cleanupOut()
		return "", fmt.Errorf("dlq: chmod trim temp: %w", err)
	}
	if err := out.Sync(); err != nil {
		cleanupOut()
		return "", fmt.Errorf("dlq: fsync trim temp: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(outPath)
		return "", fmt.Errorf("dlq: close trim temp: %w", err)
	}
	return outPath, nil
}

type archiveWriter struct {
	dir      string
	base     string
	file     *os.File
	tempPath string
	max      int
	now      time.Time
	sequence int
}

func newArchiveWriter(dir, base string, now time.Time, maxArchives int) (*archiveWriter, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("dlq: archive mkdir: %w", err)
	}
	f, err := os.CreateTemp(dir, "."+base+"-archive-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("dlq: archive temp: %w", err)
	}
	return &archiveWriter{
		dir: dir, base: base, file: f, tempPath: f.Name(),
		max: maxArchives, now: now.UTC(),
	}, nil
}

func (a *archiveWriter) writeLine(raw []byte) error {
	if _, err := a.file.Write(raw); err != nil {
		return fmt.Errorf("dlq: archive write: %w", err)
	}
	return nil
}

func (a *archiveWriter) finalPath() string {
	stamp := a.now.Format("20060102T150405.000000000Z")
	for {
		name := fmt.Sprintf("%s.%s.%d.jsonl", a.base, stamp, a.sequence)
		candidate := filepath.Join(a.dir, name)
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
		a.sequence++
	}
}

func (a *archiveWriter) finish() error {
	if err := a.file.Chmod(0o600); err != nil {
		_ = a.file.Close()
		_ = os.Remove(a.tempPath)
		return fmt.Errorf("dlq: archive chmod: %w", err)
	}
	if err := a.file.Sync(); err != nil {
		_ = a.file.Close()
		_ = os.Remove(a.tempPath)
		return fmt.Errorf("dlq: archive fsync: %w", err)
	}
	if err := a.file.Close(); err != nil {
		_ = os.Remove(a.tempPath)
		return fmt.Errorf("dlq: archive close: %w", err)
	}
	final := a.finalPath()
	if err := os.Rename(a.tempPath, final); err != nil {
		_ = os.Remove(a.tempPath)
		return fmt.Errorf("dlq: archive rename: %w", err)
	}
	if a.max <= 0 {
		a.max = DefaultMaxArchives
	}
	if err := pruneArchives(a.dir, a.base, a.max); err != nil {
		return err
	}
	return nil
}

func (a *archiveWriter) abort() {
	if a == nil || a.file == nil {
		return
	}
	_ = a.file.Close()
	_ = os.Remove(a.tempPath)
}

func pruneArchives(dir, base string, maxArchives int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("dlq: list archives: %w", err)
	}
	prefix := base + "."
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".jsonl") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if maxArchives <= 0 {
		maxArchives = DefaultMaxArchives
	}
	for len(names) > maxArchives {
		if err := os.Remove(filepath.Join(dir, names[0])); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("dlq: prune archive %s: %w", names[0], err)
		}
		names = names[1:]
	}
	return nil
}
