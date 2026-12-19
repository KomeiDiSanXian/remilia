package fileoutbox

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

	"github.com/KomeiDiSanXian/remilia/v2/effect"
)

// Info 是文件 outbox 日志的只读快照。
type Info struct {
	// Bytes 是 outbox.log 的字节数。
	Bytes int64 `json:"bytes"`
	// Effects 是日志中出现过的效果帧数（按 Seq 去重）。
	Effects uint64 `json:"effects"`
	// Commits 是已提交的效果帧数（按 Seq 去重）。
	Commits uint64 `json:"commits"`
	// Pending 是未提交的效果数。
	Pending uint64 `json:"pending"`
	// Corrupted 表示日志中间存在损坏帧；运行中的 outbox 会在 Open 时重写日志。
	Corrupted bool `json:"corrupted"`
	// Truncated 表示尾部有未写完的帧（运行期正常现象）。
	Truncated bool `json:"truncated"`
	// OrphanTemps 是压缩中断遗留的 outbox.log.compact-* 文件数。
	OrphanTemps int `json:"orphan_temps"`
}

// Inspect 只读扫描 dir 下的 outbox.log。
//
// 与 Open 不同，Inspect 不打开写句柄、不重写/压缩日志，可在运行中的账号上安全
// 执行。尾部不完整的帧视为 Truncated（进程正在追加），不会误报损坏；文件不
// 存在时返回包装后的 os.ErrNotExist（新账号尚未初始化）。
func Inspect(dir string) (Info, error) {
	if dir == "" {
		return Info{}, errors.New("fileoutbox: empty dir")
	}
	path := filepath.Join(dir, "outbox.log")
	f, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return Info{}, fmt.Errorf("fileoutbox: inspect stat: %w", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return Info{}, fmt.Errorf("fileoutbox: inspect dir: %w", err)
	}
	info := Info{Bytes: st.Size()}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.HasPrefix(entry.Name(), "outbox.log.compact-") {
			info.OrphanTemps++
		}
	}
	effects := make(map[uint64]struct{})
	commits := make(map[uint64]struct{})
	var offset int64
	for offset < st.Size() {
		var header [headerSize]byte
		n, err := f.ReadAt(header[:], offset)
		if err != nil && !errors.Is(err, io.EOF) {
			return Info{}, fmt.Errorf("fileoutbox: inspect read: %w", err)
		}
		if n < headerSize {
			if !validPartialHeader(header[:n]) {
				info.Corrupted = true
			} else {
				info.Truncated = true
			}
			break
		}
		typ := binary.BigEndian.Uint16(header[6:8])
		length := binary.BigEndian.Uint32(header[8:12])
		if binary.BigEndian.Uint32(header[0:4]) != magic ||
			binary.BigEndian.Uint16(header[4:6]) != version ||
			length == 0 || length > maxRecord ||
			(typ != frameEffect && typ != frameCommit) {
			info.Corrupted = true
			break
		}
		end := offset + int64(headerSize) + int64(length)
		if end > st.Size() {
			info.Truncated = true
			break
		}
		payload := make([]byte, length)
		if _, err := f.ReadAt(payload, offset+headerSize); err != nil && !errors.Is(err, io.EOF) {
			return Info{}, fmt.Errorf("fileoutbox: inspect payload: %w", err)
		}
		if got, want := crc32.Checksum(payload, castagnoli), binary.BigEndian.Uint32(header[12:16]); got != want {
			info.Corrupted = true
			break
		}
		frame, ok := decodeFrame(typ, payload)
		if !ok {
			info.Corrupted = true
			break
		}
		switch typ {
		case frameEffect:
			effects[frame.seq] = struct{}{}
		case frameCommit:
			commits[frame.seq] = struct{}{}
		}
		offset = end
	}
	info.Effects = uint64(len(effects))
	info.Commits = uint64(len(commits))
	for seq := range effects {
		if _, ok := commits[seq]; !ok {
			info.Pending++
		}
	}
	return info, nil
}

// Repair 通过正常 Open 恢复流程重放/重写损坏或撕裂尾部日志，保留可恢复效果，
// 清理 outbox.log.compact-* 临时文件并关闭句柄。调用方必须先确认没有活跃 owner。
func Repair(ctx context.Context, dir string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(dir) == "" {
		return errors.New("fileoutbox: empty dir")
	}
	o, err := Open(ctx, Config{
		Dir:  dir,
		Send: func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		return err
	}
	return o.Close(ctx)
}

// validPartialHeader 校验撕裂帧的前缀是否与 outbox 魔数/版本一致。
func validPartialHeader(header []byte) bool {
	if len(header) >= 4 && binary.BigEndian.Uint32(header[0:4]) != magic {
		return false
	}
	if len(header) >= 6 && binary.BigEndian.Uint16(header[4:6]) != version {
		return false
	}
	return true
}
