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

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// ErrNotFound 表示 DLQ 中不存在指定的 delivery id。
var ErrNotFound = errors.New("egress: dlq record not found")

// DLQRecord 是一条出口死信记录（JSONL 一行）。
//
// Body 保存原始 Envelope JSON，便于 remilia-dlq 重新入队；BodyHash 用于
// 校验记录完整性。Reason 只包含错误文本，不包含 secret 或响应正文。
type DLQRecord struct {
	Time         time.Time        `json:"time"`
	Subscription string           `json:"subscription"`
	DeliveryID   string           `json:"delivery_id"`
	Type         Type             `json:"type"`
	Kind         string           `json:"kind"`
	Attempts     int              `json:"attempts"`
	Status       int              `json:"status,omitempty"`
	Reason       string           `json:"reason"`
	BodyHash     string           `json:"body_hash"`
	Body         jsonx.RawMessage `json:"body"`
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
	dir    string
	mu     sync.Mutex
	closed bool
}

// OpenDLQ 创建/打开死信目录。
func OpenDLQ(dir string) (*DLQ, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("egress: dlq dir is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("egress: dlq mkdir: %w", err)
	}
	return &DLQ{dir: dir}, nil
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
	if err := appendLine(path, raw); err != nil {
		return err
	}
	return nil
}

// List 返回某个订阅的全部死信（按写入顺序）。
func (q *DLQ) List(ctx context.Context, subscription string) ([]DLQRecord, error) {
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
	lines, err := readLines(path)
	if err != nil {
		return nil, err
	}
	records := make([]DLQRecord, 0, len(lines))
	for i, line := range lines {
		var rec DLQRecord
		if err := jsonx.Unmarshal(line, &rec); err != nil {
			return nil, fmt.Errorf("egress: dlq %s line %d: %w", subscription, i+1, err)
		}
		records = append(records, rec)
	}
	return records, nil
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
	lines, err := readLines(path)
	if err != nil {
		return Envelope{}, err
	}
	match := -1
	var envelope Envelope
	var requeueBody []byte
	for i, line := range lines {
		var rec DLQRecord
		if err := jsonx.Unmarshal(line, &rec); err != nil {
			return Envelope{}, fmt.Errorf("egress: dlq %s line %d: %w", subscription, i+1, err)
		}
		if rec.DeliveryID != deliveryID {
			continue
		}
		if rec.BodyHash != "" && rec.BodyHash != BodyHash(rec.Body) {
			return Envelope{}, fmt.Errorf("egress: dlq %s delivery %s: body hash mismatch", subscription, deliveryID)
		}
		var env Envelope
		if err := jsonx.Unmarshal(rec.Body, &env); err != nil {
			return Envelope{}, fmt.Errorf("egress: dlq %s delivery %s: invalid envelope: %w", subscription, deliveryID, err)
		}
		if err := env.Validate(); err != nil {
			return Envelope{}, fmt.Errorf("egress: dlq %s delivery %s: %w", subscription, deliveryID, err)
		}
		envelope = env
		requeueBody = append([]byte(nil), rec.Body...)
		match = i
	}
	if match < 0 {
		return Envelope{}, fmt.Errorf("%w: %s in subscription %s", ErrNotFound, deliveryID, subscription)
	}
	if err := appendLine(q.requeuePath(subscription), requeueBody); err != nil {
		return Envelope{}, err
	}
	remaining := make([][]byte, 0, len(lines)-1)
	remaining = append(remaining, lines[:match]...)
	remaining = append(remaining, lines[match+1:]...)
	if err := rewriteLines(path, remaining); err != nil {
		return Envelope{}, err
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
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("egress: dlq mkdir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("egress: dlq open: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(append([]byte(nil), line...), '\n')); err != nil {
		return fmt.Errorf("egress: dlq write: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("egress: dlq fsync: %w", err)
	}
	return nil
}

func readLines(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("egress: dlq read: %w", err)
	}
	defer func() { _ = f.Close() }()
	var out [][]byte
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				out = append(out, append([]byte(nil), line...))
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("egress: dlq read: %w", err)
		}
	}
	return out, nil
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
