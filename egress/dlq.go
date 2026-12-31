package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/dlqfile"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// ErrNotFound 表示 DLQ 中不存在指定的 delivery id。
var ErrNotFound = errors.New("egress: dlq record not found")

// RetentionPolicy 是 egress DLQ 的保留/轮转策略（共享 dlqfile 实现）。
type RetentionPolicy = dlqfile.Policy

// DLQStats 是 egress DLQ 文件的流式统计。
type DLQStats = dlqfile.Stats

// ErrListLimitExceeded 表示 DLQ 列表超过配置/显式上限。
var ErrListLimitExceeded = dlqfile.ErrListLimitExceeded

// ErrRecordTooLarge 表示单条死信超过 max_bytes。
var ErrRecordTooLarge = dlqfile.ErrRecordTooLarge

// DefaultRetentionPolicy 返回有界的默认保留策略。
func DefaultRetentionPolicy() RetentionPolicy { return dlqfile.DefaultPolicy() }

// DLQOptions 覆盖 OpenDLQWithOptions 的保留与列表上限。
type DLQOptions struct {
	// Retention 为零值时使用 DefaultRetentionPolicy；Disabled=true 显式关闭限制。
	Retention RetentionPolicy
	// MaxListRecords 限制 List 返回的记录数；<=0 使用 DefaultMaxListRecords（10000）。
	MaxListRecords int
	// Now 是年龄保留判定时钟；nil 使用 time.Now。
	Now func() time.Time
}

// DefaultDLQOptions 返回默认选项。
func DefaultDLQOptions() DLQOptions {
	return DLQOptions{Retention: DefaultRetentionPolicy(), MaxListRecords: dlqfile.DefaultMaxListLimit}
}

// DLQRecord 是一条出口死信记录（JSONL 一行）。
//
// Body 保存原始 Envelope JSON，便于 remilia-dlq 重新入队；BodyHash 用于
// 校验记录完整性。Reason 只包含错误文本，不包含 secret 或响应正文。
type DLQRecord struct {
	Time         time.Time  `json:"time"`
	Subscription string     `json:"subscription"`
	DeliveryID   string     `json:"delivery_id"`
	Type         Type       `json:"type"`
	Kind         string     `json:"kind"`
	Attempts     int        `json:"attempts"`
	Status       int        `json:"status,omitempty"`
	Reason       string     `json:"reason"`
	BodyHash     string     `json:"body_hash"`
	Body         RawMessage `json:"body"`
}

// DLQ 是每个订阅一个 JSONL 文件的死信存储。
//
// 目录布局：
//
//	<dir>/<subscription>.jsonl          # 死信记录
//	<dir>/<subscription>.requeue.jsonl  # 手动 requeue 待重新入队（重启后导入）
//
// 文件权限 0600，目录权限 0700。多个进程共享同一目录不受支持。
type DLQ struct {
	dir            string
	mu             sync.Mutex
	closed         bool
	policy         dlqfile.Policy
	maxListRecords int
	now            func() time.Time
	writers        map[string]*dlqfile.Writer
}

func normalizeDLQOptions(opts DLQOptions) DLQOptions {
	if opts.Retention == (RetentionPolicy{}) {
		opts.Retention = DefaultRetentionPolicy()
	}
	if opts.MaxListRecords <= 0 {
		opts.MaxListRecords = dlqfile.DefaultMaxListLimit
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return opts
}

// OpenDLQ 创建/打开死信目录（默认有界保留策略与列表上限）。
func OpenDLQ(dir string) (*DLQ, error) {
	return OpenDLQWithOptions(dir, DLQOptions{})
}

// OpenDLQWithOptions 使用显式保留/列表选项创建/打开死信目录。
func OpenDLQWithOptions(dir string, opts DLQOptions) (*DLQ, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("egress: dlq dir is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("egress: dlq mkdir: %w", err)
	}
	opts = normalizeDLQOptions(opts)
	return &DLQ{
		dir:            dir,
		policy:         opts.Retention.Normalize(),
		maxListRecords: opts.MaxListRecords,
		now:            opts.Now,
		writers:        make(map[string]*dlqfile.Writer),
	}, nil
}

func egressRecordTime(line []byte) (time.Time, error) {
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

type wrappedDLQError struct {
	err error
	msg string
}

func (e *wrappedDLQError) Error() string { return e.msg }

func (e *wrappedDLQError) Unwrap() error { return e.err }

func wrapEgressDLQError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*wrappedDLQError](err); ok {
		return err
	}
	msg := err.Error()
	var wrapped string
	if after, ok := strings.CutPrefix(msg, "dlq: "); ok {
		wrapped = "egress: dlq " + after
	} else if strings.HasPrefix(msg, "dlq ") {
		wrapped = "egress: " + msg
	} else {
		wrapped = "egress: dlq: " + msg
	}
	return &wrappedDLQError{err: err, msg: wrapped}
}

func (q *DLQ) writerLocked(path string) *dlqfile.Writer {
	if q.writers == nil {
		q.writers = make(map[string]*dlqfile.Writer)
	}
	if w := q.writers[path]; w != nil {
		return w
	}
	w := dlqfile.NewWriter(path, q.policy, q.now, egressRecordTime)
	q.writers[path] = w
	return w
}

// Dir 返回死信目录。
func (q *DLQ) Dir() string {
	if q == nil {
		return ""
	}
	return q.dir
}

// Close 关闭 DLQ；关闭后写入/查询返回明确错误，可安全重复调用。
func (q *DLQ) Close() error {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	return nil
}

// Append 追加一条死信并 fsync。
func (q *DLQ) Append(rec DLQRecord) error {
	if q == nil {
		return errors.New("egress: dlq is nil")
	}
	path, err := q.path(rec.Subscription)
	if err != nil {
		return err
	}
	if rec.Time.IsZero() {
		rec.Time = time.Now().UTC()
	}
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return fmt.Errorf("egress: dlq encode: %w", err)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return errors.New("egress: dlq is closed")
	}
	if err := q.writerLocked(path).Append(raw); err != nil {
		return wrapEgressDLQError(err)
	}
	return nil
}

// List 返回某个订阅的死信（按写入顺序），受 MaxListRecords 上限约束。
func (q *DLQ) List(ctx context.Context, subscription string) ([]DLQRecord, error) {
	if q == nil {
		return nil, errors.New("egress: dlq is nil")
	}
	return q.ListLimit(ctx, subscription, q.maxListRecords)
}

// ListLimit 返回最多 limit 条死信；limit<=0 时使用默认最大记录数。
func (q *DLQ) ListLimit(ctx context.Context, subscription string, limit int) ([]DLQRecord, error) {
	if q == nil {
		return nil, errors.New("egress: dlq is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := q.path(subscription)
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil, errors.New("egress: dlq is closed")
	}
	if limit <= 0 {
		limit = q.maxListRecords
	}
	if limit <= 0 {
		limit = dlqfile.DefaultMaxListLimit
	}
	records := make([]DLQRecord, 0)
	err = scanLines(path, func(line []byte, lineNo int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rec DLQRecord
		if err := jsonx.Unmarshal(line, &rec); err != nil {
			return fmt.Errorf("egress: dlq %s line %d: %w", subscription, lineNo, err)
		}
		if len(records) >= limit {
			return fmt.Errorf("%w: subscription %s exceeds %d records; pass a limit or prune retention", ErrListLimitExceeded, subscription, limit)
		}
		records = append(records, rec)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

// Stats 流式返回某个订阅 DLQ 文件的统计（不加载全部记录）。
func (q *DLQ) Stats(subscription string) (DLQStats, error) {
	if q == nil {
		return DLQStats{}, errors.New("egress: dlq is nil")
	}
	path, err := q.path(subscription)
	if err != nil {
		return DLQStats{}, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return DLQStats{}, errors.New("egress: dlq is closed")
	}
	return dlqfile.ScanFile(path, egressRecordTime)
}

// Prune 按给定策略（零值使用 DLQ 当前策略）原子裁剪死信文件并返回裁剪后的统计。
func (q *DLQ) Prune(ctx context.Context, subscription string, policy RetentionPolicy) (DLQStats, error) {
	if q == nil {
		return DLQStats{}, errors.New("egress: dlq is nil")
	}
	if err := ctx.Err(); err != nil {
		return DLQStats{}, err
	}
	path, err := q.path(subscription)
	if err != nil {
		return DLQStats{}, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return DLQStats{}, errors.New("egress: dlq is closed")
	}
	if policy == (RetentionPolicy{}) {
		policy = q.policy
	}
	delete(q.writers, path)
	return dlqfile.PruneFile(path, policy, q.now, egressRecordTime)
}

// Requeue 从死信文件中移除指定 delivery id，并把原始信封写入 requeue 文件。
//
// 运行中的 Dispatcher 不会热加载 requeue 文件；下一次启动时会导入并按订阅
// 过滤重新入队。返回被重新入队的信封，便于 CLI 打印/审计。
func (q *DLQ) Requeue(ctx context.Context, subscription, deliveryID string) (Envelope, error) {
	if q == nil {
		return Envelope{}, errors.New("egress: dlq is nil")
	}
	if err := ctx.Err(); err != nil {
		return Envelope{}, err
	}
	path, err := q.path(subscription)
	if err != nil {
		return Envelope{}, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return Envelope{}, errors.New("egress: dlq is closed")
	}
	src, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Envelope{}, fmt.Errorf("%w: %s in subscription %s", ErrNotFound, deliveryID, subscription)
		}
		return Envelope{}, fmt.Errorf("egress: dlq read: %w", err)
	}
	temp, err := os.CreateTemp(q.dir, "."+filepath.Base(path)+"-requeue-*.tmp")
	if err != nil {
		_ = src.Close()
		return Envelope{}, fmt.Errorf("egress: dlq temp: %w", err)
	}
	tempPath := temp.Name()
	cleanup := func() {
		_ = src.Close()
		_ = temp.Close()
		_ = os.Remove(tempPath)
	}
	var (
		envelope    Envelope
		requeueBody []byte
		matched     bool
		lineNo      int
	)
	reader := bufio.NewReaderSize(src, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			cleanup()
			return Envelope{}, err
		}
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) > 0 {
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) > 0 {
				lineNo++
				var rec DLQRecord
				if err := jsonx.Unmarshal(trimmed, &rec); err != nil {
					cleanup()
					return Envelope{}, fmt.Errorf("egress: dlq %s line %d: %w", subscription, lineNo, err)
				}
				if !matched && rec.DeliveryID == deliveryID {
					if rec.BodyHash != "" && rec.BodyHash != BodyHash(rec.Body) {
						cleanup()
						return Envelope{}, fmt.Errorf("egress: dlq %s delivery %s: body hash mismatch", subscription, deliveryID)
					}
					var env Envelope
					if err := jsonx.Unmarshal(rec.Body, &env); err != nil {
						cleanup()
						return Envelope{}, fmt.Errorf("egress: dlq %s delivery %s: invalid envelope: %w", subscription, deliveryID, err)
					}
					if err := env.Validate(); err != nil {
						cleanup()
						return Envelope{}, fmt.Errorf("egress: dlq %s delivery %s: %w", subscription, deliveryID, err)
					}
					envelope = env
					requeueBody = append([]byte(nil), rec.Body...)
					matched = true
				} else {
					if _, err := temp.Write(append(append([]byte(nil), trimmed...), '\n')); err != nil {
						cleanup()
						return Envelope{}, fmt.Errorf("egress: dlq rewrite: %w", err)
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			cleanup()
			return Envelope{}, fmt.Errorf("egress: dlq read: %w", readErr)
		}
	}
	if !matched {
		cleanup()
		return Envelope{}, fmt.Errorf("%w: %s in subscription %s", ErrNotFound, deliveryID, subscription)
	}
	if err := temp.Chmod(0o600); err != nil {
		cleanup()
		return Envelope{}, fmt.Errorf("egress: dlq temp chmod: %w", err)
	}
	if err := temp.Sync(); err != nil {
		cleanup()
		return Envelope{}, fmt.Errorf("egress: dlq rewrite fsync: %w", err)
	}
	if err := temp.Close(); err != nil {
		cleanup()
		return Envelope{}, fmt.Errorf("egress: dlq rewrite close: %w", err)
	}
	if err := src.Close(); err != nil {
		_ = os.Remove(tempPath)
		return Envelope{}, fmt.Errorf("egress: dlq read close: %w", err)
	}
	if err := appendLine(q.requeuePath(subscription), requeueBody); err != nil {
		_ = os.Remove(tempPath)
		return Envelope{}, err
	}
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return Envelope{}, fmt.Errorf("egress: dlq rename: %w", err)
	}
	return envelope, nil
}

// Requeued 读取手动 requeue 文件中的信封（Dispatcher 启动时导入）。
func (q *DLQ) Requeued(subscription string) ([]Envelope, error) {
	if q == nil {
		return nil, errors.New("egress: dlq is nil")
	}
	if _, err := q.path(subscription); err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil, errors.New("egress: dlq is closed")
	}
	lines, err := readLines(q.requeuePath(subscription))
	if err != nil {
		return nil, err
	}
	out := make([]Envelope, 0, len(lines))
	for i, line := range lines {
		var env Envelope
		if err := jsonx.Unmarshal(line, &env); err != nil {
			return nil, fmt.Errorf("egress: requeue %s line %d: %w", subscription, i+1, err)
		}
		if err := env.Validate(); err != nil {
			return nil, fmt.Errorf("egress: requeue %s line %d: %w", subscription, i+1, err)
		}
		out = append(out, env)
	}
	return out, nil
}

// ReplaceRequeued 原子替换某订阅的 requeue 文件内容（部分导入后只保留未入队
// 信封，#378）。envelopes 为空时删除 requeue 文件。
func (q *DLQ) ReplaceRequeued(subscription string, envelopes []Envelope) error {
	if q == nil {
		return errors.New("egress: dlq is nil")
	}
	if _, err := q.path(subscription); err != nil {
		return err
	}
	path := q.requeuePath(subscription)
	if len(envelopes) == 0 {
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.closed {
			return errors.New("egress: dlq is closed")
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("egress: requeue remove: %w", err)
		}
		return nil
	}
	lines := make([][]byte, 0, len(envelopes))
	for i, env := range envelopes {
		if err := env.Validate(); err != nil {
			return fmt.Errorf("egress: requeue %s entry %d: %w", subscription, i+1, err)
		}
		raw, err := jsonx.Marshal(env)
		if err != nil {
			return fmt.Errorf("egress: requeue %s encode entry %d: %w", subscription, i+1, err)
		}
		lines = append(lines, raw)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return errors.New("egress: dlq is closed")
	}
	return rewriteLines(path, lines)
}

// ClearRequeued 删除某订阅的 requeue 文件（导入完成后调用）。
func (q *DLQ) ClearRequeued(subscription string) error {
	if q == nil {
		return errors.New("egress: dlq is nil")
	}
	if _, err := q.path(subscription); err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return errors.New("egress: dlq is closed")
	}
	if err := os.Remove(q.requeuePath(subscription)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("egress: requeue remove: %w", err)
	}
	return nil
}

func (q *DLQ) path(subscription string) (string, error) {
	if !validName(subscription) {
		return "", fmt.Errorf("egress: invalid subscription name %q", subscription)
	}
	return filepath.Join(q.dir, subscription+".jsonl"), nil
}

func (q *DLQ) requeuePath(subscription string) string {
	return filepath.Join(q.dir, subscription+".requeue.jsonl")
}

// BodyHash 返回信封 JSON 的内容哈希，用于死信完整性校验。
func BodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func appendLine(path string, line []byte) error {
	return wrapEgressDLQError(dlqfile.AppendLine(path, line))
}

// scanLines 流式读取 JSONL 非空行；缺失文件按空处理。
// 撕裂尾行（无换行 EOF）保持旧 readLines 语义作为一行交给解析器判定。
func scanLines(path string, fn func(line []byte, lineNo int) error) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("egress: dlq read: %w", err)
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 64<<10)
	lineNo := 0
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				lineNo++
				if fnErr := fn(trimmed, lineNo); fnErr != nil {
					return fnErr
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("egress: dlq read: %w", err)
		}
	}
}

// readLines 保留给 requeue 文件读取；活动 DLQ 列表/requeue 使用流式路径。
func readLines(path string) ([][]byte, error) {
	var out [][]byte
	err := scanLines(path, func(line []byte, _ int) error {
		out = append(out, append([]byte(nil), line...))
		return nil
	})
	return out, err
}

// rewriteLines 原子替换文件内容（临时文件 + fsync + rename）。
func rewriteLines(path string, lines [][]byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("egress: dlq temp: %w", err)
	}
	temp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(temp)
	}
	for _, line := range lines {
		if _, err := f.Write(append(append([]byte(nil), line...), '\n')); err != nil {
			cleanup()
			return fmt.Errorf("egress: dlq rewrite: %w", err)
		}
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("egress: dlq rewrite fsync: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("egress: dlq rewrite close: %w", err)
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("egress: dlq rename: %w", err)
	}
	return nil
}
