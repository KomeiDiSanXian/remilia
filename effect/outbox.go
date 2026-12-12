package effect

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrBackpressure 表示某个 shard 的出站队列已满。
	ErrBackpressure = errors.New("effect: outbox backpressure")
	// ErrOutboxClosed 表示 outbox 已关闭。
	ErrOutboxClosed = errors.New("effect: outbox closed")
	// ErrReplyWindowExpired 表示被动回复窗口已过期；默认策略为 fail，不重试。
	ErrReplyWindowExpired = errors.New("effect: reply window expired")
)

// ReplyPolicy 是被动回复过期策略。
type ReplyPolicy string

const (
	// ReplyPolicyFail 直接失败/进 DLQ，不改为主动消息。
	ReplyPolicyFail ReplyPolicy = "fail"
	// ReplyPolicyFallbackActive 由平台层改写为主动消息后重试。
	ReplyPolicyFallbackActive ReplyPolicy = "fallback_active"
)

// Valid 报告策略是否合法。
func (p ReplyPolicy) Valid() bool {
	return p == ReplyPolicyFail || p == ReplyPolicyFallbackActive
}

// AsActive 返回清除被动回复关联后的主动消息效果。
func AsActive(e Effect) Effect {
	e.ReplyTo = ""
	return e
}

// Retryable 报告 Send 错误是否值得重试；回复窗口过期默认不重试。
func Retryable(err error) bool {
	return err != nil && !errors.Is(err, ErrReplyWindowExpired)
}

// ExpiredReporter 由 outbox 实现，报告因被动回复窗口过期而终止的效果数。
type ExpiredReporter interface {
	ExpiredReplies() uint64
}

// Outbox 是效果队列；Enqueue 返回后效果已 durable（实现负责语义）。
type Outbox interface {
	Enqueue(ctx context.Context, e Effect) error
	Close(ctx context.Context) error
}

// SendFunc 执行一个效果；返回错误会按配置重试。
type SendFunc func(ctx context.Context, e Effect) error

// OutboxConfig 是 MemoryOutbox 的配置。
type OutboxConfig struct {
	Workers      int
	QueueSize    int
	MaxAttempts  int
	RetryDelay   time.Duration
	ReplyPolicy  ReplyPolicy
	Send         SendFunc
	OnError      func(Effect, error)
	OnDeadLetter func(Effect, error)
}

type outItem struct {
	effect   Effect
	attempts int
	fallback bool
}

type outQueue struct {
	shardKey string
	items    []outItem
	running  bool
	queued   bool
}

// MemoryOutbox 是进程内 outbox：同 shard FIFO、跨 shard 并行、按 DedupKey 去重。
type MemoryOutbox struct {
	cfg OutboxConfig
	ctx context.Context

	mu      sync.Mutex
	cond    *sync.Cond
	queues  map[string]*outQueue
	ready   []*outQueue
	pending map[string]bool
	done    map[string]bool
	closed  bool
	wg      sync.WaitGroup

	expired atomic.Uint64
}

// NewMemoryOutbox 创建进程内 outbox。
func NewMemoryOutbox(ctx context.Context, cfg OutboxConfig) (*MemoryOutbox, error) {
	if cfg.Send == nil {
		return nil, errors.New("effect: outbox send func is required")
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
		cfg.ReplyPolicy = ReplyPolicyFail
	}
	if !cfg.ReplyPolicy.Valid() {
		return nil, fmt.Errorf("effect: invalid reply policy %q", cfg.ReplyPolicy)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	o := &MemoryOutbox{
		cfg:     cfg,
		ctx:     ctx,
		queues:  make(map[string]*outQueue),
		pending: make(map[string]bool),
		done:    make(map[string]bool),
	}
	o.cond = sync.NewCond(&o.mu)
	for i := 0; i < cfg.Workers; i++ {
		o.wg.Add(1)
		go o.worker()
	}
	return o, nil
}

// Enqueue 入队一个效果；同一 DedupKey 只接受一次。
func (o *MemoryOutbox) Enqueue(ctx context.Context, e Effect) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := e.DedupKey
	if key == "" {
		key = e.ID
	}
	if key == "" {
		return errors.New("effect: outbox requires dedup key or id")
	}
	if e.ShardKey == "" {
		return errors.New("effect: outbox requires shard key")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrOutboxClosed
	}
	if o.done[key] || o.pending[key] {
		return nil
	}
	q := o.queues[e.ShardKey]
	if q == nil {
		q = &outQueue{shardKey: e.ShardKey}
		o.queues[e.ShardKey] = q
	}
	if len(q.items) >= o.cfg.QueueSize {
		return ErrBackpressure
	}
	q.items = append(q.items, outItem{effect: e})
	o.pending[key] = true
	if !q.running {
		q.running = true
		q.queued = true
		o.ready = append(o.ready, q)
		o.cond.Signal()
	}
	return nil
}

func (o *MemoryOutbox) worker() {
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

func (o *MemoryOutbox) drain(q *outQueue) {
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
		if err != nil && errors.Is(err, ErrReplyWindowExpired) && o.cfg.ReplyPolicy == ReplyPolicyFallbackActive && !item.fallback {
			item.fallback = true
			item.effect = AsActive(item.effect)
			err = o.send(item.effect)
		}
		key := item.effect.DedupKey
		if key == "" {
			key = item.effect.ID
		}
		if err == nil {
			o.mu.Lock()
			o.done[key] = true
			delete(o.pending, key)
			o.mu.Unlock()
			continue
		}
		item.attempts++
		if o.cfg.OnError != nil {
			o.cfg.OnError(item.effect, err)
		}
		if !Retryable(err) {
			if errors.Is(err, ErrReplyWindowExpired) {
				o.expired.Add(1)
			}
			o.mu.Lock()
			o.done[key] = true
			delete(o.pending, key)
			o.mu.Unlock()
			if o.cfg.OnDeadLetter != nil {
				o.cfg.OnDeadLetter(item.effect, err)
			}
			continue
		}
		o.mu.Lock()
		if item.attempts >= o.cfg.MaxAttempts {
			o.done[key] = true
			delete(o.pending, key)
			o.mu.Unlock()
			if o.cfg.OnDeadLetter != nil {
				o.cfg.OnDeadLetter(item.effect, err)
			}
			continue
		}
		q.items = append([]outItem{item}, q.items...)
		o.mu.Unlock()
		delay := o.cfg.RetryDelay
		var limited interface{ RetryAfter() time.Duration }
		if errors.As(err, &limited) {
			if d := limited.RetryAfter(); d > delay {
				delay = d
			}
		}
		if delay > 0 {
			select {
			case <-o.ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}
}

func (o *MemoryOutbox) send(e Effect) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("effect: send panic: %v\n%s", r, debug.Stack())
		}
	}()
	return o.cfg.Send(o.ctx, e)
}

// ExpiredReplies 返回因被动回复窗口过期而终止的效果数。
func (o *MemoryOutbox) ExpiredReplies() uint64 { return o.expired.Load() }

// Close 拒绝新效果并等待已入队效果处理完。
func (o *MemoryOutbox) Close(ctx context.Context) error {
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
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
