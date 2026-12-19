package wal

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	deliverywire "github.com/KomeiDiSanXian/remilia/v2/delivery"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

const (
	// historyDateLayout 是归档文件名（UTC 日期）与时间窗口取整的格式。
	historyDateLayout = "2006-01-02"
	// defaultHistoryRetention 是归档默认保留窗口（#231）。
	//
	// 迁移校验通常只需要最近一个运维周期；14 天足以覆盖“切换前观察两周”的
	// 验收流程，同时避免单机 spool 目录无界增长。
	defaultHistoryRetention = 14 * 24 * time.Hour
	// historyMaxLine 是单条归档 JSONL 的上限，与 WAL 单帧上限一致。
	historyMaxLine = maxRecord + 4096
)

// archiveLocked 把即将被压缩回收的已提交记录追加到按天归档（#231）。
//
// 调用者必须持有 w.mu。归档只追加、不改写；同一记录可能因为崩溃重试
// 出现多行，History 按 receipt 去重。任何写入/fsync 错误都会中止压缩，
// 让记录继续留在 wal.log 中。
func (w *WAL) archiveLocked(entries []*entry) error {
	if w.historyDir == "" || len(entries) == 0 {
		return nil
	}
	if err := os.MkdirAll(w.historyDir, 0o755); err != nil {
		return fmt.Errorf("wal: mkdir history: %w", err)
	}
	groups := make(map[string][]*entry, 2)
	for _, e := range entries {
		ts := e.delivery.ReceivedAt
		if ts.IsZero() {
			// 旧版本记录没有入口时间：归档日期取当前时间，但保留零值，
			// 因此它不会错误地出现在某个历史时间窗口里。
			ts = w.now()
		}
		name := ts.UTC().Format(historyDateLayout) + ".jsonl"
		groups[name] = append(groups[name], e)
	}
	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := w.writeHistoryFile(filepath.Join(w.historyDir, name), groups[name]); err != nil {
			return err
		}
	}
	syncDir(w.historyDir)
	return nil
}

// writeHistoryFile 追加写一个日期归档并 fsync；文件句柄不跨文件复用，
// 避免积压跨多天时同时打开过多文件。
func (w *WAL) writeHistoryFile(path string, entries []*entry) error {
	if err := w.testFault("history.open", 0); err != nil {
		return fmt.Errorf("wal: open history: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("wal: open history: %w", err)
	}
	// 崩溃可能留下未写完的归档尾行；追加前先截断到最后一个完整换行，
	// 否则新归档行会拼接到残行上，令后续所有历史读取永久失败。
	if err := repairHistoryTail(f); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: repair history: %w", err)
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: seek history: %w", err)
	}
	for _, e := range entries {
		d := cloneDelivery(e.delivery)
		line, err := jsonx.Marshal(d)
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("wal: encode history: %w", err)
		}
		line = append(line, '\n')
		if err := w.testFault("history.write", 0); err != nil {
			_ = f.Close()
			return fmt.Errorf("wal: write history: %w", err)
		}
		if _, err := f.Write(line); err != nil {
			_ = f.Close()
			return fmt.Errorf("wal: write history: %w", err)
		}
	}
	if err := w.testFault("history.sync", 0); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: sync history: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("wal: sync history: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("wal: close history: %w", err)
	}
	return nil
}

// repairHistoryTail 截断末尾未以换行结束的残行，保留之前的完整记录。
//
// 归档只追加且按行解码；崩溃可能中断最后一次写入。残行对应的已提交记录
// 仍留在 wal.log 中（压缩尚未换入），下次压缩会重新归档，因此丢弃残行安全。
func repairHistoryTail(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size == 0 {
		return nil
	}
	const chunk = 4096
	buf := make([]byte, chunk)
	end := size
	for end > 0 {
		n := min(int64(len(buf)), end)
		start := end - n
		if _, err := f.ReadAt(buf[:n], start); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		for i := n - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				keep := start + int64(i) + 1
				if keep == size {
					return nil
				}
				return f.Truncate(keep)
			}
		}
		end = start
	}
	return f.Truncate(0)
}

// pruneHistoryLocked 删除完全落在保留窗口之外的归档文件。
//
// 调用者必须持有 w.mu；负的保留窗口表示永久保留。
func (w *WAL) pruneHistoryLocked() error {
	return pruneHistoryDir(w.historyDir, w.historyRetention, w.now())
}

func pruneHistoryDir(dir string, retention time.Duration, now time.Time) error {
	if dir == "" || retention < 0 {
		return nil
	}
	if retention == 0 {
		retention = defaultHistoryRetention
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wal: read history dir: %w", err)
	}
	cutoff := now.Add(-retention)
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".jsonl") {
			continue
		}
		day, err := time.Parse(historyDateLayout, strings.TrimSuffix(ent.Name(), ".jsonl"))
		if err != nil {
			continue
		}
		// 只有整个 UTC 日都早于 cutoff 才删除，避免删掉窗口边缘的数据。
		if day.Add(24 * time.Hour).Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, ent.Name()))
		}
	}
	return nil
}

// History 返回时间窗口内记录过的入口 delivery（#231）。
//
// 它合并内存中尚未回收的记录与按天归档，按 ReceivedAt（为零的记录排最后）
// 再按 Seq 排序，并按 receipt 去重。History 是只读操作：不推进 commit 水位、
// 不 trim、不删除归档。没有启用归档时，只能看到仍在 wal.log 中的记录。
func (w *WAL) History(ctx context.Context, from, to time.Time) ([]deliverywire.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	live := make([]deliverywire.Delivery, 0, len(w.entries))
	for _, e := range w.entries {
		live = append(live, cloneDelivery(e.delivery))
	}
	historyDir := w.historyDir
	w.mu.Unlock()

	archived, err := readArchive(historyDir, from, to)
	if err != nil {
		return nil, err
	}
	return normalizeHistory(append(live, archived...), from, to), nil
}

// HistoryConfig 是只读历史读取配置。
type HistoryConfig struct {
	// Dir 是 spool 目录（必须已存在）。
	Dir string
	// HistoryDir 是归档目录；零值表示 <Dir>/history，"-" 表示不读归档。
	HistoryDir string
}

// HistoryReader 以只读方式读取 WAL 记录与归档（#231）。
//
// 它不会执行压缩、恢复或截断，因此可以在生产进程仍在写入 spool 时安全地
// 读取历史（shadow replay）。读取 wal.log 时会容忍尾部未写完的记录。
type HistoryReader struct {
	dir        string
	historyDir string
}

var _ spool.Historian = (*HistoryReader)(nil)
var _ spool.Historian = (*WAL)(nil)

// OpenHistory 打开只读历史读取器；目录不存在时返回错误。
func OpenHistory(cfg HistoryConfig) (*HistoryReader, error) {
	if cfg.Dir == "" {
		return nil, errors.New("wal: empty dir")
	}
	info, err := os.Stat(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("wal: open history: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("wal: open history: %s is not a directory", cfg.Dir)
	}
	historyDir := cfg.HistoryDir
	if historyDir == "" {
		historyDir = filepath.Join(cfg.Dir, "history")
	}
	if historyDir == "-" {
		historyDir = ""
	}
	return &HistoryReader{dir: cfg.Dir, historyDir: historyDir}, nil
}

// History 实现 spool.Historian。
func (r *HistoryReader) History(ctx context.Context, from, to time.Time) ([]deliverywire.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snapshot, err := readLogSnapshot(filepath.Join(r.dir, "wal.log"))
	if err != nil {
		return nil, err
	}
	archived, err := readArchive(r.historyDir, from, to)
	if err != nil {
		return nil, err
	}
	return normalizeHistory(append(snapshot, archived...), from, to), nil
}

// readLogSnapshot 只读扫描 wal.log；遇到未写完/截断的尾部时正常结束。
func readLogSnapshot(path string) ([]deliverywire.Delivery, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("wal: open log: %w", err)
	}
	defer f.Close()
	var out []deliverywire.Delivery
	var offset int64
	for {
		var header [headerSize]byte
		if _, err := io.ReadFull(f, header[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return nil, fmt.Errorf("wal: read header: %w", err)
		}
		if got := binary.BigEndian.Uint32(header[0:4]); got != magic {
			return nil, fmt.Errorf("%w: bad magic 0x%x at offset %d", ErrCorrupt, got, offset)
		}
		if got := binary.BigEndian.Uint16(header[4:6]); got != version {
			return nil, fmt.Errorf("%w: unsupported version %d", ErrCorrupt, got)
		}
		length := binary.BigEndian.Uint32(header[8:12])
		if length == 0 || length > maxRecord {
			return nil, fmt.Errorf("%w: length %d", ErrCorrupt, length)
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(f, payload); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return nil, fmt.Errorf("wal: read payload: %w", err)
		}
		if got, want := crc32.Checksum(payload, castagnoli), binary.BigEndian.Uint32(header[12:16]); got != want {
			return nil, fmt.Errorf("%w: crc mismatch at offset %d", ErrCorrupt, offset)
		}
		var d deliverywire.Delivery
		if err := jsonx.Unmarshal(payload, &d); err != nil {
			return nil, fmt.Errorf("wal: decode history at offset %d: %w", offset, err)
		}
		if d.Pos == "" {
			d.Pos = deliverywire.Pos(strconv.FormatUint(d.Seq, 10))
		}
		out = append(out, d)
		offset += int64(headerSize) + int64(length)
	}
	return out, nil
}

// readArchive 读取与时间窗口相交的按天归档文件。
func readArchive(dir string, from, to time.Time) ([]deliverywire.Delivery, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("wal: read history dir: %w", err)
	}
	var out []deliverywire.Delivery
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".jsonl") {
			continue
		}
		day, err := time.Parse(historyDateLayout, strings.TrimSuffix(ent.Name(), ".jsonl"))
		if err != nil {
			continue
		}
		dayEnd := day.Add(24 * time.Hour)
		if !from.IsZero() && dayEnd.Before(from) {
			continue
		}
		if !to.IsZero() && day.After(to) {
			continue
		}
		items, err := readArchiveFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func readArchiveFile(path string) ([]deliverywire.Delivery, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("wal: open archive: %w", err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), historyMaxLine)
	var out []deliverywire.Delivery
	var pendingErr error
	line := 0
	for scanner.Scan() {
		line++
		raw := strings.TrimSuffix(scanner.Text(), "\r")
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var d deliverywire.Delivery
		if err := jsonx.Unmarshal([]byte(raw), &d); err != nil {
			// 只容忍“最后一行”未写完（崩溃/并发追加）；如果后面还有
			// 合法行，说明中间存在真实损坏，必须报错而不是静默跳过。
			if pendingErr != nil {
				return nil, pendingErr
			}
			pendingErr = fmt.Errorf("wal: decode archive %s:%d: %w", path, line, err)
			continue
		}
		if pendingErr != nil {
			return nil, pendingErr
		}
		out = append(out, d)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("wal: read archive %s: %w", path, err)
	}
	return out, nil
}

// normalizeHistory 过滤时间窗口、按 receipt 去重并稳定排序。
func normalizeHistory(in []deliverywire.Delivery, from, to time.Time) []deliverywire.Delivery {
	byReceipt := make(map[deliverywire.Receipt]deliverywire.Delivery, len(in))
	for _, d := range in {
		if d.Receipt == "" || !withinWindow(d, from, to) {
			continue
		}
		prev, ok := byReceipt[d.Receipt]
		// 同一 receipt 同时出现在 wal.log 与归档时，优先保留带入口时间的副本。
		if !ok || (prev.ReceivedAt.IsZero() && !d.ReceivedAt.IsZero()) {
			byReceipt[d.Receipt] = d
		}
	}
	out := make([]deliverywire.Delivery, 0, len(byReceipt))
	for _, d := range byReceipt {
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool {
		left, right := out[i], out[j]
		if left.ReceivedAt.IsZero() != right.ReceivedAt.IsZero() {
			return !left.ReceivedAt.IsZero()
		}
		if !left.ReceivedAt.Equal(right.ReceivedAt) {
			return left.ReceivedAt.Before(right.ReceivedAt)
		}
		return left.Seq < right.Seq
	})
	return out
}

func withinWindow(d deliverywire.Delivery, from, to time.Time) bool {
	if d.ReceivedAt.IsZero() {
		// 旧记录没有入口时间，无法放进任何具体窗口；读取全部时才返回。
		return from.IsZero() && to.IsZero()
	}
	if !from.IsZero() && d.ReceivedAt.Before(from) {
		return false
	}
	if !to.IsZero() && d.ReceivedAt.After(to) {
		return false
	}
	return true
}
