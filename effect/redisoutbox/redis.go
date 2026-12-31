// Package redisoutbox 提供基于 Redis 的共享 outbox，供 HA 接管时继续投递效果。
//
// 语义：Enqueue 返回前已对 Redis 持久化；同 shard FIFO；按 lease epoch fencing；
// 重试耗尽后进 DLQ。只保证 at-least-once，跨 owner 的重复发送依赖 gateway 的
// DedupKey 兜底。
//
// 设计要点：
//   - 每个 shard 一个 LIST，队首是唯一可发送项；commit/dead-letter 只弹出队首。
//   - 每个 shard 一个 TURN key（instance|epoch|nonce）；epoch 更大的 owner 立即抢占。
//   - 每个账号一个持久 epoch 水位 key（<prefix>epoch，无 TTL，只增不减）；
//     enqueue/claim/finish/renew/dead-letter 都拒绝低于水位的旧 epoch，TURN 释放
//     或 TTL 过期不会让旧 epoch 重新获得发送权（#568）。
//   - 发送前 renew TURN，失租后旧 owner 在下一次发送前停止。
//   - effect JSON 存在独立 HASH，commit 时随 LIST 项原子删除，结构自带 GC。
//   - Enqueue/Requeue 统一使用 DedupKey 或 Effect.ID fallback 作为去重/索引键；
//     Requeue 同样受 ShardQueueSize 配额约束并保留损坏/不匹配的 DLQ 记录（#889）。
package redisoutbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
)

var (
	// ErrNotStarted 表示 Enqueue/Start 状态不正确。
	ErrNotStarted = errors.New("redisoutbox: not started")
	// ErrAlreadyStarted 表示 Start 被调用两次。
	ErrAlreadyStarted = errors.New("redisoutbox: already started")
	// ErrStaleEpoch 表示调用方 epoch 低于已观察到的 epoch 水位（#568）：
	// 旧 owner 不得再 enqueue/requeue/提交。
	ErrStaleEpoch = errors.New("redisoutbox: stale epoch")
)

// Config 是 Redis outbox 配置。
type Config struct {
	Account identity.AccountRef

	Addr     string
	Username string
	Password string
	DB       int
	// Client 可注入测试/共享 client；注入后 Outbox 不负责 Close。
	Client *redis.Client

	Workers        int
	PollInterval   time.Duration
	ShardQueueSize int64
	SendTimeout    time.Duration
	Send           effect.SendFunc

	MaxAttempts   int
	RetryDelay    time.Duration
	MaxRetryDelay time.Duration
	Retryable     func(error) bool
	ReplyPolicy   effect.ReplyPolicy

	TurnTTL    time.Duration
	DedupTTL   time.Duration
	PendingTTL time.Duration
	DLQMaxLen  int64

	InstanceID string
	KeyPrefix  string

	// Fair 是 shard 公平调度策略（#241）；nil 表示保持旧的固定批次扫描。
	// 分发版的 qos.enabled 默认开启，因此生产路径总会设置它。
	Fair *qos.ShardPolicy

	// onTurn 是测试钩子：worker 开始一轮 shard 前调用（同包测试使用）。
	// 生产路径为 nil；它让测试可以直接观察“每轮选中的 shard + batch”，
	// 而不依赖 worker/Send 的 goroutine 时序。
	onTurn func(dispatchJob)

	OnError      func(effect.Effect, error)
	OnDeadLetter func(effect.Effect, error)
}

// Stats 是进程内计数快照。
type Stats struct {
	Enqueued       uint64
	Deduped        uint64
	Sent           uint64
	Committed      uint64
	Retries        uint64
	DeadLettered   uint64
	Expired        uint64
	ExpiredReplies uint64
	TurnStolen     uint64
	TurnLost       uint64
	TurnRejected   uint64
	// StaleEpoch 是旧 epoch 被持久水位拒绝的 enqueue/claim/commit 次数（#568）。
	StaleEpoch uint64
}

type counters struct {
	enqueued       atomic.Uint64
	deduped        atomic.Uint64
	sent           atomic.Uint64
	committed      atomic.Uint64
	retries        atomic.Uint64
	deadLettered   atomic.Uint64
	expired        atomic.Uint64
	expiredReplies atomic.Uint64
	turnStolen     atomic.Uint64
	turnLost       atomic.Uint64
	turnRejected   atomic.Uint64
	staleEpoch     atomic.Uint64
}

// Backlog 是账号级积压视图。
type Backlog struct {
	Shards      int64 `json:"shards"`
	DeadLetters int64 `json:"dead_letters"`
}

// Outbox 是 Redis 共享 outbox。
type Outbox struct {
	cfg    Config
	client *redis.Client
	owns   bool
	prefix string

	ctx    context.Context
	cancel context.CancelFunc

	started atomic.Bool
	closed  atomic.Bool
	epoch   atomic.Uint64
	epochOK atomic.Bool

	// stateMu 保护 Start/Enqueue/Close 的状态转换：Close 一旦开始，新的
	// Start/Enqueue 立即被拒绝；清理协程等待在途 Enqueue 与 worker 全部退出后
	// 再关闭自建 client（#534）。closeDone 在首次 Close 时初始化并最终关闭。
	stateMu   sync.Mutex
	closing   bool
	closeDone chan struct{}
	closeErr  error
	enqWG     sync.WaitGroup

	wake    chan struct{}
	shardCh chan dispatchJob
	wg      sync.WaitGroup

	mu       sync.Mutex
	inFlight map[string]bool
	delayed  map[string]time.Time

	// fair 是跨 shard 的平滑加权轮询调度器（#241）；nil 时使用旧的分页批次。
	fair       *qos.ShardScheduler
	scanCursor int64
	sweepSeen  map[string]struct{}

	// beforeRenew 是测试钩子：每次 renewTurn 前调用（同包测试用于确定性
	// 模拟 turn 被抢占后的 TurnLost 计数），生产路径为 nil。
	beforeRenew func(shard, token string)
	// onCloseWait 是测试钩子：每次 Close 开始等待清理完成前调用（同包测试
	// 用于确定性验证重复 Close 不会提前返回），生产路径为 nil。
	onCloseWait func()

	counters counters
}

// dispatchJob 是一次 shard 派发；batch 是本轮最多处理的记录数。
type dispatchJob struct {
	shard string
	batch int
}

// Open 连接 Redis 并校验配置；不会启动发送 worker。
func Open(ctx context.Context, cfg Config) (*Outbox, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if strings.ContainsAny(cfg.Account.Key(), "{}") {
		return nil, errors.New("redisoutbox: account key must not contain '{' or '}'")
	}
	if cfg.Send == nil {
		return nil, errors.New("redisoutbox: send func is required")
	}
	if cfg.Addr == "" && cfg.Client == nil {
		cfg.Addr = "127.0.0.1:6379"
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 16
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 200 * time.Millisecond
	}
	if cfg.ShardQueueSize <= 0 {
		cfg.ShardQueueSize = 1024
	}
	if cfg.SendTimeout <= 0 {
		cfg.SendTimeout = 10 * time.Second
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.ReplyPolicy == "" {
		cfg.ReplyPolicy = effect.ReplyPolicyFail
	}
	if !cfg.ReplyPolicy.Valid() {
		return nil, fmt.Errorf("redisoutbox: invalid reply policy %q", cfg.ReplyPolicy)
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = time.Second
	}
	if cfg.MaxRetryDelay <= 0 {
		cfg.MaxRetryDelay = 30 * time.Second
	}
	if cfg.TurnTTL <= 0 {
		cfg.TurnTTL = 30 * time.Second
	}
	if cfg.TurnTTL < 3*cfg.SendTimeout {
		cfg.TurnTTL = 3 * cfg.SendTimeout
	}
	if cfg.DedupTTL <= 0 {
		cfg.DedupTTL = 24 * time.Hour
	}
	if cfg.PendingTTL <= 0 {
		cfg.PendingTTL = 24 * time.Hour
	}
	if cfg.PendingTTL > cfg.DedupTTL {
		return nil, errors.New("redisoutbox: PendingTTL must be <= DedupTTL")
	}
	if cfg.DLQMaxLen < 0 {
		return nil, errors.New("redisoutbox: DLQMaxLen must be >= 0")
	}
	if cfg.InstanceID == "" {
		cfg.InstanceID = defaultInstanceID()
	}
	if strings.Contains(cfg.InstanceID, "|") {
		return nil, errors.New("redisoutbox: instance id must not contain '|'")
	}
	if cfg.KeyPrefix == "" {
		cfg.KeyPrefix = "{a:" + cfg.Account.Key() + "}:ob:"
	}
	client := cfg.Client
	owns := false
	if client == nil {
		client = redis.NewClient(&redis.Options{
			Addr:     cfg.Addr,
			Username: cfg.Username,
			Password: cfg.Password,
			DB:       cfg.DB,
		})
		owns = true
	}
	if err := client.Ping(ctx).Err(); err != nil {
		if owns {
			_ = client.Close()
		}
		return nil, fmt.Errorf("redisoutbox: ping: %w", err)
	}
	var fair *qos.ShardScheduler
	if cfg.Fair != nil {
		scheduler, err := qos.NewShardScheduler(*cfg.Fair)
		if err != nil {
			if owns {
				_ = client.Close()
			}
			return nil, fmt.Errorf("redisoutbox: fair scheduling: %w", err)
		}
		fair = scheduler
	}
	return &Outbox{
		cfg:       cfg,
		client:    client,
		owns:      owns,
		prefix:    cfg.KeyPrefix,
		wake:      make(chan struct{}, 1),
		shardCh:   make(chan dispatchJob, cfg.Workers),
		inFlight:  make(map[string]bool),
		delayed:   make(map[string]time.Time),
		fair:      fair,
		sweepSeen: make(map[string]struct{}),
	}, nil
}

// SetEpoch 设置当前 lease epoch；可在 Start 前后调用。
func (o *Outbox) SetEpoch(epoch uint64) {
	o.epoch.Store(epoch)
	o.epochOK.Store(true)
}

// Epoch 返回当前 epoch。
func (o *Outbox) Epoch() uint64 { return o.epoch.Load() }

// Start 启动 dispatcher 和 worker；必须在拿到租约并 SetEpoch 后调用。
func (o *Outbox) Start(ctx context.Context) error {
	if o.closed.Load() {
		return effect.ErrOutboxClosed
	}
	if !o.epochOK.Load() {
		return errors.New("redisoutbox: SetEpoch must be called before Start")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	o.stateMu.Lock()
	if o.closing {
		o.stateMu.Unlock()
		return effect.ErrOutboxClosed
	}
	// #757：start 前先把持久 epoch 水位提升到 max(watermark, current epoch)，
	// 使新 owner 尚未 Enqueue/claim 时旧 epoch 的 renew/finish 也立即被 fence。
	if _, err := raiseEpochScript.Run(ctx, o.client, []string{o.epochKey()}, o.epoch.Load()).Int64(); err != nil {
		o.stateMu.Unlock()
		return fmt.Errorf("redisoutbox: raise epoch watermark: %w", err)
	}
	if !o.started.CompareAndSwap(false, true) {
		o.stateMu.Unlock()
		return ErrAlreadyStarted
	}
	o.ctx, o.cancel = context.WithCancel(ctx)
	// 在 stateMu 内完成 wg.Add，保证 Close 的清理协程不会与 Add 竞态。
	o.wg.Add(1 + o.cfg.Workers)
	o.stateMu.Unlock()

	go o.dispatchLoop()
	for i := 0; i < o.cfg.Workers; i++ {
		go o.worker()
	}
	if err := o.GC(o.ctx); err != nil && o.cfg.OnError != nil {
		o.cfg.OnError(effect.Effect{}, err)
	}
	return nil
}

// Enqueue 把效果原子写入 Redis；返回 nil 表示已 durable。
func (o *Outbox) Enqueue(ctx context.Context, e effect.Effect) error {
	if o.closed.Load() {
		return effect.ErrOutboxClosed
	}
	o.stateMu.Lock()
	if o.closing {
		o.stateMu.Unlock()
		return effect.ErrOutboxClosed
	}
	if !o.started.Load() {
		o.stateMu.Unlock()
		return ErrNotStarted
	}
	o.enqWG.Add(1)
	o.stateMu.Unlock()
	defer o.enqWG.Done()

	if ctx == nil {
		ctx = context.Background()
	}
	dedup := effectDedupKey(e)
	if dedup == "" {
		return errors.New("redisoutbox: missing dedup key/id")
	}
	if e.ShardKey == "" {
		return errors.New("redisoutbox: missing shard key")
	}
	raw, err := jsonx.Marshal(e)
	if err != nil {
		return fmt.Errorf("redisoutbox: encode effect: %w", err)
	}
	keys := []string{
		o.prefix + "dedup:" + dedup,
		o.prefix + "seq",
		o.prefix + "e:" + dedup,
		o.listKey(e.ShardKey),
		o.prefix + "active",
		o.epochKey(),
	}
	res, err := enqueueScript.Run(ctx, o.client, keys,
		dedup,
		string(raw),
		e.ShardKey,
		o.cfg.PendingTTL.Milliseconds(),
		o.cfg.ShardQueueSize,
		o.epoch.Load(),
		time.Now().UnixMilli(),
		o.cfg.DedupTTL.Milliseconds(),
	).Slice()
	if err != nil {
		return fmt.Errorf("redisoutbox: enqueue: %w", err)
	}
	if len(res) != 2 {
		return fmt.Errorf("redisoutbox: unexpected enqueue result %v", res)
	}
	switch toInt(res[0]) {
	case 0:
		o.counters.enqueued.Add(1)
		o.signal()
		return nil
	case 1:
		o.counters.deduped.Add(1)
		return nil
	case -1:
		return effect.ErrBackpressure
	case -2:
		o.counters.staleEpoch.Add(1)
		watermark := int64(-1)
		if len(res) > 1 {
			watermark = toInt(res[1])
		}
		return fmt.Errorf("%w: enqueue epoch %d is below watermark %d", ErrStaleEpoch, o.epoch.Load(), watermark)
	default:
		return fmt.Errorf("redisoutbox: unexpected enqueue result %v", res)
	}
}

// DeadLetter 是一条可观测的 DLQ 记录。
type DeadLetter struct {
	StreamID string        `json:"stream_id"`
	DedupKey string        `json:"dedup_key"`
	ShardKey string        `json:"shard_key"`
	Error    string        `json:"error"`
	Attempts int64         `json:"attempts"`
	DeadAt   time.Time     `json:"dead_at"`
	Effect   effect.Effect `json:"effect"`
}

// ErrDLQNotFound 表示 DLQ 记录不存在。
var ErrDLQNotFound = errors.New("redisoutbox: dead letter not found")

// DeadLetters 返回 DLQ 中从 from 之后的最多 count 条记录。
func (o *Outbox) DeadLetters(ctx context.Context, from string, count int64) ([]DeadLetter, error) {
	if count <= 0 {
		count = 100
	}
	start := "-"
	if from != "" {
		start = "(" + from
	}
	msgs, err := o.client.XRangeN(ctx, o.prefix+"dlq", start, "+", count).Result()
	if err != nil {
		return nil, fmt.Errorf("redisoutbox: dlq range: %w", err)
	}
	out := make([]DeadLetter, 0, len(msgs))
	for _, msg := range msgs {
		out = append(out, decodeDeadLetter(msg))
	}
	return out, nil
}

// Requeue 把一条 DLQ 效果重新入队，重置 dedup marker、attempts 与 notbefore。
//
// #889：接受仅用 Effect.ID 入队的记录（Enqueue 以 ID 作为 dedup fallback 时
// 持久化的 Effect.DedupKey 为空）；DLQ 的 dedup 字段必须与 Effect.DedupKey
// 或 Effect.ID fallback 一致，否则按损坏记录拒绝。与 Enqueue 一致，目标 shard
// 队列达到 ShardQueueSize 时返回 effect.ErrBackpressure 并保留 DLQ 记录。
func (o *Outbox) Requeue(ctx context.Context, streamID string) (effect.Effect, error) {
	if streamID == "" {
		return effect.Effect{}, ErrDLQNotFound
	}
	msgs, err := o.client.XRangeN(ctx, o.prefix+"dlq", streamID, streamID, 1).Result()
	if err != nil {
		return effect.Effect{}, fmt.Errorf("redisoutbox: dlq lookup: %w", err)
	}
	if len(msgs) == 0 {
		return effect.Effect{}, ErrDLQNotFound
	}
	dl := decodeDeadLetter(msgs[0])
	dedup := dl.DedupKey
	if dedup == "" || dl.ShardKey == "" || effectDedupKey(dl.Effect) != dedup {
		return effect.Effect{}, errors.New("redisoutbox: dlq entry is incomplete or corrupt")
	}
	raw, err := jsonx.Marshal(dl.Effect)
	if err != nil {
		return effect.Effect{}, fmt.Errorf("redisoutbox: encode effect: %w", err)
	}
	keys := []string{
		o.prefix + "dlq",
		o.prefix + "dedup:" + dedup,
		o.prefix + "seq",
		o.prefix + "e:" + dedup,
		o.listKey(dl.ShardKey),
		o.prefix + "active",
		o.epochKey(),
	}
	res, err := requeueScript.Run(ctx, o.client, keys,
		streamID,
		dedup,
		dl.ShardKey,
		string(raw),
		o.cfg.PendingTTL.Milliseconds(),
		o.cfg.DedupTTL.Milliseconds(),
		o.epoch.Load(),
		time.Now().UnixMilli(),
		o.cfg.ShardQueueSize,
	).Int64()
	if err != nil {
		return effect.Effect{}, fmt.Errorf("redisoutbox: requeue: %w", err)
	}
	if res == -2 {
		o.counters.staleEpoch.Add(1)
		return effect.Effect{}, fmt.Errorf("%w: requeue epoch %d rejected by higher observed epoch", ErrStaleEpoch, o.epoch.Load())
	}
	if res == -3 {
		return effect.Effect{}, effect.ErrBackpressure
	}
	if res != 1 {
		return effect.Effect{}, ErrDLQNotFound
	}
	o.signal()
	return dl.Effect, nil
}

func decodeDeadLetter(msg redis.XMessage) DeadLetter {
	dl := DeadLetter{StreamID: msg.ID}
	dl.DedupKey = valueString(msg.Values["dedup"])
	dl.ShardKey = valueString(msg.Values["shard"])
	dl.Error = valueString(msg.Values["error"])
	dl.Attempts = toInt(msg.Values["attempts"])
	if deadAt := toInt(msg.Values["dead_at"]); deadAt > 0 {
		dl.DeadAt = time.UnixMilli(deadAt)
	}
	if raw, ok := msg.Values["json"].(string); ok && raw != "" {
		_ = jsonx.Unmarshal([]byte(raw), &dl.Effect)
	}
	return dl
}

// valueString 把 Redis 字段转成字符串；缺失字段保持为空，避免 fmt.Sprint(nil)
// 产生 "<nil>" 被误当作合法 dedup/shard 值（DLQ 损坏条目）。
func valueString(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	default:
		return fmt.Sprint(s)
	}
}

// Close 停止发送并关闭自建 client；未发送效果留给下一个 owner。
//
// #534：Close 是终止操作且可重复调用。首次调用立即拒绝新的 Start/Enqueue，
// 取消运行 ctx，并启动唯一的清理协程：等待在途 Enqueue/worker 退出后关闭
// 自建 client。ctx 只决定本次调用等待多久：超时返回 ctx 错误但清理继续；
// 重复调用会等待同一个终态，资源仍打开时不会返回成功。
func (o *Outbox) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	o.stateMu.Lock()
	reentrant := o.closing
	var done chan struct{}
	if o.closing {
		done = o.closeDone
	} else {
		o.closing = true
		o.closed.Store(true)
		if o.cancel != nil {
			o.cancel()
		}
		o.closeDone = make(chan struct{})
		done = o.closeDone
		go o.closeCleanup(done)
	}
	o.stateMu.Unlock()

	if hook := o.onCloseWait; hook != nil {
		hook()
	}
	if reentrant {
		// 重复调用必须等到首次清理真正完成，不能对仍在运行的 client/worker
		// 报告成功；返回终态错误，否则反映本次调用 ctx 是否已过期。
		<-done
		err := o.closeResult()
		if err != nil {
			return err
		}
		return ctx.Err()
	}
	select {
	case <-done:
		if err := o.closeResult(); err != nil {
			return err
		}
		return ctx.Err()
	case <-ctx.Done():
		// 若清理刚好完成，优先返回终态结果。
		select {
		case <-done:
			if err := o.closeResult(); err != nil {
				return err
			}
			return nil
		default:
			return ctx.Err()
		}
	}
}

// closeCleanup 是唯一清理协程：等待在途 Enqueue 与全部 worker 退出后关闭
// 自建 client 并发布终态（#534）。
func (o *Outbox) closeCleanup(done chan struct{}) {
	o.enqWG.Wait()
	o.wg.Wait()
	var err error
	if o.owns && o.client != nil {
		err = o.client.Close()
	}
	o.stateMu.Lock()
	o.closeErr = err
	o.stateMu.Unlock()
	close(done)
}

// closeResult 返回清理协程记录的终态错误。
func (o *Outbox) closeResult() error {
	o.stateMu.Lock()
	defer o.stateMu.Unlock()
	return o.closeErr
}

// Stats 返回计数快照。
func (o *Outbox) Stats() Stats {
	return Stats{
		Enqueued:       o.counters.enqueued.Load(),
		Deduped:        o.counters.deduped.Load(),
		Sent:           o.counters.sent.Load(),
		Committed:      o.counters.committed.Load(),
		Retries:        o.counters.retries.Load(),
		DeadLettered:   o.counters.deadLettered.Load(),
		Expired:        o.counters.expired.Load(),
		ExpiredReplies: o.counters.expiredReplies.Load(),
		TurnStolen:     o.counters.turnStolen.Load(),
		TurnLost:       o.counters.turnLost.Load(),
		TurnRejected:   o.counters.turnRejected.Load(),
		StaleEpoch:     o.counters.staleEpoch.Load(),
	}
}

// ExpiredReplies 返回因被动回复窗口过期而终止的效果数。
func (o *Outbox) ExpiredReplies() uint64 { return o.counters.expiredReplies.Load() }

// Pending 返回本实例正在处理或退避中的 shard 数（#236）。
func (o *Outbox) Pending() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.inFlight) + len(o.delayed)
}

// WaitIdle 等待本账号的共享 outbox 排空（#236）。
//
// 与本地 outbox 不同，Redis outbox 的积压对所有 owner 可见；drain 需要等到
// 本实例没有在途 shard 且 active 集合为空，才能把“未发送效果”明确交给接任者。
// 如果还有其他节点共享同一个账号（异常配置），这里可能等不到空；由 ctx 兜底，
// 剩余效果仍保留在共享队列中，不会丢失。
func (o *Outbox) WaitIdle(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		o.mu.Lock()
		busy := len(o.inFlight) > 0 || len(o.delayed) > 0
		o.mu.Unlock()
		if !busy {
			backlog, err := o.Backlog(ctx)
			if err == nil && backlog.Shards == 0 {
				return nil
			}
			if err != nil && ctx.Err() != nil {
				return ctx.Err()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Backlog 返回 shard 与 DLQ 计数。
func (o *Outbox) Backlog(ctx context.Context) (Backlog, error) {
	shards, err := o.client.ZCard(ctx, o.prefix+"active").Result()
	if err != nil {
		return Backlog{}, err
	}
	dlq, err := o.client.XLen(ctx, o.prefix+"dlq").Result()
	if err != nil {
		return Backlog{}, err
	}
	return Backlog{Shards: shards, DeadLetters: dlq}, nil
}

// GC 删除没有 list 的 active 项，并按 DLQMaxLen 裁剪 DLQ。
func (o *Outbox) GC(ctx context.Context) error {
	var cursor uint64
	for {
		keys, next, err := o.client.ZScan(ctx, o.prefix+"active", cursor, "*", 100).Result()
		if err != nil {
			return fmt.Errorf("redisoutbox: gc scan: %w", err)
		}
		for i := 0; i+1 < len(keys); i += 2 {
			shard := keys[i]
			if _, err := emptyShardScript.Run(ctx, o.client,
				[]string{o.listKey(shard), o.prefix + "active"}, shard).Result(); err != nil {
				return fmt.Errorf("redisoutbox: gc shard: %w", err)
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	if o.cfg.DLQMaxLen > 0 {
		if err := o.client.XTrimMaxLenApprox(ctx, o.prefix+"dlq", o.cfg.DLQMaxLen, 0).Err(); err != nil {
			return fmt.Errorf("redisoutbox: trim dlq: %w", err)
		}
	}
	return nil
}

func (o *Outbox) signal() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (o *Outbox) dispatchLoop() {
	defer o.wg.Done()
	ticker := time.NewTicker(o.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-o.ctx.Done():
			return
		case <-o.wake:
		case <-ticker.C:
		}
		o.dispatchOnce()
	}
}

const (
	// dispatchPageMin/Max 限制单次 ZRange 的页大小：太小会放大 RTT，太大则在
	// 大量退避 shard 时一次拉取过多元素（#210）。
	dispatchPageMin = 64
	dispatchPageMax = 512
)

// dispatchOnce 派发 shard。
//
// 公平调度开启（#241）时使用平滑加权轮询 + 每 shard 批次上限；关闭时退回
// 旧的分页扫描实现（与 #210 的修复一致）。
func (o *Outbox) dispatchOnce() {
	if o.fair == nil {
		o.dispatchLegacy()
		return
	}
	now := time.Now()
	o.discoverShards(now)
	target := o.cfg.Workers
	if target <= 0 {
		target = 1
	}
	dispatched := 0
	for dispatched < target {
		turn, ok := o.fair.Next(now, func(shard string) bool {
			return o.shardBlocked(shard, now)
		})
		if !ok {
			return
		}
		if !o.claimShard(turn.Key) {
			continue
		}
		select {
		case o.shardCh <- dispatchJob{shard: turn.Key, batch: turn.Batch}:
			dispatched++
		case <-o.ctx.Done():
			o.finishShard(turn.Key)
			return
		}
	}
}

// discoverShards 增量扫描 active zset：每个调度周期只读一页，避免 shard 很多时
// 每轮 O(N) 扫描；一轮完整扫描结束后用 Retain 清掉已经消失的 shard。
func (o *Outbox) discoverShards(now time.Time) {
	pageSize := min(max(int64(o.cfg.Workers*8), dispatchPageMin), dispatchPageMax)
	keys, err := o.client.ZRange(o.ctx, o.prefix+"active", o.scanCursor, o.scanCursor+pageSize-1).Result()
	if err != nil {
		o.report(effect.Effect{}, fmt.Errorf("redisoutbox: discover shards: %w", err))
		return
	}
	if len(keys) == 0 {
		o.finishSweep(now)
		return
	}
	o.fair.Observe(keys, now)
	for _, key := range keys {
		o.sweepSeen[key] = struct{}{}
	}
	o.scanCursor += int64(len(keys))
	if int64(len(keys)) < pageSize {
		o.finishSweep(now)
	}
}

// finishSweep 结束一轮 active 扫描并清理已消失的 shard。
func (o *Outbox) finishSweep(now time.Time) {
	o.fair.Retain(o.sweepSeen)
	o.fair.PruneIdle(now)
	o.sweepSeen = make(map[string]struct{})
	o.scanCursor = 0
}

// shardBlocked 报告 shard 当前是否不可派发（in-flight 或退避未到期）。
func (o *Outbox) shardBlocked(shard string, now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.inFlight[shard] {
		return true
	}
	if until, ok := o.delayed[shard]; ok && now.Before(until) {
		return true
	}
	return false
}

// claimShard 原子地把 shard 标记为 in-flight，并清除已到期的退避。
func (o *Outbox) claimShard(shard string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.inFlight[shard] {
		return false
	}
	o.inFlight[shard] = true
	delete(o.delayed, shard)
	return true
}

// dispatchLegacy 是 qos.enabled=false 时的旧实现：#210 的分页扫描。
func (o *Outbox) dispatchLegacy() {
	// #210：active zset 的 score 是入队序号，失败退避不会把 shard 移到队尾；
	// 固定扫描前 2*Workers 个会让退避中的 shard 长期占住窗口，后面的 shard
	// 永远得不到调度。这里分页扫描，跳过 in-flight/退避项，直到凑够可派发
	// 数量或 active 集合耗尽。
	pageSize := min(max(int64(o.cfg.Workers*2), dispatchPageMin), dispatchPageMax)
	target := o.cfg.Workers * 2
	if target <= 0 {
		target = 1
	}
	now := time.Now()
	dispatched := 0
	var offset int64
	for dispatched < target {
		shards, err := o.client.ZRange(o.ctx, o.prefix+"active", offset, offset+pageSize-1).Result()
		if err != nil {
			o.report(effect.Effect{}, fmt.Errorf("redisoutbox: dispatch: %w", err))
			return
		}
		if len(shards) == 0 {
			return
		}
		for _, shard := range shards {
			if !o.claimShardIfReady(shard, now) {
				continue
			}
			select {
			case o.shardCh <- dispatchJob{shard: shard}:
				dispatched++
			case <-o.ctx.Done():
				o.finishShard(shard)
				return
			}
			if dispatched >= target {
				return
			}
		}
		if int64(len(shards)) < pageSize {
			return
		}
		offset += int64(len(shards))
	}
}

// claimShardIfReady 是 dispatchLegacy 的“检查并标记”版本。
func (o *Outbox) claimShardIfReady(shard string, now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.inFlight[shard] {
		return false
	}
	if until, ok := o.delayed[shard]; ok && now.Before(until) {
		return false
	}
	o.inFlight[shard] = true
	delete(o.delayed, shard)
	return true
}

func (o *Outbox) worker() {
	defer o.wg.Done()
	for {
		select {
		case <-o.ctx.Done():
			return
		case job := <-o.shardCh:
			if o.cfg.onTurn != nil {
				o.cfg.onTurn(job)
			}
			empty, yielded := o.drainShard(job)
			if empty && o.fair != nil {
				o.fair.Remove(job.shard)
			}
			o.finishShard(job.shard)
			if yielded {
				// 批次用尽但可能还有积压：立即唤醒 dispatcher，避免等 poll interval。
				o.signal()
			}
		}
	}
}

func (o *Outbox) finishShard(shard string) {
	o.mu.Lock()
	delete(o.inFlight, shard)
	o.mu.Unlock()
}

// drainShard 处理一个 shard，最多 job.batch 条记录。
//
// 返回值：
//   - empty=true：shard 的 list 已为空（已执行 emptyShardScript），调用方可以把
//     shard 从公平调度集合移除，不占用后续轮次；
//   - yielded=true：批次用尽但可能还有积压，调用方应立即唤醒 dispatcher。
//
// 批次上限只提前结束本轮；记录仍留在 list 中，至少一次/commit 语义不变。
func (o *Outbox) drainShard(job dispatchJob) (empty, yielded bool) {
	shard := job.shard
	batch := job.batch
	if batch <= 0 {
		// legacy 模式：不限制单轮条数，保持旧行为。
		batch = 1 << 30
	}
	token := o.token()
	res, err := claimTurnScript.Run(o.ctx, o.client, []string{o.turnKey(shard), o.epochKey()},
		token, o.epoch.Load(), o.cfg.TurnTTL.Milliseconds(), o.cfg.InstanceID).Int()
	if err != nil {
		o.report(effect.Effect{}, fmt.Errorf("redisoutbox: claim turn: %w", err))
		return false, false
	}
	if res == -1 {
		o.counters.staleEpoch.Add(1)
		return false, false
	}
	if res == 0 {
		return false, false
	}
	if res == 2 {
		o.counters.turnStolen.Add(1)
	}
	defer o.releaseTurn(shard, token)

	for processed := 0; processed < batch; processed++ {
		if o.ctx.Err() != nil {
			return false, false
		}
		head, err := o.client.LIndex(o.ctx, o.listKey(shard), 0).Result()
		if errors.Is(err, redis.Nil) {
			// 不能直接 ZREM：并发 Enqueue 可能刚把 shard 重新加入 active。
			_, _ = emptyShardScript.Run(o.ctx, o.client, []string{o.listKey(shard), o.prefix + "active"}, shard).Result()
			return true, false
		}
		if err != nil {
			o.report(effect.Effect{}, fmt.Errorf("redisoutbox: lindex: %w", err))
			return false, false
		}
		_, dedup, ok := parseEntry(head)
		if !ok {
			// 队列头损坏：无法安全重试，丢弃并继续。
			_ = o.client.LPop(o.ctx, o.listKey(shard)).Err()
			o.counters.expired.Add(1)
			continue
		}
		effectKey := o.prefix + "e:" + dedup
		vals, err := o.client.HMGet(o.ctx, effectKey, "j", "attempts", "notbefore").Result()
		if err != nil {
			o.report(effect.Effect{}, fmt.Errorf("redisoutbox: hmget: %w", err))
			return false, false
		}
		if len(vals) != 3 {
			return false, false
		}
		raw, _ := vals[0].(string)
		if raw == "" {
			// PendingTTL 过期或已被 commit；弹出孤儿 list 项。
			o.counters.expired.Add(1)
			res, err := o.finish(shard, dedup, token)
			if err != nil {
				o.report(effect.Effect{}, fmt.Errorf("redisoutbox: commit: %w", err))
				return false, false
			}
			if res < 0 {
				o.noteTurnRejected("finish", effect.Effect{DedupKey: dedup, ShardKey: shard})
				return false, false
			}
			if res == 0 {
				return false, false
			}
			continue
		}
		attempts := toInt(vals[1])
		notBefore := toInt(vals[2])
		if notBefore > 0 && time.Now().UnixMilli() < notBefore {
			o.delay(shard, time.UnixMilli(notBefore))
			return false, false
		}
		var e effect.Effect
		if err := jsonx.Unmarshal([]byte(raw), &e); err != nil {
			res, dlErr := o.deadLetter(shard, dedup, attempts, fmt.Errorf("redisoutbox: decode effect: %w", err), nil, token)
			if dlErr != nil || res == 0 {
				return false, false
			}
			if res < 0 {
				o.noteTurnRejected("dead-letter", effect.Effect{DedupKey: dedup, ShardKey: shard})
				return false, false
			}
			continue
		}
		if hook := o.beforeRenew; hook != nil {
			hook(shard, token)
		}
		if !o.renewTurn(shard, token) {
			o.counters.turnLost.Add(1)
			return false, false
		}
		e.Epoch = o.epoch.Load()
		err = o.send(e)
		if err != nil && errors.Is(err, effect.ErrReplyWindowExpired) && o.cfg.ReplyPolicy == effect.ReplyPolicyFallbackActive {
			e = effect.AsActive(e)
			err = o.send(e)
		}
		if err != nil {
			attempts++
			if o.cfg.OnError != nil {
				o.cfg.OnError(e, err)
			}
			if attempts >= int64(o.cfg.MaxAttempts) || !effect.Retryable(err) || (o.cfg.Retryable != nil && !o.cfg.Retryable(err)) {
				res, dlErr := o.deadLetter(shard, dedup, attempts, err, &e, token)
				if dlErr != nil {
					return false, false
				}
				if res < 0 {
					o.noteTurnRejected("dead-letter", e)
					return false, false
				}
				if res == 0 {
					return false, false
				}
				continue
			}
			backoff := o.backoff(attempts)
			res, recErr := recordFailureScript.Run(o.ctx, o.client,
				[]string{effectKey, o.turnKey(shard), o.epochKey()},
				attempts, err.Error(), time.Now().Add(backoff).UnixMilli(), token, o.epoch.Load()).Int64()
			if recErr != nil {
				o.report(e, fmt.Errorf("redisoutbox: record failure: %w", recErr))
				return false, false
			}
			if res < 0 {
				o.counters.staleEpoch.Add(1)
				o.noteTurnRejected("record-failure", e)
				return false, false
			}
			if res == 0 {
				return false, false
			}
			o.counters.retries.Add(1)
			o.delay(shard, time.Now().Add(backoff))
			return false, false
		}
		o.counters.sent.Add(1)
		res, err := o.finish(shard, dedup, token)
		if err != nil {
			if !errors.Is(err, ErrStaleEpoch) {
				o.report(e, fmt.Errorf("redisoutbox: commit: %w", err))
			}
			return false, false
		}
		if res < 0 {
			// #634：Send 期间 turn 被更高 epoch 抢占；脚本拒绝提交，队列保持不变。
			o.noteTurnRejected("finish", e)
			return false, false
		}
		if res == 0 {
			return false, false
		}
		o.counters.committed.Add(1)
	}
	return false, true
}

func (o *Outbox) noteTurnRejected(operation string, e effect.Effect) {
	o.counters.turnRejected.Add(1)
	o.report(e, fmt.Errorf("redisoutbox: stale turn rejected %s", operation))
}

func (o *Outbox) finish(shard, dedup, token string) (int64, error) {
	res, err := finishHeadScript.Run(o.ctx, o.client, []string{
		o.listKey(shard), o.prefix + "e:" + dedup, o.prefix + "active", o.turnKey(shard), o.epochKey(),
	}, dedup, shard, token, o.epoch.Load()).Int64()
	if err != nil {
		return 0, err
	}
	if res < 0 {
		o.counters.staleEpoch.Add(1)
	}
	return res, nil
}

func (o *Outbox) deadLetter(shard, dedup string, attempts int64, cause error, e *effect.Effect, token string) (int64, error) {
	keys := []string{
		o.listKey(shard),
		o.prefix + "e:" + dedup,
		o.prefix + "active",
		o.prefix + "dlq",
		o.turnKey(shard),
		o.epochKey(),
	}
	res, err := deadLetterScript.Run(o.ctx, o.client, keys,
		dedup,
		shard,
		cause.Error(),
		attempts,
		time.Now().UnixMilli(),
		o.epoch.Load(),
		o.cfg.InstanceID,
		o.cfg.DLQMaxLen,
		token,
	).Int64()
	if err != nil {
		o.report(effect.Effect{}, fmt.Errorf("redisoutbox: dead-letter: %w", err))
		return 0, err
	}
	if res < 0 {
		o.counters.staleEpoch.Add(1)
		return res, nil
	}
	if res == 1 {
		o.counters.deadLettered.Add(1)
		if errors.Is(cause, effect.ErrReplyWindowExpired) {
			o.counters.expiredReplies.Add(1)
		}
		if o.cfg.OnDeadLetter != nil {
			dlqEffect := effect.Effect{ShardKey: shard, DedupKey: dedup}
			if e != nil {
				dlqEffect = *e
			}
			o.cfg.OnDeadLetter(dlqEffect, cause)
		}
	}
	return res, nil
}

func (o *Outbox) renewTurn(shard, token string) bool {
	res, err := renewTurnScript.Run(o.ctx, o.client, []string{o.turnKey(shard), o.epochKey()},
		token, o.cfg.TurnTTL.Milliseconds(), o.epoch.Load()).Int()
	if err != nil {
		o.report(effect.Effect{}, fmt.Errorf("redisoutbox: renew turn: %w", err))
		return false
	}
	return res == 1
}

func (o *Outbox) releaseTurn(shard, token string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = releaseTurnScript.Run(ctx, o.client, []string{o.turnKey(shard)}, token).Err()
}

func (o *Outbox) send(e effect.Effect) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("redisoutbox: send panic: %v", r)
		}
	}()
	ctx, cancel := context.WithTimeout(o.ctx, o.cfg.SendTimeout)
	defer cancel()
	return o.cfg.Send(ctx, e)
}

func (o *Outbox) delay(shard string, until time.Time) {
	o.mu.Lock()
	o.delayed[shard] = until
	o.mu.Unlock()
}

func (o *Outbox) backoff(attempts int64) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	d := o.cfg.RetryDelay
	for i := int64(1); i < attempts; i++ {
		d *= 2
		if d >= o.cfg.MaxRetryDelay {
			return o.cfg.MaxRetryDelay
		}
	}
	if d > o.cfg.MaxRetryDelay {
		return o.cfg.MaxRetryDelay
	}
	return d
}

func (o *Outbox) report(e effect.Effect, err error) {
	if o.cfg.OnError != nil && err != nil {
		o.cfg.OnError(e, err)
	}
}

func (o *Outbox) token() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return o.cfg.InstanceID + "|" + strconv.FormatUint(o.epoch.Load(), 10) + "|" + hex.EncodeToString(b[:])
}

// effectDedupKey 返回效果在 outbox 中的去重/索引键：优先 DedupKey，缺失时
// 回退到 Effect.ID（#889）。Enqueue 与 Requeue 必须使用同一规则。
func effectDedupKey(e effect.Effect) string {
	if e.DedupKey != "" {
		return e.DedupKey
	}
	return e.ID
}

func (o *Outbox) listKey(shard string) string { return o.prefix + "q:" + shard }
func (o *Outbox) turnKey(shard string) string { return o.prefix + "turn:" + shard }
func (o *Outbox) epochKey() string            { return o.prefix + "epoch" }

func parseEntry(raw string) (uint64, string, bool) {
	idx := strings.IndexByte(raw, '|')
	if idx <= 0 || idx == len(raw)-1 {
		return 0, "", false
	}
	seq, err := strconv.ParseUint(raw[:idx], 10, 64)
	if err != nil {
		return 0, "", false
	}
	return seq, raw[idx+1:], true
}

func defaultInstanceID() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "node"
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(b[:]))
}

func toInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case string:
		i, _ := strconv.ParseInt(n, 10, 64)
		return i
	default:
		return 0
	}
}
