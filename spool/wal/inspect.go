package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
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
	// Truncated 表示尾部有未写完的记录（运行期正常现象）。
	Truncated bool `json:"truncated"`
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
		var d transport.Delivery
		if err := jsonx.Unmarshal(payload, &d); err != nil {
			return Info{}, fmt.Errorf("%w: decode payload at offset %d: %v", ErrCorrupt, offset, err)
		}
		info.Records++
		if d.Seq > info.NextSeq {
			info.NextSeq = d.Seq
		}
		if d.Seq <= commit.Seq {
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
