// Package fileoutbox 提供 append-only、fsync-before-return 的本地 outbox。
//
// 效果在 Enqueue 返回前落盘；发送成功后追加 commit 帧。启动时重放未 commit
// 的效果。它只保证 at-least-once；跨重启的重复发送需要 gateway/DedupKey 兜底。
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
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	magic      uint32 = 0x45324F42 // "E2OB"
	version    uint16 = 1
	headerSize        = 16
	maxRecord         = 8 << 20

	frameEffect uint16 = 1
	frameCommit uint16 = 2
)

var (
	// ErrClosed 表示 outbox 已关闭。
	ErrClosed = errors.New("fileoutbox: closed")
	// ErrBackpressure 表示某个 shard 的队列已满。
	ErrBackpressure = errors.New("fileoutbox: backpressure")
	// ErrNotStarted 表示 outbox worker 尚未启动。
	ErrNotStarted = errors.New("fileoutbox: not started")
	// ErrAlreadyStarted 表示 Start 被重复调用。
	ErrAlreadyStarted = errors.New("fileoutbox: already started")
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Config 是 file outbox 的配置。
type Config struct {
	Dir          string
	Workers      int
	QueueSize    int
	MaxAttempts  int
	RetryDelay   time.Duration
	ReplyPolicy  effect.ReplyPolicy
	Send         effect.SendFunc
	OnError      func(effect.Effect, error)
	OnDeadLetter func(effect.Effect, error)
}

type outItem struct {
	effect   effect.Effect
	seq      uint64
	attempts int
	fallback bool
}

type outQueue struct {
	shardKey string
	items    []outItem
	running  bool
	queued   bool
}

// Outbox 是本地持久化 outbox。
type Outbox struct {
	cfg  Config
	file *os.File

	mu      sync.Mutex
	cond    *sync.Cond
	queues  map[string]*outQueue
	ready   []*outQueue
	pending map[string]uint64
	done    map[string]bool
	effects map[uint64]effect.Effect
	nextSeq uint64
	closed  bool
	started bool
	wg      sync.WaitGroup

	expired atomic.Uint64
}

// Open 打开或创建 outbox，并重放未 commit 的效果。
func Open(ctx context.Context, cfg Config) (*Outbox, error) {
	if cfg.Dir == "" {
		return nil, errors.New("fileoutbox: empty dir")
	}
	if cfg.Send == nil {
		return nil, errors.New("fileoutbox: send func is required")
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 16
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 256
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.ReplyPolicy == "" {
		cfg.ReplyPolicy = effect.ReplyPolicyFail
	}
	if !cfg.ReplyPolicy.Valid() {
		return nil, errors.New("fileoutbox: invalid reply policy")
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("fileoutbox: mkdir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(cfg.Dir, "outbox.log"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("fileoutbox: open: %w", err)
	}
	o := &Outbox{
		cfg:     cfg,
		file:    f,
		queues:  make(map[string]*outQueue),
		pending: make(map[string]uint64),
		done:    make(map[string]bool),
		effects: make(map[uint64]effect.Effect),
	}
	o.cond = sync.NewCond(&o.mu)
	if err := o.load(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return o, nil
}

// Start 启动发送 worker；Open 只加载/排队，不发送。
func (o *Outbox) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	if o.started {
		return ErrAlreadyStarted
	}
	o.started = true
	for i := 0; i < o.cfg.Workers; i++ {
		o.wg.Add(1)
		go o.worker()
	}
	return nil
}

// OpenAndStart 等价于 Open + Start，供不需要两阶段生命周期的调用方使用。
func OpenAndStart(ctx context.Context, cfg Config) (*Outbox, error) {
	o, err := Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := o.Start(ctx); err != nil {
		_ = o.Close(context.Background())
		return nil, err
	}
	return o, nil
}

func (o *Outbox) load() error {
	if _, err := o.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("fileoutbox: seek: %w", err)
	}
	var offset int64
	committed := make(map[uint64]bool)
	for {
		var header [headerSize]byte
		n, err := io.ReadFull(o.file, header[:])
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			if n > 0 {
				_ = o.file.Truncate(offset)
			}
			break
		}
		if err != nil {
			return fmt.Errorf("fileoutbox: read header: %w", err)
		}
		if got := binary.BigEndian.Uint32(header[0:4]); got != magic {
			return fmt.Errorf("fileoutbox: bad magic 0x%x", got)
		}
		if got := binary.BigEndian.Uint16(header[4:6]); got != version {
			return fmt.Errorf("fileoutbox: unsupported version %d", got)
		}
		typ := binary.BigEndian.Uint16(header[6:8])
		length := binary.BigEndian.Uint32(header[8:12])
		if length == 0 || length > maxRecord {
			return fmt.Errorf("fileoutbox: invalid length %d", length)
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(o.file, payload); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				_ = o.file.Truncate(offset)
				break
			}
			return fmt.Errorf("fileoutbox: read payload: %w", err)
		}
		if got, want := crc32.Checksum(payload, castagnoli), binary.BigEndian.Uint32(header[12:16]); got != want {
			return fmt.Errorf("fileoutbox: crc mismatch at %d", offset)
		}
		offset += int64(headerSize) + int64(length)
		switch typ {
		case frameEffect:
			if len(payload) < 8 {
				return fmt.Errorf("fileoutbox: effect frame missing seq")
			}
			seq := binary.BigEndian.Uint64(payload[:8])
			var e effect.Effect
			if err := jsonx.Unmarshal(payload[8:], &e); err != nil {
				return fmt.Errorf("fileoutbox: decode effect: %w", err)
			}
			if _, exists := o.effects[seq]; !exists {
				o.effects[seq] = e
			}
			if seq > o.nextSeq {
				o.nextSeq = seq
			}
		case frameCommit:
			if len(payload) != 8 {
				return fmt.Errorf("fileoutbox: invalid commit payload")
			}
			seq := binary.BigEndian.Uint64(payload)
			committed[seq] = true
			if seq > o.nextSeq {
				o.nextSeq = seq
			}
		default:
			return fmt.Errorf("fileoutbox: unknown frame type %d", typ)
		}
	}
	seqs := make([]uint64, 0, len(o.effects))
	for seq := range o.effects {
		seqs = append(seqs, seq)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	for _, seq := range seqs {
		e := o.effects[seq]
		key := e.DedupKey
		if key == "" {
			key = e.ID
		}
		if committed[seq] {
			o.done[key] = true
			delete(o.effects, seq)
			continue
		}
		if o.done[key] || o.pending[key] != 0 {
			continue
		}
		o.pending[key] = seq
		o.addLocked(e, seq)
	}
	if _, err := o.file.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("fileoutbox: seek end: %w", err)
	}
	return nil
}

func (o *Outbox) worker() {
	defer o.wg.Done()
	for {
		o.mu.Lock()
		for len(o.ready) == 0 && !o.closed {
			o.cond.Wait()
		}
		if len(o.ready) == 0 && o.closed {
			o.mu.Unlock()
			return
		}
		q := o.ready[0]
		o.ready = o.ready[1:]
		q.queued = false
		o.mu.Unlock()
		o.drain(q)
	}
}

func (o *Outbox) drain(q *outQueue) {
	for {
		o.mu.Lock()
		if len(q.items) == 0 {
			q.running = false
			if o.queues[q.shardKey] == q {
				delete(o.queues, q.shardKey)
			}
			o.mu.Unlock()
			return
		}
		item := q.items[0]
		q.items[0] = outItem{}
		q.items = q.items[1:]
		o.mu.Unlock()

		err := o.send(item.effect)
		if err != nil && errors.Is(err, effect.ErrReplyWindowExpired) && o.cfg.ReplyPolicy == effect.ReplyPolicyFallbackActive && !item.fallback {
			item.fallback = true
			item.effect = effect.AsActive(item.effect)
			err = o.send(item.effect)
		}
		key := item.effect.DedupKey
		if key == "" {
			key = item.effect.ID
		}
		if err == nil {
			o.finish(item.seq, key)
			continue
		}
		item.attempts++
		if o.cfg.OnError != nil {
			o.cfg.OnError(item.effect, err)
		}
		if item.attempts >= o.cfg.MaxAttempts || !effect.Retryable(err) {
			if errors.Is(err, effect.ErrReplyWindowExpired) {
				o.expired.Add(1)
			}
			o.finish(item.seq, key)
			if o.cfg.OnDeadLetter != nil {
				o.cfg.OnDeadLetter(item.effect, err)
			}
			continue
		}
		o.mu.Lock()
		q.items = append([]outItem{item}, q.items...)
		o.mu.Unlock()
		if o.cfg.RetryDelay > 0 {
			select {
			case <-time.After(o.cfg.RetryDelay):
			}
		}
	}
}

func (o *Outbox) send(e effect.Effect) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("fileoutbox: send panic: %v", r)
		}
	}()
	return o.cfg.Send(context.Background(), e)
}

func (o *Outbox) finish(seq uint64, key string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.done[key] {
		_ = o.appendFrame(frameCommit, encodeSeq(seq))
		o.done[key] = true
	}
	delete(o.pending, key)
	delete(o.effects, seq)
}

// Enqueue 在返回前把效果 fsync 到本地日志。
func (o *Outbox) Enqueue(ctx context.Context, e effect.Effect) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := e.DedupKey
	if key == "" {
		key = e.ID
	}
	if key == "" {
		return errors.New("fileoutbox: missing dedup key/id")
	}
	if e.ShardKey == "" {
		return errors.New("fileoutbox: missing shard key")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	if !o.started {
		return ErrNotStarted
	}
	if o.done[key] || o.pending[key] != 0 {
		return nil
	}
	if q := o.queues[e.ShardKey]; q != nil && len(q.items) >= o.cfg.QueueSize {
		return ErrBackpressure
	}
	payload, err := jsonx.Marshal(e)
	if err != nil {
		return fmt.Errorf("fileoutbox: encode effect: %w", err)
	}
	seq := o.nextSeq + 1
	if err := o.appendFrame(frameEffect, append(encodeSeq(seq), payload...)); err != nil {
		return err
	}
	o.nextSeq = seq
	o.pending[key] = seq
	o.effects[seq] = e
	o.addLocked(e, seq)
	return nil
}

func (o *Outbox) addLocked(e effect.Effect, seq uint64) {
	q := o.queues[e.ShardKey]
	if q == nil {
		q = &outQueue{shardKey: e.ShardKey}
		o.queues[e.ShardKey] = q
	}
	q.items = append(q.items, outItem{effect: e, seq: seq})
	if !q.running {
		q.running = true
		q.queued = true
		o.ready = append(o.ready, q)
		o.cond.Signal()
	}
}

func (o *Outbox) appendFrame(typ uint16, payload []byte) error {
	var header [headerSize]byte
	binary.BigEndian.PutUint32(header[0:4], magic)
	binary.BigEndian.PutUint16(header[4:6], version)
	binary.BigEndian.PutUint16(header[6:8], typ)
	binary.BigEndian.PutUint32(header[8:12], uint32(len(payload)))
	binary.BigEndian.PutUint32(header[12:16], crc32.Checksum(payload, castagnoli))
	if _, err := o.file.Write(header[:]); err != nil {
		return err
	}
	if _, err := o.file.Write(payload); err != nil {
		return err
	}
	return o.file.Sync()
}

// ExpiredReplies 返回因被动回复窗口过期而终止的效果数。
func (o *Outbox) ExpiredReplies() uint64 { return o.expired.Load() }

// Close 拒绝新效果、排空队列并关闭日志。
func (o *Outbox) Close(ctx context.Context) error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true
	o.cond.Broadcast()
	o.mu.Unlock()
	done := make(chan struct{})
	go func() {
		o.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.file.Sync(); err != nil {
		_ = o.file.Close()
		return err
	}
	return o.file.Close()
}

func encodeSeq(seq uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], seq)
	return b[:]
}
