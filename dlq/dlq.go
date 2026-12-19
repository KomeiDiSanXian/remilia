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
	"github.com/KomeiDiSanXian/remilia/v2/internal/dlqfile"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// RetentionPolicy 是 handler DLQ 的保留/轮转策略。
type RetentionPolicy = dlqfile.Policy

// FileStats 是 handler DLQ 文件的流式统计。
type FileStats = dlqfile.Stats

// ErrRecordTooLarge 表示单条 handler 死信超过 max_bytes。
var ErrRecordTooLarge = dlqfile.ErrRecordTooLarge

// DefaultRetentionPolicy 返回有界默认保留策略（256 MiB / 100000 条 / 30 天）。
func DefaultRetentionPolicy() RetentionPolicy { return dlqfile.DefaultPolicy() }

// Options 覆盖 OpenWithOptions 的保留策略与时钟。
type Options struct {
	// Retention 为零值时使用 DefaultRetentionPolicy；Disabled=true 显式关闭限制。
	Retention RetentionPolicy
	// Now 是年龄保留判定时钟；nil 使用 time.Now。
	Now func() time.Time
}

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

// File 是追加写的 JSONL 死信文件（带可配置有界保留/轮转）。
type File struct {
	mu     sync.Mutex
	path   string
	policy dlqfile.Policy
	now    func() time.Time
	writer *dlqfile.Writer
	closed bool
}

// Open 打开/创建死信文件（使用有界默认保留策略）。
func Open(path string) (*File, error) {
	return OpenWithOptions(path, Options{})
}

// OpenWithOptions 使用显式保留策略打开/创建死信文件。
func OpenWithOptions(path string, opts Options) (*File, error) {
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
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("dlq: close: %w", err)
	}
	policy := opts.Retention.Normalize()
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &File{
		path:   path,
		policy: policy,
		now:    now,
		writer: dlqfile.NewWriter(path, policy, now, handlerRecordTime),
	}, nil
}

func (f *File) nowTime() time.Time {
	if f == nil || f.now == nil {
		return time.Now()
	}
	return f.now()
}

func handlerRecordTime(line []byte) (time.Time, error) {
	var probe struct {
		Time time.Time `json:"time"`
	}
	if err := jsonx.Unmarshal(line, &probe); err != nil {
		return time.Time{}, err
	}
	if probe.Time.IsZero() {
		return time.Time{}, errors.New("missing time")
	}
	return probe.Time, nil
}

// Append 写入一条记录并 fsync，随后按保留策略压缩/轮转。
func (f *File) Append(ctx context.Context, ev event.Event, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cause == nil {
		return nil
	}
	rec := Record{Time: f.nowTime().UTC(), Event: ev, Error: cause.Error()}
	rec.ID = DeriveRecordID(rec)
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return fmt.Errorf("dlq: encode: %w", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.writer == nil {
		return errors.New("dlq: file is closed")
	}
	return f.writer.Append(raw)
}

// Stats 流式返回当前文件统计。
func (f *File) Stats() (FileStats, error) {
	if f == nil {
		return FileStats{}, errors.New("dlq: file is nil")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.writer == nil {
		return FileStats{}, errors.New("dlq: file is closed")
	}
	return f.writer.Stats()
}

// Prune 立即按给定策略（零值使用 Open 时的策略）裁剪文件并返回统计。
func (f *File) Prune(policy RetentionPolicy) (FileStats, error) {
	if f == nil {
		return FileStats{}, errors.New("dlq: file is nil")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.writer == nil {
		return FileStats{}, errors.New("dlq: file is closed")
	}
	if policy == (RetentionPolicy{}) {
		policy = f.policy
	}
	return dlqfile.PruneFile(f.path, policy, nil, handlerRecordTime)
}

// StatsFile 流式统计任意 handler DLQ JSONL 文件（含不存在文件按空统计）。
func StatsFile(path string) (FileStats, error) {
	if path == "" {
		return FileStats{}, errors.New("dlq: path is required")
	}
	return dlqfile.ScanFile(path, handlerRecordTime)
}

// PruneFile 按策略原子裁剪任意 handler DLQ JSONL 文件。
func PruneFile(path string, policy RetentionPolicy, now func() time.Time) (FileStats, error) {
	if path == "" {
		return FileStats{}, errors.New("dlq: path is required")
	}
	return dlqfile.PruneFile(path, policy, now, handlerRecordTime)
}

// Path 返回文件路径。
func (f *File) Path() string { return f.path }

// Close 关闭文件。
func (f *File) Close() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	f.writer = nil
	return nil
}
