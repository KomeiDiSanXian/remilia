package messagelog

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// dayFormat 是日文件名与按日查询的格式；统一使用 UTC，避免本地时区跨日错位。
const dayFormat = "2006-01-02"

// jsonlStore 是兼容旧行为的按日 JSONL 后端。
type jsonlStore struct {
	dir       string
	retention int
	now       func() time.Time

	mu   sync.Mutex
	day  string
	file *os.File
}

// newJSONLStore 创建按日 JSONL 后端；目录不存在时自动创建。
func newJSONLStore(dir string, retention int, now func() time.Time) (*jsonlStore, error) {
	if dir == "" {
		return nil, errors.New("messagelog: jsonl dir is required")
	}
	if retention <= 0 {
		retention = defaultRetentionDays
	}
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("messagelog: mkdir: %w", err)
	}
	return &jsonlStore{dir: dir, retention: retention, now: now}, nil
}

// Append 实现 historyStore。
func (s *jsonlStore) Append(ctx context.Context, rec record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rec.Direction == "" {
		rec.Direction = directionIn
	}
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.rotateLocked(rec.Time); err != nil {
		return err
	}
	if s.file == nil {
		return nil
	}
	_, err = s.file.Write(raw)
	return err
}

func (s *jsonlStore) rotateLocked(now time.Time) error {
	day := now.UTC().Format(dayFormat)
	if s.file != nil && day == s.day {
		return nil
	}
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	f, err := os.OpenFile(filepath.Join(s.dir, day+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("messagelog: open: %w", err)
	}
	s.file = f
	s.day = day
	return nil
}

// Tail 实现 historyStore：从文件末尾反向读取，避免整文件载入内存。
func (s *jsonlStore) Tail(ctx context.Context, n int) ([]record, error) {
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
	if s.file != nil {
		_ = s.file.Sync()
	}
	day := s.now().UTC().Format(dayFormat)
	s.mu.Unlock()
	lines, err := tailLines(filepath.Join(s.dir, day+".jsonl"), n)
	if err != nil {
		return nil, err
	}
	return decodeLines(lines), nil
}

// Query 实现 historyStore：只扫描与时间窗相交的日文件，并从新到旧收集。
func (s *jsonlStore) Query(ctx context.Context, f queryFilter) ([]record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f = f.normalize(s.now(), s.retention)
	files := s.dayFiles(f.Since, f.Until)
	remaining := f.Limit
	var out []record
	for i := len(files) - 1; i >= 0 && remaining > 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		recs, err := scanDayFile(files[i], remaining, func(rec record) bool {
			return matchRecord(rec, f)
		})
		if err != nil {
			return nil, err
		}
		out = append(recs, out...)
		remaining = f.Limit - len(out)
	}
	return out, nil
}

// Stats 实现 historyStore。
func (s *jsonlStore) Stats(ctx context.Context, f statsFilter) (historyStats, error) {
	if err := ctx.Err(); err != nil {
		return historyStats{}, err
	}
	f = f.normalize(s.now(), s.retention)
	chats := make(map[string]int)
	users := make(map[string]int)
	words := make(map[string]int)
	days := make(map[string]int)
	total := 0
	for _, path := range s.dayFiles(f.Since, time.Time{}) {
		if err := ctx.Err(); err != nil {
			return historyStats{}, err
		}
		if err := scanDayFileAll(path, func(rec record) bool {
			if !matchTime(rec.Time, f.Since, time.Time{}) {
				return false
			}
			total++
			days[rec.Time.UTC().Format(dayFormat)]++
			chats[rec.ChatID]++
			users[rec.UserID]++
			if f.Words {
				addWordCounts(words, rec.Text)
			}
			return true
		}); err != nil {
			return historyStats{}, err
		}
	}
	st := historyStats{
		Total: total,
		Days:  dayRows(days),
		Chats: topCounts(chats, f.Top),
		Users: topCounts(users, f.Top),
	}
	if f.Words {
		st.Words = topCounts(words, f.Top)
	}
	return st, nil
}

// Cleanup 实现 historyStore：删除早于 cutoff 当日零点的日文件。
func (s *jsonlStore) Cleanup(ctx context.Context, cutoff time.Time) (int, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, err
	}
	cutoffDay := startOfDay(cutoff)
	removed := 0
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		day, err := time.Parse(dayFormat, strings.TrimSuffix(entry.Name(), ".jsonl"))
		if err != nil || !day.Before(cutoffDay) {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, entry.Name())); err == nil {
			removed++
		}
	}
	return removed, nil
}

// Close 实现 io.Closer。
func (s *jsonlStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// dayFiles 返回时间窗内的日文件，按日期升序。
func (s *jsonlStore) dayFiles(since, until time.Time) []string {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	from := startOfDay(since)
	var to time.Time
	if !until.IsZero() {
		to = startOfDay(until.Add(-time.Nanosecond))
	}
	var out []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		day, err := time.Parse(dayFormat, strings.TrimSuffix(entry.Name(), ".jsonl"))
		if err != nil || day.Before(from) {
			continue
		}
		if !to.IsZero() && day.After(to) {
			continue
		}
		out = append(out, filepath.Join(s.dir, entry.Name()))
	}
	// os.ReadDir 按文件名排序，ISO 日期名与时间升序一致。
	return out
}

// matchRecord 应用全部过滤条件。
func matchRecord(rec record, f queryFilter) bool {
	if f.ChatID != "" && rec.ChatID != f.ChatID {
		return false
	}
	if f.UserID != "" && rec.UserID != f.UserID {
		return false
	}
	if f.EventID != "" && rec.EventID != f.EventID {
		return false
	}
	if f.Keyword != "" && !strings.Contains(strings.ToLower(rec.Text), strings.ToLower(f.Keyword)) {
		return false
	}
	return matchTime(rec.Time, f.Since, f.Until)
}

// scanDayFile 扫描单个日文件，从末尾反向读取并返回最新的至多 max 条匹配记录（时间升序）。
//
// 反向扫描让"最近 N 条"这类查询只读文件尾部，而不是每天的全量数据；
// 关键词无命中时仍需读完窗口内的日文件，这是 JSONL 后端的固有成本。
func scanDayFile(path string, max int, match func(record) bool) ([]record, error) {
	if max <= 0 {
		return nil, nil
	}
	out := make([]record, 0, max)
	err := scanFileLinesReverse(path, func(line []byte) bool {
		var rec record
		if err := jsonx.Unmarshal(bytes.TrimSpace(line), &rec); err != nil {
			return true
		}
		if !match(rec) {
			return true
		}
		out = append(out, rec)
		return len(out) < max
	})
	if err != nil {
		return nil, err
	}
	slices.Reverse(out)
	return out, nil
}

// scanFileLinesReverse 从文件末尾反向逐行回调；fn 返回 false 时提前结束。
//
// 每次读取 64KiB 块，保留块首可能不完整的半行到下一轮；内存只与块大小和
// 单行长度相关，不会把整天文件读进内存。
func scanFileLinesReverse(path string, fn func(line []byte) bool) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size == 0 {
		return nil
	}
	const chunkSize = 64 * 1024
	var buf []byte
	pos := size
	for pos > 0 {
		readSize := int64(chunkSize)
		if pos < readSize {
			readSize = pos
		}
		pos -= readSize
		chunk := make([]byte, readSize)
		if _, err := f.ReadAt(chunk, pos); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		buf = append(chunk, buf...)
		start := 0
		if pos > 0 {
			idx := bytes.IndexByte(buf, '\n')
			if idx < 0 {
				// 还没读到完整行，继续向前读。
				continue
			}
			start = idx + 1
		}
		end := len(buf)
		for end > start {
			if buf[end-1] == '\n' {
				end--
				continue
			}
			lineStart := start
			if idx := bytes.LastIndexByte(buf[start:end], '\n'); idx >= 0 {
				lineStart = start + idx + 1
			}
			if !fn(buf[lineStart:end]) {
				return nil
			}
			end = lineStart
		}
		if pos == 0 {
			return nil
		}
		if idx := bytes.IndexByte(buf, '\n'); idx >= 0 {
			buf = append(buf[:0], buf[:idx]...)
		}
	}
	return nil
}

// scanDayFileAll 逐行扫描日文件；match 返回 false 后仍继续扫描（用于统计）。
// 损坏行直接跳过，避免一行坏数据阻断整天的查询。
func scanDayFileAll(path string, fn func(record) bool) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, readErr := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var rec record
			if err := jsonx.Unmarshal(trimmed, &rec); err == nil {
				fn(rec)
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

// decodeLines 把原始 JSONL 行解码为记录，跳过损坏行。
func decodeLines(lines []string) []record {
	if len(lines) == 0 {
		return nil
	}
	out := make([]record, 0, len(lines))
	for _, line := range lines {
		var rec record
		if err := jsonx.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// tailLines 从文件末尾反向读取最后 n 个非空行。
//
// 实现要点：按 32KiB 块从后往前读，找到 n+1 个换行即停止；若没有读到文件头，
// 首行可能是被截断的半行，直接丢弃。内存占用与 n 和单行长度相关，而不是文件大小。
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
		readSize := int64(chunkSize)
		if pos < readSize {
			readSize = pos
		}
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
	// 从文件中间开始时，首行可能是被截断的半行：用起点前一个字节判断是否
	// 恰好在换行边界，只有半行才丢弃，避免误删完整记录。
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
