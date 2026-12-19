// Package dlq 提供 handler 失败的持久化死信日志（JSONL）。
package dlq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// Record 是一条死信记录。
//
// ID 是可选的新增字段（旧文件无此字段时由读取器按内容确定性推导），
// 其它字段保持与历史 handler.jsonl 完全兼容。
type Record struct {
	ID      string      `json:"id,omitempty"`
	Time    time.Time   `json:"time"`
	Event   event.Event `json:"event"`
	Error   string      `json:"error"`
	Handler string      `json:"handler,omitempty"`
}

// File 是追加写的 JSONL 死信文件。
type File struct {
	mu   sync.Mutex
	path string
	f    *os.File
}

// Open 打开/创建死信文件。
func Open(path string) (*File, error) {
	if path == "" {
		return nil, errors.New("dlq: path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("dlq: mkdir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("dlq: open: %w", err)
	}
	return &File{path: path, f: f}, nil
}

// Append 写入一条记录并 fsync。
func (f *File) Append(ctx context.Context, ev event.Event, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cause == nil {
		return nil
	}
	rec := Record{Time: time.Now().UTC(), Event: ev, Error: cause.Error()}
	rec.ID = DeriveRecordID(rec)
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return fmt.Errorf("dlq: encode: %w", err)
	}
	raw = append(raw, '\n')
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.f == nil {
		return errors.New("dlq: file is closed")
	}
	if _, err := f.f.Write(raw); err != nil {
		return fmt.Errorf("dlq: write: %w", err)
	}
	if err := f.f.Sync(); err != nil {
		return fmt.Errorf("dlq: fsync: %w", err)
	}
	return nil
}

// Path 返回文件路径。
func (f *File) Path() string { return f.path }

// Close 关闭文件。
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.f == nil {
		return nil
	}
	err := f.f.Close()
	f.f = nil
	return err
}
