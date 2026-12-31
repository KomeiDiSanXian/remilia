package wal

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"

	deliverywire "github.com/KomeiDiSanXian/remilia/v2/delivery"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// Info 是 WAL 的只读快照。
type Info struct {
	// Records 是 wal.log 中完整记录数。
	Records uint64 `json:"records"`
	// Committed 是 Seq 不大于 commit.json 水位的记录数。
	Committed uint64 `json:"committed"`
	// Pending 是尚未提交的记录数。
	Pending uint64 `json:"pending"`
	// Bytes 是 wal.log 的字节数。
	Bytes int64 `json:"bytes"`
	// NextSeq 是日志与 commit.json 中最大的 Seq。
	NextSeq uint64 `json:"next_seq"`
	// OrphanTempFiles / OrphanBackupFiles 表示压缩中断遗留的 wal.log.tmp / wal.log.bak。
	OrphanTempFiles   int `json:"orphan_temp_files"`
	OrphanBackupFiles int `json:"orphan_backup_files"`
	// HistoryFiles/Bytes/TornTail 描述 <dir>/history 归档文件（只读检查尾部）。
	HistoryFiles int   `json:"history_files"`
	HistoryBytes int64 `json:"history_bytes"`
	// Truncated 表示尾部有未写完的记录（运行期正常现象）。
	Truncated       bool `json:"truncated"`
	HistoryTornTail bool `json:"history_torn_tail"`
}

// Inspect 只读扫描 dir 下的 wal.log 与 commit.json。
//
// 与 Open 不同，Inspect 不获取写句柄、不截断、不压缩日志，可在运行中的账号上
// 安全执行。尾部不完整的记录视为 Truncated（进程正在追加），中间帧损坏返回
// ErrCorrupt。
func Inspect(dir string) (Info, error) {
	if dir == "" {
		return Info{}, errors.New("wal: empty dir")
	}
	path := filepath.Join(dir, "wal.log")
	f, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return Info{}, fmt.Errorf("wal: inspect stat: %w", err)
	}

	var commit commitState
	raw, err := os.ReadFile(filepath.Join(dir, "commit.json"))
	switch {
	case err == nil:
		if err := jsonx.Unmarshal(raw, &commit); err != nil {
			return Info{}, fmt.Errorf("wal: decode commit: %w", err)
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return Info{}, fmt.Errorf("wal: read commit: %w", err)
	}

	info := Info{Bytes: st.Size()}
	if _, statErr := os.Stat(path + ".tmp"); statErr == nil {
		info.OrphanTempFiles = 1
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return Info{}, fmt.Errorf("wal: inspect temp: %w", statErr)
	}
	if _, statErr := os.Stat(path + ".bak"); statErr == nil {
		info.OrphanBackupFiles = 1
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return Info{}, fmt.Errorf("wal: inspect backup: %w", statErr)
	}
	if err := inspectHistory(dir, &info); err != nil {
		return Info{}, err
	}
	// Done 保存水位之上乱序提交的 Seq（#261）；Inspect 的 Committed/Pending
	// 必须与运行期 Stats 一致，因此按 Seq 集合同时计入 Done（#888）。
	doneSeqs := make(map[uint64]struct{}, len(commit.Done))
	for _, seq := range commit.Done {
		if seq > commit.Seq {
			doneSeqs[seq] = struct{}{}
		}
	}
	var offset int64
	for offset < st.Size() {
		var header [headerSize]byte
		n, err := f.ReadAt(header[:], offset)
		if err != nil && !errors.Is(err, io.EOF) {
			return Info{}, fmt.Errorf("wal: inspect read: %w", err)
		}
		if n < headerSize {
			if err := validatePartialHeader(header[:n]); err != nil {
				return Info{}, err
			}
			info.Truncated = true
			break
		}
		if got := binary.BigEndian.Uint32(header[0:4]); got != magic {
			return Info{}, fmt.Errorf("%w: bad magic 0x%x at offset %d", ErrCorrupt, got, offset)
		}
		if got := binary.BigEndian.Uint16(header[4:6]); got != version {
			return Info{}, fmt.Errorf("%w: unsupported version %d at offset %d", ErrCorrupt, got, offset)
		}
		length := binary.BigEndian.Uint32(header[8:12])
		if length == 0 || length > maxRecord {
			return Info{}, fmt.Errorf("%w: length %d at offset %d", ErrCorrupt, length, offset)
		}
		end := offset + int64(headerSize) + int64(length)
		if end > st.Size() {
			info.Truncated = true
			break
		}
		payload := make([]byte, length)
		if _, err := f.ReadAt(payload, offset+headerSize); err != nil && !errors.Is(err, io.EOF) {
			return Info{}, fmt.Errorf("wal: inspect payload: %w", err)
		}
		if got, want := crc32.Checksum(payload, castagnoli), binary.BigEndian.Uint32(header[12:16]); got != want {
			return Info{}, fmt.Errorf("%w: crc mismatch at offset %d", ErrCorrupt, offset)
		}
		var d deliverywire.Delivery
		if err := jsonx.Unmarshal(payload, &d); err != nil {
			return Info{}, fmt.Errorf("%w: decode payload at offset %d: %v", ErrCorrupt, offset, err)
		}
		info.Records++
		if d.Seq > info.NextSeq {
			info.NextSeq = d.Seq
		}
		if d.Seq <= commit.Seq {
			info.Committed++
		} else if _, ok := doneSeqs[d.Seq]; ok {
			info.Committed++
		}
		offset = end
	}
	if commit.Next > info.NextSeq {
		info.NextSeq = commit.Next
	}
	info.Pending = info.Records - info.Committed
	return info, nil
}

func inspectHistory(dir string, info *Info) error {
	historyDir := filepath.Join(dir, "history")
	entries, err := os.ReadDir(historyDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wal: inspect history: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(historyDir, entry.Name())
		f, openErr := os.Open(path)
		if openErr != nil {
			return fmt.Errorf("wal: inspect history %s: %w", entry.Name(), openErr)
		}
		st, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return fmt.Errorf("wal: inspect history %s: %w", entry.Name(), statErr)
		}
		info.HistoryFiles++
		info.HistoryBytes += st.Size()
		if st.Size() > 0 {
			var last [1]byte
			if _, readErr := f.ReadAt(last[:], st.Size()-1); readErr != nil && !errors.Is(readErr, io.EOF) {
				_ = f.Close()
				return fmt.Errorf("wal: inspect history %s tail: %w", entry.Name(), readErr)
			} else if last[0] != '\n' {
				info.HistoryTornTail = true
			}
		}
		_ = f.Close()
	}
	return nil
}

// Repair 执行文档化的安全恢复：恢复压缩中断的 .tmp/.bak、截断尾部撕裂记录并
// 重新打开验证；中间帧损坏会返回 ErrCorrupt 且不改写日志。调用方必须先通过
// 账号租约/离线保护确认没有活跃 owner。
func Repair(ctx context.Context, cfg Config) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cfg.Dir == "" {
		return errors.New("wal: empty dir")
	}
	w, err := OpenConfig(cfg)
	if err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return repairHistoryTails(cfg.Dir)
}

func repairHistoryTails(dir string) error {
	historyDir := filepath.Join(dir, "history")
	entries, err := os.ReadDir(historyDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wal: repair history: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(historyDir, entry.Name())
		f, openErr := os.OpenFile(path, os.O_RDWR, 0o600)
		if openErr != nil {
			return fmt.Errorf("wal: repair history %s: %w", entry.Name(), openErr)
		}
		st, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return fmt.Errorf("wal: repair history %s: %w", entry.Name(), statErr)
		}
		size := st.Size()
		if size == 0 {
			_ = f.Close()
			continue
		}
		var last [1]byte
		if _, readErr := f.ReadAt(last[:], size-1); readErr != nil && !errors.Is(readErr, io.EOF) {
			_ = f.Close()
			return fmt.Errorf("wal: repair history %s tail: %w", entry.Name(), readErr)
		}
		if last[0] == '\n' {
			_ = f.Close()
			continue
		}
		// 只截断无换行结尾的撕裂尾行，之前的完整历史记录保持不变。
		cut, cutErr := lastNewlineOffset(f, size)
		if cutErr != nil {
			_ = f.Close()
			return fmt.Errorf("wal: repair history %s tail: %w", entry.Name(), cutErr)
		}
		if err := f.Truncate(cut); err != nil {
			_ = f.Close()
			return fmt.Errorf("wal: repair history %s truncate: %w", entry.Name(), err)
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return fmt.Errorf("wal: repair history %s sync: %w", entry.Name(), err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("wal: repair history %s close: %w", entry.Name(), err)
		}
	}
	return nil
}

// lastNewlineOffset 返回文件最后一个 '\n' 之后的位置（无完整行时返回 0）。
func lastNewlineOffset(f *os.File, size int64) (int64, error) {
	const chunk = 32 << 10
	buf := make([]byte, chunk)
	end := size
	for end > 0 {
		start := max(end-int64(chunk), 0)
		n := int(end - start)
		if _, err := f.ReadAt(buf[:n], start); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if idx := strings.LastIndexByte(string(buf[:n]), '\n'); idx >= 0 {
			return start + int64(idx) + 1, nil
		}
		end = start
	}
	return 0, nil
}

// validatePartialHeader 校验撕裂帧的前缀是否仍与 WAL 魔数/版本一致。
// 只有真正的"写到一半"才允许；其他垃圾字节直接判为损坏。
func validatePartialHeader(header []byte) error {
	if len(header) < 4 || binary.BigEndian.Uint32(header[0:4]) != magic {
		return fmt.Errorf("%w: bad magic in partial header", ErrCorrupt)
	}
	if len(header) >= 6 && binary.BigEndian.Uint16(header[4:6]) != version {
		return fmt.Errorf("%w: unsupported version in partial header", ErrCorrupt)
	}
	return nil
}
