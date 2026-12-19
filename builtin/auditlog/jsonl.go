package auditlog

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// jsonlStore 是兼容旧版 audit.jsonl 的 JSONL 后端。
//
// 单文件顺序追加；查询扫描整个文件（保留窗口由 retention 清理控制）。
// 旧文件没有 action/content 字段时按 [legacyRecord] 补全，保证升级后仍可查询。
type jsonlStore struct {
	path string

	mu     sync.Mutex
	file   *os.File
	closed bool

	// 测试钩子：nil 时使用真实文件系统操作（生产语义不变）。
	openFile func(name string, flag int, perm os.FileMode) (*os.File, error)
	rename   func(oldPath, newPath string) error
	remove   func(name string) error
}

var errJSONLStoreClosed = errors.New("auditlog: jsonl store is closed")

func (s *jsonlStore) openFileDo(name string, flag int, perm os.FileMode) (*os.File, error) {
	if s.openFile != nil {
		return s.openFile(name, flag, perm)
	}
	return os.OpenFile(name, flag, perm)
}

func (s *jsonlStore) renameDo(oldPath, newPath string) error {
	if s.rename != nil {
		return s.rename(oldPath, newPath)
	}
	return os.Rename(oldPath, newPath)
}

func (s *jsonlStore) removeDo(name string) error {
	if s.remove != nil {
		return s.remove(name)
	}
	return os.Remove(name)
}

// newJSONLStore 打开/创建 JSONL 审计文件。
func newJSONLStore(path string) (*jsonlStore, error) {
	if path == "" {
		return nil, errors.New("auditlog: jsonl path is required")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("auditlog: mkdir: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("auditlog: open: %w", err)
	}
	return &jsonlStore{path: path, file: f}, nil
}

// Append 实现 auditStore。
func (s *jsonlStore) Append(ctx context.Context, rec Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rec = redactRecord(rec)
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errJSONLStoreClosed
	}
	if s.file == nil {
		// Cleanup 在关闭旧句柄后若重新打开失败会留下 nil；Append 不能静默成功，
		// 先尝试恢复句柄，仍失败则返回明确错误供调用方告警。
		if err := s.reopenLocked(); err != nil {
			return err
		}
	}
	if err := writeFull(s.file, raw); err != nil {
		return err
	}
	return nil
}

func writeFull(w io.Writer, raw []byte) error {
	for len(raw) > 0 {
		n, err := w.Write(raw)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		raw = raw[n:]
	}
	return nil
}

// Search 实现 auditStore：从头扫描，保留最后 f.Limit 条匹配（时间升序）。
func (s *jsonlStore) Search(ctx context.Context, f Filter) ([]Record, error) {
	if f.Limit <= 0 {
		f.Limit = defaultQueryLimit
	}
	// 扫描期间持锁：既避免与清理重写文件并发，也保证读到一致的快照。
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	matches := make([]Record, 0, f.Limit)
	err := s.scanLocked(ctx, func(rec Record) bool {
		if !matchRecord(rec, f) {
			return true
		}
		if len(matches) == f.Limit {
			matches = matches[1:]
		}
		matches = append(matches, rec)
		return true
	})
	if err != nil {
		return nil, err
	}
	return matches, nil
}

// Recent 实现 auditStore：从文件末尾反向读取最新 n 条（时间升序）。
func (s *jsonlStore) Recent(ctx context.Context, n int) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if n <= 0 {
		n = defaultQueryLimit
	}
	if n > maxQueryLimit {
		n = maxQueryLimit
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	lines, err := tailLines(s.path, n)
	if err != nil {
		return nil, err
	}
	recs := make([]Record, 0, len(lines))
	for _, line := range lines {
		rec, err := decodeRecord([]byte(line))
		if err != nil {
			continue
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

// Stats 实现 auditStore。
func (s *jsonlStore) Stats(ctx context.Context, since time.Time) (Stats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	users := make(map[string]int)
	actions := make(map[string]int)
	chats := make(map[string]int)
	out := Stats{}
	err := s.scanLocked(ctx, func(rec Record) bool {
		if !matchTime(rec.Time, since, time.Time{}) {
			return true
		}
		out.Total++
		users[rec.UserID]++
		actions[rec.Action]++
		chats[rec.ChatID]++
		return true
	})
	if err != nil {
		return Stats{}, err
	}
	out.Users = topCounts(users)
	out.Actions = topCounts(actions)
	out.Chats = topCounts(chats)
	return out, nil
}

// Cleanup 实现 auditStore：把 cutoff 之后的记录重写到临时文件再替换。
//
// JSONL 是单文件，无法按键删除；重写期间持锁，避免与管理操作并发写丢记录。
// 无法解析的行原样保留，清理不能以“看不懂”为由删除数据。
//
// 替换前旧追加句柄保持打开：tmp 创建/写入/关闭等任何失败都不会让存储失去可写
// 句柄。Windows 不允许替换仍被打开的文件，因此仅在 rename 前短暂关闭旧句柄，
// 并在 rename 失败或替换后重新打开；任何遗留 nil 句柄都会由 Append 明确报错或
// 重试打开，绝不再静默丢弃审计记录（#601）。
func (s *jsonlStore) Cleanup(ctx context.Context, cutoff time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errJSONLStoreClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.file != nil {
		if err := s.file.Sync(); err != nil {
			return 0, err
		}
	}
	in, err := s.openFileDo(s.path, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// 文件被外部删除：关闭旧句柄并重新创建，保持可写且路径可见。
			if s.file != nil {
				_ = s.file.Close()
				s.file = nil
			}
			if reopenErr := s.reopenLocked(); reopenErr != nil {
				return 0, reopenErr
			}
			return 0, nil
		}
		return 0, err
	}

	tmp := s.path + ".tmp"
	out, err := s.openFileDo(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		_ = in.Close()
		return 0, fmt.Errorf("auditlog: cleanup: %w", err)
	}
	removed := 0
	writeErr := func() error {
		reader := bufio.NewReaderSize(in, 64*1024)
		for {
			line, readErr := reader.ReadBytes('\n')
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				rec, decErr := decodeRecord(trimmed)
				if decErr != nil || !rec.Time.Before(cutoff) {
					if err := writeFull(out, line); err != nil {
						return err
					}
					if len(line) == 0 || line[len(line)-1] != '\n' {
						if err := writeFull(out, []byte{'\n'}); err != nil {
							return err
						}
					}
				} else {
					removed++
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					return nil
				}
				return readErr
			}
		}
	}()
	// Windows 不允许替换仍被打开的文件：先关闭输入/输出；旧追加句柄此时仍保持
	// 打开，只有 rename 前才关闭，避免前置失败丢失可写句柄。
	inErr := in.Close()
	closeErr := out.Close()
	if writeErr != nil || inErr != nil || closeErr != nil {
		_ = s.removeDo(tmp)
		if writeErr != nil {
			return 0, writeErr
		}
		if inErr != nil {
			return 0, inErr
		}
		return 0, closeErr
	}
	if s.file != nil {
		if err := s.file.Close(); err != nil {
			_ = s.removeDo(tmp)
			s.file = nil
			// Close 失败后句柄状态不确定；尽力恢复，调用方会收到错误。
			reopenErr := s.reopenLocked()
			if reopenErr != nil {
				return 0, errors.Join(err, reopenErr)
			}
			return 0, err
		}
		s.file = nil
	}
	if err := s.renameDo(tmp, s.path); err != nil {
		_ = s.removeDo(tmp)
		reopenErr := s.reopenLocked()
		if reopenErr != nil {
			return 0, errors.Join(fmt.Errorf("auditlog: cleanup rename: %w", err), reopenErr)
		}
		return 0, fmt.Errorf("auditlog: cleanup rename: %w", err)
	}
	if err := s.reopenLocked(); err != nil {
		return 0, err
	}
	return removed, nil
}

// Close 实现 io.Closer。
func (s *jsonlStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// syncLocked 把已缓冲的写入落盘，供随后按路径读取；调用方必须持有锁。
func (s *jsonlStore) syncLocked() {
	if s.file != nil {
		_ = s.file.Sync()
	}
}

func (s *jsonlStore) reopenLocked() error {
	if s.closed {
		return errJSONLStoreClosed
	}
	f, err := s.openFileDo(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("auditlog: reopen: %w", err)
	}
	s.file = f
	return nil
}

// scanLocked 顺序扫描文件并回调；fn 返回 false 时提前结束，损坏行跳过。
// 调用方必须持有锁。
func (s *jsonlStore) scanLocked(ctx context.Context, fn func(Record) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			rec, decErr := decodeRecord(trimmed)
			if decErr == nil && !fn(rec) {
				return nil
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// decodeRecord 解析一行 JSONL；兼容旧版 kind/text/event_id 字段。
func decodeRecord(line []byte) (Record, error) {
	var legacy legacyRecord
	if err := jsonx.Unmarshal(line, &legacy); err != nil {
		return Record{}, err
	}
	return legacy.toRecord(), nil
}

// tailLines 从文件末尾反向读取最后 n 个非空行。
//
// 按 32KiB 块从后往前读，找到 n+1 个换行即停止；内存占用与 n 和单行长度
// 相关，而不是文件大小。首行可能被截断时丢弃半个记录。
func tailLines(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if size == 0 || n <= 0 {
		return nil, nil
	}
	const chunkSize = 32 * 1024
	var buf []byte
	pos := size
	for pos > 0 {
		readSize := min(pos, int64(chunkSize))
		pos -= readSize
		chunk := make([]byte, readSize)
		if _, err := f.ReadAt(chunk, pos); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		buf = append(chunk, buf...)
		if bytes.Count(buf, []byte{'\n'}) > n {
			break
		}
	}
	lines := splitLines(buf)
	if pos > 0 && len(lines) > 0 {
		var prev [1]byte
		if _, err := f.ReadAt(prev[:], pos-1); err == nil && prev[0] != '\n' {
			lines = lines[1:]
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}

// splitLines 按换行切分并丢弃空行。
func splitLines(buf []byte) []string {
	raw := strings.Split(string(buf), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, line)
	}
	return out
}
