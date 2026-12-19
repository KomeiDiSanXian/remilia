package dlq

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// Redrive marker 状态。
const (
	RedriveStatusPending = "pending"
	RedriveStatusDone    = "done"
)

// RedriveMarker 记录一条 handler DLQ 记录的 redrive 幂等标记（不含 payload/秘密）。
type RedriveMarker struct {
	Schema          int       `json:"schema"`
	RecordID        string    `json:"record_id"`
	Account         string    `json:"account"`
	Receipt         string    `json:"receipt"`
	Status          string    `json:"status"`
	RedrivenAt      time.Time `json:"redriven_at"`
	SpoolSeq        uint64    `json:"spool_seq,omitempty"`
	SpoolPos        string    `json:"spool_pos,omitempty"`
	SupersededCount int       `json:"superseded_count,omitempty"`
}

// RedriveMarkerPath 返回记录对应的标记文件路径。
//
// 标记位于 handler DLQ 目录下的隐藏 .redrive 子目录；文件名使用记录 ID 的
// SHA-256，避免 Windows 非法字符与路径穿越。
func RedriveMarkerPath(dlqDir, recordID string) string {
	sum := sha256.Sum256([]byte(recordID))
	return filepath.Join(dlqDir, ".redrive", hex.EncodeToString(sum[:])+".json")
}

// RedriveLockPath 返回账号级 redrive 串行化文件锁路径。
func RedriveLockPath(dlqDir string) string {
	return filepath.Join(dlqDir, ".redrive.lock")
}

// ReadRedriveMarker 读取标记；不存在时返回 (zero,false,nil)。
func ReadRedriveMarker(path string) (RedriveMarker, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RedriveMarker{}, false, nil
		}
		return RedriveMarker{}, false, err
	}
	var marker RedriveMarker
	if err := jsonx.Unmarshal(raw, &marker); err != nil {
		return RedriveMarker{}, false, fmt.Errorf("dlq: decode redrive marker: %w", err)
	}
	if marker.Status != RedriveStatusPending && marker.Status != RedriveStatusDone {
		return RedriveMarker{}, false, fmt.Errorf("dlq: invalid redrive marker status %q", marker.Status)
	}
	return marker, true, nil
}

// WriteRedriveMarkerAtomic 原子写入 redrive 标记（同目录临时文件 + rename）。
func WriteRedriveMarkerAtomic(path string, marker RedriveMarker) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("dlq: redrive marker path is required")
	}
	if marker.Schema == 0 {
		marker.Schema = 1
	}
	if marker.RedrivenAt.IsZero() {
		marker.RedrivenAt = time.Now().UTC()
	} else {
		marker.RedrivenAt = marker.RedrivenAt.UTC()
	}
	raw, err := jsonx.Marshal(marker)
	if err != nil {
		return fmt.Errorf("dlq: encode redrive marker: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("dlq: create redrive marker dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".redrive-marker-*")
	if err != nil {
		return fmt.Errorf("dlq: create redrive marker temp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		return fmt.Errorf("dlq: write redrive marker: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("dlq: sync redrive marker: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("dlq: close redrive marker: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("dlq: chmod redrive marker: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("dlq: activate redrive marker: %w", err)
	}
	cleanup = false
	return nil
}

// RemoveRedriveMarker 删除标记（不存在视为成功），用于 Append 失败后的回滚。
func RemoveRedriveMarker(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
