package effect

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"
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

// IdleWaiter 由 outbox 实现，供账号 drain 等待本进程已入队效果处理完毕（#236）。
//
// 实现必须保证：返回 nil 时本进程没有待发送、重试等待中或死信处理中的效果。
// 分布式 outbox（如 Redis）可以只等待本实例的在途项，剩余积压由接任者继续；
// 具体语义由实现文档说明。ctx 过期返回 ctx.Err()，不影响已入队效果。
type IdleWaiter interface {
	WaitIdle(ctx context.Context) error
}

// PendingReporter 由 outbox 实现，报告本进程尚未处理完的效果数；
// 供 drain 超时时的诊断信息使用。
type PendingReporter interface {
	Pending() int
}

// Outbox 是效果队列；Enqueue 返回后效果已 durable（实现负责语义）。
type Outbox interface {
	Enqueue(ctx context.Context, e Effect) error
	Close(ctx context.Context) error
}

// SendFunc 执行一个效果；返回错误会按配置重试。
type SendFunc func(ctx context.Context, e Effect) error

// defaultDoneRetention 是 MemoryOutbox 去重标记的默认保留窗口，
// 与 gateway 的 24h 发送去重窗口保持一致（#228）。
const defaultDoneRetention = 24 * time.Hour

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
	// DoneRetention 是已发送/永久失败效果的去重保留窗口（#228）。
	// 超过窗口后同一 DedupKey 可以再次入队；<=0 时使用 24h。
	DoneRetention time.Duration
}

type outItem struct {
	// ctx 保留入队时的 trace span context；发送阶段据此续接同一条 trace。
	ctx      context.Context
	effect   Effect
	attempts int
	fallback bool
}

// doneEntry 记录 done 标记的过期时间，供 FIFO 惰性淘汰使用（#228）。
type doneEntry struct {
	key     string
	expires time.Time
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

	// now 是 done 保留期使用的时钟；生产固定为 time.Now，测试通过
	// newMemoryOutboxWithClock 注入 fake clock 以确定性验证过期边界（#413）。
	now func() time.Time

	mu        sync.Mutex
	cond      *sync.Cond
	queues    map[string]*outQueue
	ready     []*outQueue
	pending   map[string]bool
	done      map[string]time.Time
	doneOrder []doneEntry
	closed    bool
	// closeCh 在 Close 时关闭，唤醒处于重试退避中的 worker，避免 Close 被
	// 长时间 RetryDelay 阻塞；closeChClosed 由 mu 保护防止重复 close。
	closeCh       chan struct{}
	closeChClosed bool
	// waitRetry 等待重试退避；返回 false 表示被 ctx/Close 中止。测试可注入。
	waitRetry func(ctx context.Context, stop <-chan struct{}, d time.Duration) bool
	wg        sync.WaitGroup
	closedCh  chan struct{}
	// onWaitIdle/onCloseWait/onComplete are package-test observation hooks.
	onWaitIdle  func()
	onCloseWait func()
	onComplete  func()

	expired atomic.Uint64
}

// NewMemoryOutbox 创建进程内 outbox。
func NewMemoryOutbox(ctx context.Context, cfg OutboxConfig) (*MemoryOutbox, error) {
	return newMemoryOutboxWithClock(ctx, cfg, time.Now)
}

// newMemoryOutboxWithClock 是 NewMemoryOutbox 的内部时钟注入入口（#413）。
func newMemoryOutboxWithClock(ctx context.Context, cfg OutboxConfig, now func() time.Time) (*MemoryOutbox, error) {
	if now == nil {
		now = time.Now
	}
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
	if cfg.DoneRetention <= 0 {
		cfg.DoneRetention = defaultDoneRetention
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
		cfg:       cfg,
		ctx:       ctx,
		now:       now,
		queues:    make(map[string]*outQueue),
		pending:   make(map[string]bool),
		done:      make(map[string]time.Time),
		closeCh:   make(chan struct{}),
		closedCh:  make(chan struct{}),
		waitRetry: waitRetryTimer,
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
	if o.ctx.Err() != nil {
		// outbox 生命周期 ctx 已取消：立即停止，避免接受不会再被调度的效果（#229）。
		o.stopLocked(nil)
		return ErrOutboxClosed
	}
	// 惰性淘汰过期的 done 标记，避免去重表随进程生命周期无限增长（#228）。
	now := o.now()
	o.evictDoneLocked(now)
	if o.doneValidLocked(key, now) || o.pending[key] {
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
	q.items = append(q.items, outItem{ctx: detachedTraceContext(ctx), effect: e})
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
		// ctx 已取消时不能留下 running=true 的队列：标记 outbox 已停止，
		// 让后续 Enqueue 明确返回 ErrOutboxClosed，而不是静默吞掉效果（#229）。
		if o.ctx.Err() != nil {
			o.stopLocked(q)
			o.mu.Unlock()
			return
		}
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

		err := o.send(item.ctx, item.effect)
		if err != nil && errors.Is(err, ErrReplyWindowExpired) && o.cfg.ReplyPolicy == ReplyPolicyFallbackActive && !item.fallback {
			item.fallback = true
			item.effect = AsActive(item.effect)
			err = o.send(item.ctx, item.effect)
		}
		key := item.effect.DedupKey
		if key == "" {
			key = item.effect.ID
		}
		if err == nil {
			o.mu.Lock()
			o.completePendingLocked(q, key)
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
			o.completePendingLocked(q, key)
			o.mu.Unlock()
			if o.cfg.OnDeadLetter != nil {
				o.cfg.OnDeadLetter(item.effect, err)
			}
			continue
		}
		o.mu.Lock()
		if item.attempts >= o.cfg.MaxAttempts {
			o.completePendingLocked(q, key)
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
			if !o.waitRetry(o.ctx, o.closeCh, delay) {
				if o.ctx.Err() != nil {
					o.mu.Lock()
					// 退避期间 ctx 被取消：保留待发项但清除 running，并关闭 outbox，
					// 使后续 Enqueue 返回错误而不是进入永远不会被调度的队列（#229）。
					o.stopLocked(q)
					o.mu.Unlock()
					return
				}
				// Close 打断了退避等待：当前项已回到队首，必须按终端失败记账
				// （死信 + 清理 pending/done），随后继续排空其余队列，避免效果被
				// 静默丢弃以及 Pending/WaitIdle 永久卡住（#888）。
				o.mu.Lock()
				q.items[0] = outItem{}
				q.items = q.items[1:]
				o.completePendingLocked(q, key)
				o.mu.Unlock()
				if o.cfg.OnDeadLetter != nil {
					o.cfg.OnDeadLetter(item.effect, err)
				}
				continue
			}
		}
	}
}

// waitRetryTimer 是默认的重试退避等待：响应生命周期 ctx 与 Close。
func waitRetryTimer(ctx context.Context, stop <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-stop:
		return false
	case <-timer.C:
		return true
	}
}

// stopLocked 把 outbox 置为关闭状态并唤醒 worker；调用方必须持有 o.mu（#229）。
func (o *MemoryOutbox) completePendingLocked(q *outQueue, key string) {
	o.markDoneLocked(key, o.now())
	delete(o.pending, key)
	if len(q.items) == 0 && !q.queued {
		q.running = false
		if o.queues[q.shardKey] == q {
			delete(o.queues, q.shardKey)
		}
	}
	if o.onComplete != nil {
		o.onComplete()
	}
	o.cond.Broadcast()
}
func (o *MemoryOutbox) stopLocked(q *outQueue) {
	if q != nil {
		q.running = false
		q.queued = false
	}
	if !o.closed {
		o.closed = true
		close(o.closedCh)
		o.cond.Broadcast()
	}
}

// doneValidLocked 报告 key 是否仍在去重窗口内，并顺手删除过期项（#228）。
func (o *MemoryOutbox) doneValidLocked(key string, now time.Time) bool {
	expires, ok := o.done[key]
	if !ok {
		return false
	}
	if now.Before(expires) {
		return true
	}
	delete(o.done, key)
	return false
}

// markDoneLocked 写入带过期时间的 done 标记（#228）。
func (o *MemoryOutbox) markDoneLocked(key string, now time.Time) {
	o.evictDoneLocked(now)
	expires := now.Add(o.cfg.DoneRetention)
	o.done[key] = expires
	o.doneOrder = append(o.doneOrder, doneEntry{key: key, expires: expires})
}

// evictDoneLocked 按插入顺序淘汰过期标记；插入时间单调，因此只需从队首扫描（#228）。
func (o *MemoryOutbox) evictDoneLocked(now time.Time) {
	drop := 0
	for drop < len(o.doneOrder) {
		ent := o.doneOrder[drop]
		if now.Before(ent.expires) {
			break
		}
		if expires, ok := o.done[ent.key]; ok && expires.Equal(ent.expires) {
			delete(o.done, ent.key)
		}
		drop++
	}
	if drop > 0 {
		o.doneOrder = append(o.doneOrder[:0], o.doneOrder[drop:]...)
	}
}

func (o *MemoryOutbox) send(ctx context.Context, e Effect) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("effect: send panic: %v\n%s", r, debug.Stack())
		}
	}()
	if ctx == nil {
		ctx = o.ctx
	}
	return o.cfg.Send(ctx, e)
}

// detachedTraceContext 只保留 span 等 value，去掉取消/超时传播：
// outbox 的重试不应因为产出效果的 handler ctx 结束而失败。
func detachedTraceContext(ctx context.Context) context.Context {
	if ctx == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		return nil
	}
	return context.WithoutCancel(ctx)
}

// ExpiredReplies 返回因被动回复窗口过期而终止的效果数。
func (o *MemoryOutbox) ExpiredReplies() uint64 { return o.expired.Load() }

// Pending 返回本进程尚未处理完的效果数（#236）。
func (o *MemoryOutbox) Pending() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.pending)
}

// WaitIdle 等待本进程待处理效果清空；ctx 过期返回 ctx.Err()（#236）。
//
// 调用方应在停止产生新效果（intake/chat 已排空）之后调用，否则新 Enqueue
// 会让等待结果失去意义。
func (o *MemoryOutbox) WaitIdle(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		o.mu.Lock()
		o.cond.Broadcast()
		o.mu.Unlock()
	})
	defer stop()
	o.mu.Lock()
	defer o.mu.Unlock()
	notified := false
	for {
		if len(o.pending) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !notified && o.onWaitIdle != nil {
			notified = true
			o.onWaitIdle()
		}
		o.cond.Wait()
	}
}

// Close 拒绝新效果并等待已入队效果处理完。
//
// #284：stopLocked 在生命周期 ctx 被取消时也会把 closed 置位；Close 不能因此
// 直接返回，必须等待 worker（含在途 send）退出，保证返回后不再有任何发送。
// ctx 只用于报告等待超时，不会放弃在途发送。
func (o *MemoryOutbox) Close(ctx context.Context) error {
	o.mu.Lock()
	if !o.closed {
		o.closed = true
		close(o.closedCh)
	}
	if !o.closeChClosed {
		o.closeChClosed = true
		close(o.closeCh)
	}
	o.cond.Broadcast()
	o.mu.Unlock()
	if o.onCloseWait != nil {
		o.onCloseWait()
	}
	o.wg.Wait()
	return ctx.Err()
}
