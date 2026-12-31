package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/observability"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

var (
	// ErrNotActive 表示 runtime 尚未 Activate，不能产生效果。
	ErrNotActive = errors.New("runtime: not active")
)

const (
	// spoolQuotaHealthReason 是 spool 配额耗尽期间的健康原因（#351）。
	spoolQuotaHealthReason = "spool quota exhausted"
	// spoolQuotaBackoffMin/Max 是 spool 配额背压的重试退避区间（#351）。
	spoolQuotaBackoffMin = 10 * time.Millisecond
	spoolQuotaBackoffMax = 500 * time.Millisecond
	// dedupClaimBackoffMin/Max 是 Dedup.Claim 后端失败时的重试退避区间（#534）。
	dedupClaimBackoffMin = 10 * time.Millisecond
	dedupClaimBackoffMax = 500 * time.Millisecond
	// spoolPendingQueryTimeout 限制 Status/诊断查询共享 spool pending 的等待。
	spoolPendingQueryTimeout = 2 * time.Second
)

// Lifecycle 是插件宿主的生命周期（*plugin.Host 实现）。
type Lifecycle interface {
	Prepare(ctx context.Context) error
	Activate(ctx context.Context) error
	Stop(ctx context.Context) error
}

// PluginConfigReloader 是可选 lifecycle 能力：热替换指定插件配置（#440）。
//
// 不支持该能力的生命周期（如测试 fake）在 ReloadPluginConfig 中保持 no-op。
type PluginConfigReloader interface {
	ReloadPluginConfig(ctx context.Context, name string, raw map[string]any) error
}

// ReloadPluginConfig 把新插件配置应用到运行中的账号生命周期；旧配置在失败时保留。
func (r *Runtime) ReloadPluginConfig(ctx context.Context, name string, raw map[string]any) error {
	if r == nil || r.cfg.Lifecycle == nil {
		return nil
	}
	loader, ok := r.cfg.Lifecycle.(PluginConfigReloader)
	if !ok {
		return nil
	}
	// #764：reload 与 Stop/未准备状态互斥；prepared（含 standby）生命周期可热更新。
	if err := r.beginLifecycleReload(); err != nil {
		return err
	}
	defer r.lifecycleMu.RUnlock()
	return loader.ReloadPluginConfig(ctx, name, raw)
}

// beginLifecycleReload 校验生命周期处于可 reload 状态并持有 lifecycleMu 读锁。
func (r *Runtime) beginLifecycleReload() error {
	r.lifecycleMu.RLock()
	r.mu.Lock()
	ok := r.prepared && !r.stopped && !r.stopping && r.runtimePrepareAttempt == nil
	r.mu.Unlock()
	if !ok {
		r.lifecycleMu.RUnlock()
		return ErrNotActive
	}
	return nil
}

// SchedulerJobsReloader 是可选 lifecycle 能力：热替换声明式 scheduler.jobs（#554）。
//
// 不支持该能力的生命周期（如测试 fake）在 ReloadSchedulerJobs 中保持 no-op。
type SchedulerJobsReloader interface {
	ReloadSchedulerJobs(ctx context.Context, cfg scheduler.ServiceConfig) error
}

// ReloadSchedulerJobs 把新的 declarative scheduler.jobs 应用到运行中的账号生命周期。
func (r *Runtime) ReloadSchedulerJobs(ctx context.Context, cfg scheduler.ServiceConfig) error {
	if r == nil || r.cfg.Lifecycle == nil {
		return nil
	}
	loader, ok := r.cfg.Lifecycle.(SchedulerJobsReloader)
	if !ok {
		return nil
	}
	if err := r.beginLifecycleReload(); err != nil {
		return err
	}
	defer r.lifecycleMu.RUnlock()
	return loader.ReloadSchedulerJobs(ctx, cfg)
}

// Config 是单账号运行时配置。
type Config struct {
	Account identity.AccountRef

	Sources []transport.Source
	Codec   transport.Codec
	Spool   spool.Spool
	Sink    transport.Sink
	Outbox  effect.Outbox
	Handler Handler
	// Lifecycle 是可选的插件宿主；Prepare 在构造期，Activate 在拿到租约后。
	Lifecycle Lifecycle

	// Dedup 是可选的 worker-side claim；nil 时退化为 at-least-once。
	Dedup    state.DedupStore
	ClaimTTL time.Duration
	// Media 是可选的内容寻址媒体缓存（#238）；Emit 会用本地文件/URL 引用
	// 补齐 MediaHash，效果里仍然不携带媒体字节。
	Media media.Store
	// Epoch 是 lease 的 fencing epoch，必须进入 claim key。
	Epoch uint64
	// ReplyPolicy 是被动回复过期策略。
	ReplyPolicy effect.ReplyPolicy

	ChatWorkers       int
	ChatQueueSize     int
	DispatchQueueSize int
	// ChatBatch 是单个 chat 一轮最多处理的事件数；<=0 使用 qos 默认 32。
	// 批次用尽后 chat 重新排队，防止噪声 chat 长期占用 worker（#241）。
	ChatBatch int
	// InteractiveWeight/BulkWeight 是 interactive/bulk 两档就绪队列的权重；
	// <=0 使用默认 4:1。
	InteractiveWeight int
	BulkWeight        int
	// Quota 是可选的 per-account 入口配额（#241）；nil 表示不限制。
	Quota *qos.Limiter
	// QuotaMode 是配额用尽时的行为：wait（默认，不丢事件）或 reject
	//（返回 *qos.QuotaError，入口应映射为 503）。
	QuotaMode     qos.OverQuota
	ReplayOnStart *bool
	CloseOutbox   bool
	OnStop        func(context.Context) error
	// Dependencies 返回插件跨 scope 依赖的 generation 快照（可选）。
	Dependencies func() []DependencyStatus
	// QuotaClassifier 是后端中立的 spool 配额错误分类器（#626）；nil 使用
	// DefaultSpoolQuotaClassifier（spool.IsQuotaExceeded）。
	QuotaClassifier func(error) bool
	// MediaPreparer 是 Emit 媒体预处理端口（#626）；nil 时回退到 Media。
	MediaPreparer MediaPreparer
	// DeadLetter 持久化 handler 错误（可选）；返回错误只上报，不阻断。
	DeadLetter func(context.Context, event.Event, error) error
	// InteractionAcker 覆盖交互事件的平台 ACK（#235）。
	//
	// nil 时按 Sources 顺序查找实现 transport.InteractionAcker 的适配器，再
	// 尝试 Codec。ACK 在 engine 分发之前执行，业务处理保持异步。
	InteractionAcker transport.InteractionAcker
	// AckTimeout 是单次平台 ACK 的超时上限；<=0 时使用 2s。
	//
	// Discord 的截止时间是 3 秒、企业微信是 5 秒；ACK 本身必须很快，慢 ACK
	// 只会上报错误，不会阻塞后面的业务处理超过这个上限。
	AckTimeout time.Duration
	// PublishEvent 在事件成功提交给 chat actor 后调用（#237）。
	//
	// 实现必须非阻塞：egress 的慢订阅者不能拖慢 dispatch/ingress。
	// 回调发生在事件已经 spool append + 派发之后；handler 失败不会撤销回调。
	PublishEvent func(context.Context, event.Event)
	// EventDispatch 在账号引擎处理事件后显式分发到 node/cluster 级插件（#424）。
	// 效果通过传入的 emitter 走账号正常 outbox/runtime 路径；返回错误按
	// handler 错误上报。nil 表示不启用。
	EventDispatch func(ctx context.Context, ev event.Event, emitter effect.Emitter) error
	// Primitives 是可注入的时间/随机/ID 原语（#441）；零值使用真实实现。
	Primitives clock.Source
	// Fence 是可选的 lease fencing 视图（#431）；与 scheduler.WithOwnership
	// 共享同一实例，Runtime 在拿到/失去租约时更新它。
	Fence *LeaseFence

	OnError func(error)
}

type dispatchItem struct {
	// ctx 携带 spool.append 的 span context，供后续 event.ingest 作为父 span。
	ctx      context.Context
	delivery transport.Delivery
	stored   spool.Stored
}

// Stats 是账号运行时的进程内计数快照。
type Stats struct {
	Ingested      uint64 `json:"ingested"`
	Dispatched    uint64 `json:"dispatched"`
	Handled       uint64 `json:"handled"`
	HandlerErrors uint64 `json:"handler_errors"`
	Effects       uint64 `json:"effects"`
}

// Health 是运行时就绪诊断快照（#267）。
//
// Ready 与 Ready() 一致；Reason/LastError 说明最近的 source Recv 错误、
// 启动连接失败、spool 配额背压或适配器通过 LastError/LastErrorAt 与
// GatewayHealthy 暴露的入口/gateway 故障，供 /readyz 与管理接口定位
// “进程还活着但入口已经停了”的情况。
type Health struct {
	Ready        bool      `json:"ready"`
	Reason       string    `json:"reason,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	LastErrorAt  time.Time `json:"last_error_at"`
	SourceErrors uint64    `json:"source_errors"`
}

// healthState 是 Health 的内部可变状态，受 Runtime.mu 保护。
type healthState struct {
	reason      string
	lastError   string
	lastErrorAt time.Time
	failures    uint64
}

// QueueWaitBuckets 是事件从 spool 到 handler 的等待时间直方图边界（秒）。
var QueueWaitBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// QoSStatus 是账号级 QoS 快照（#241），供 admin API 与 Prometheus 使用。
//
// queue_age_seconds 是最近一条被调度事件离开 spool 时的等待时间；持续接近
// 0 表示队列健康，持续升高表示下游 handler/outbox 变慢。
type QoSStatus struct {
	QuotaEnabled bool          `json:"quota_enabled"`
	OverQuota    qos.OverQuota `json:"over_quota,omitempty"`
	PerSecond    float64       `json:"per_second"`
	Burst        int           `json:"burst"`
	DailyQuota   int64         `json:"daily_quota"`
	DailyUsed    int64         `json:"daily_used"`
	Tokens       float64       `json:"tokens"`
	Throttled    uint64        `json:"throttled"`
	// ThrottledByReason 是 reason -> 次数（rate/daily_quota）。
	ThrottledByReason map[string]uint64 `json:"throttled_by_reason,omitempty"`
	// QueueAgeSeconds 是最近一条已调度事件的排队时长。
	QueueAgeSeconds float64 `json:"queue_age_seconds"`
	// QueueWaitCount/QueueWaitSumSeconds/QueueWaitBuckets 是等待时间直方图，
	// 桶边界与 QueueWaitBuckets 对齐（Prometheus 累积计数）。
	QueueWaitCount        uint64   `json:"queue_wait_count"`
	QueueWaitSumSeconds   float64  `json:"queue_wait_sum_seconds"`
	QueueWaitBuckets      []uint64 `json:"queue_wait_buckets,omitempty"`
	InteractiveDispatched uint64   `json:"interactive_dispatched"`
	BulkDispatched        uint64   `json:"bulk_dispatched"`
	AdmissionPending      int      `json:"admission_pending"`
	AdmissionWaitingChats int      `json:"admission_waiting_chats"`
}

// queueWaitHistogram 是固定桶的事件排队直方图；写入只在 dispatch 循环，
// 读取由 admin 并发触发，因此用互斥保护。
type queueWaitHistogram struct {
	mu      sync.Mutex
	count   uint64
	sumSecs float64
	buckets []uint64
}

// observe 记录一次等待时间；buckets 是累积计数（与 Prometheus 语义一致）。
func (h *queueWaitHistogram) observe(d time.Duration) {
	secs := d.Seconds()
	h.mu.Lock()
	if len(h.buckets) != len(QueueWaitBuckets) {
		h.buckets = make([]uint64, len(QueueWaitBuckets))
	}
	for i, bound := range QueueWaitBuckets {
		if secs <= bound {
			h.buckets[i]++
		}
	}
	h.count++
	h.sumSecs += secs
	h.mu.Unlock()
}

// snapshot 返回 count/sum/buckets 的副本。
func (h *queueWaitHistogram) snapshot() (uint64, float64, []uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count, h.sumSecs, append([]uint64(nil), h.buckets...)
}

// runtimePrepareAttempt 是一次进行中的 Prepare（#764）。多个并发 Prepare 等待同一完成信号
// 并观察同一结果；done 关闭后 err 只读。
type runtimePrepareAttempt struct {
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

// runtimeStartAttempt 是一次进行中的 Start（#764）。stopRequested/cancel 由 Stop 设置与调用，
// done 在 Start 完成清理或启动成功后关闭；Stop 等待它保证线性化。
type runtimeStartAttempt struct {
	done          chan struct{}
	cancel        context.CancelFunc
	stopRequested bool
}

// lifecycleGate 是串行化 Reload 与 Activate/Lifecycle.Stop 的读写锁（#764）。
// 用 channel 唤醒而不是 sync.RWMutex，使测试在 testing/synctest 中可确定性
// 观察等待状态；仅用于低频生命周期操作，不在数据热路径。
type lifecycleGate struct {
	mu         sync.Mutex
	readers    int
	writer     bool
	writerWait bool
	changed    chan struct{}
}

func (g *lifecycleGate) waitLocked() <-chan struct{} {
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	return g.changed
}

func (g *lifecycleGate) notifyLocked() {
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

func (g *lifecycleGate) Lock() {
	for {
		g.mu.Lock()
		if !g.writer && g.readers == 0 {
			g.writer = true
			g.writerWait = false
			g.mu.Unlock()
			return
		}
		g.writerWait = true
		ch := g.waitLocked()
		g.mu.Unlock()
		<-ch
	}
}

func (g *lifecycleGate) Unlock() {
	g.mu.Lock()
	g.writer = false
	g.writerWait = false
	g.notifyLocked()
	g.mu.Unlock()
}

func (g *lifecycleGate) RLock() {
	for {
		g.mu.Lock()
		if !g.writer && !g.writerWait {
			g.readers++
			g.mu.Unlock()
			return
		}
		ch := g.waitLocked()
		g.mu.Unlock()
		<-ch
	}
}

func (g *lifecycleGate) RUnlock() {
	g.mu.Lock()
	g.readers--
	if g.readers == 0 {
		g.notifyLocked()
	}
	g.mu.Unlock()
}

// Runtime 是单个账号的运行时。
type Runtime struct {
	cfg Config

	// #764：runtimePrepareAttempt/runtimeStartAttempt 是生命周期并发协调状态，由 mu 保护。
	// Prepare 为 singleflight；Start 进行中时 Stop 通过 runtimeStartAttempt 请求取消并等待，
	// 避免 Stop 与阻塞/回放中的 Start 交错清理资源。
	runtimePrepareAttempt *runtimePrepareAttempt
	runtimeStartAttempt   *runtimeStartAttempt
	// lifecycleMu 串行化 Reload 与 Activate/Lifecycle.Stop，#764。
	lifecycleMu lifecycleGate

	mu sync.Mutex
	// lifetimeCtx 是运行期生命周期上下文：从 Start 调用方 ctx 派生但不继承
	// 其取消/超时（#267、#534），只有显式 Stop/Drain 完成才取消。Starter
	// outbox 与 Lifecycle.Activate 必须绑定它，而不是启动调用方 ctx。
	lifetimeCtx      context.Context
	lifetimeCancel   context.CancelFunc
	sourceHostCtx    context.Context
	sourceHostCancel context.CancelFunc
	// stopCtx 只用于中止可重试的阻塞操作（如 dedup claim 重试），在 Stop 开始
	// 时立即取消；Drain 不取消它，以便后端恢复后继续处理或重试（#534）。
	stopCtx      context.Context
	stopCancel   context.CancelFunc
	sourceCtx    context.Context
	sourceCancel context.CancelFunc
	chatCtx      context.Context
	chatCancel   context.CancelFunc
	chats        *ChatRunnerSet
	dispatch     chan dispatchItem
	dispatchWG   sync.WaitGroup
	// #638：per-chat admission 把满队列等待移出共享 dispatchLoop。
	admissionCtx     context.Context
	admissionCancel  context.CancelFunc
	admissionMu      sync.Mutex
	admissions       map[string]*chatAdmission
	admissionPending int
	admissionWaiting int
	admissionSpace   chan struct{}
	admissionWG      sync.WaitGroup
	wg               sync.WaitGroup
	epoch            atomic.Uint64
	fence            *LeaseFence
	ingested         atomic.Uint64
	dispatched       atomic.Uint64
	handled          atomic.Uint64
	handlerFails     atomic.Uint64
	effects          atomic.Uint64
	effectsReady     atomic.Bool
	// ownMu 线性化 Emit/commit 的所有权校验与 RevokeOwnership（#633）。
	ownMu           sync.RWMutex
	ownershipCtx    context.Context
	ownershipCancel context.CancelFunc
	// QoS 指标（#241/#533）：这里的计数器只累计 spool 后端配额背压（#351）；
	// 入口配额（Limiter）的拒绝/等待统一从 Limiter.Stats 合并到 QoSStatus，
	// 覆盖 runtime 拉取与 webhook 直接 append 两条入口且避免重复计数。
	throttled      atomic.Uint64
	throttledRate  atomic.Uint64
	throttledDaily atomic.Uint64
	interactive    atomic.Uint64
	bulk           atomic.Uint64
	queueAgeNanos  atomic.Int64
	queueWait      queueWaitHistogram
	// started/stopped/prepared/active 由 mu 保护；Start 调用方 ctx 不再绑定
	// source/chat 生命周期（#267）。
	started  bool
	stopped  bool
	prepared bool
	active   bool
	// stopDone/stopErr 是一次 Stop 清理的完成信号与共享结果（#571），由 mu 保护；
	// 并发 Stop 等待 stopDone 关闭后读取同一结果，不会提前返回 nil。
	stopDone chan struct{}
	stopErr  error
	// stopping 表示 Start 失败清理或 Stop 已开始，source 退出不算故障（#267）。
	stopping bool
	health   healthState
	// spoolQuotaBlocked 是当前因 spool 配额耗尽而阻塞的 source 派发数（#351）。
	spoolQuotaBlocked int
	// acker 是交互事件平台 ACK 的实现（#235）；nil 表示平台无需/不支持。
	acker transport.InteractionAcker
	// ackTimeoutCtx 构造单次 ACK 超时 context；测试可注入可控实现。
	ackTimeoutCtx func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// dedupRetryWait 等待 claim 重试退避；返回错误表示运行期生命周期结束（#534）。
	// 测试可注入可控屏障/虚拟时钟，生产默认使用 timer。
	dedupRetryWait func(context.Context, time.Duration) error
	// #759：本轮运行中 handler/emit 失败的 receipt；Drain orphan replay 跳过这些
	// 记录，避免把失败事件误当作 orphan 提交。
	failedMu       sync.Mutex
	failedReceipts map[transport.Receipt]struct{}

	// drainMu 串行化 Drain 调用，允许 ctx 超时后重试同一次 drain（#236）。
	drainMu sync.Mutex
	// drainStageHook 是测试观察 Drain 到达阶段边界的钩子；生产为 nil。
	drainStageHook func(stage string)
	// stopStageHook 是测试观察 Stop 到达阶段边界的钩子；生产为 nil（#571）。
	stopStageHook func(stage string)
	// drain 是 Runtime 独占的 drain 执行状态（单一 owner，#626）；AccountManager
	// 只通过不可变 DrainSnapshot 观察，不再复制/维护第二份 phase/时间/错误。
	drain drainState
	// dispatchClosed 记录 dispatch 是否已经关闭，Stop/Drain 重复关闭会 panic。
	dispatchClosed bool
}

// New 校验配置并创建 Runtime。
type runtimeHooks struct {
	ackTimeoutCtx  func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	dedupRetryWait func(context.Context, time.Duration) error
}

func New(cfg Config) (*Runtime, error) {
	return newRuntimeWithHooks(cfg, runtimeHooks{})
}

func newRuntimeWithHooks(cfg Config, hooks runtimeHooks) (*Runtime, error) {
	if err := cfg.Account.Validate(); err != nil {
		return nil, err
	}
	if cfg.Spool == nil {
		return nil, errors.New("runtime: spool is required")
	}
	if cfg.Codec == nil {
		return nil, errors.New("runtime: codec is required")
	}
	if cfg.Handler == nil {
		return nil, errors.New("runtime: handler is required")
	}
	if cfg.ClaimTTL <= 0 {
		cfg.ClaimTTL = 5 * time.Minute
	}
	if cfg.ChatWorkers <= 0 {
		cfg.ChatWorkers = 16
	}
	if cfg.ChatQueueSize <= 0 {
		cfg.ChatQueueSize = 64
	}
	if cfg.DispatchQueueSize <= 0 {
		cfg.DispatchQueueSize = 1024
	}
	if cfg.AckTimeout <= 0 {
		cfg.AckTimeout = 2 * time.Second
	}
	if cfg.ChatBatch <= 0 {
		cfg.ChatBatch = qos.DefaultDispatchBatch
	}
	if cfg.InteractiveWeight <= 0 {
		cfg.InteractiveWeight = qos.DefaultInteractiveWeight
	}
	if cfg.BulkWeight <= 0 {
		cfg.BulkWeight = qos.DefaultBulkWeight
	}
	cfg.Primitives = clock.Normalize(cfg.Primitives)
	if cfg.QuotaClassifier == nil {
		cfg.QuotaClassifier = DefaultSpoolQuotaClassifier
	}
	if cfg.QuotaMode == "" {
		cfg.QuotaMode = qos.OverQuotaWait
	}
	if !cfg.QuotaMode.Valid() {
		return nil, fmt.Errorf("runtime: invalid quota mode %q", cfg.QuotaMode)
	}
	// #533：reject/wait 两种模式都把配额检查放到 spool.Append 之前
	// （GuardedSpool），让 runtime 与直接 append 的 webhook 适配器共享同一
	// 配额检查点和 503/阻塞语义；GuardWithMode 对同 limiter/account/mode
	// 幂等，app 预先包装的 spool 不会二次扣配额。
	cfg.Spool = qos.GuardWithMode(cfg.Spool, cfg.Quota, cfg.Account, cfg.QuotaMode)
	ackTimeoutCtx := hooks.ackTimeoutCtx
	if ackTimeoutCtx == nil {
		ackTimeoutCtx = context.WithTimeout
	}
	dedupRetryWait := hooks.dedupRetryWait
	if dedupRetryWait == nil {
		dedupRetryWait = waitDedupClaimRetry
	}
	fence := cfg.Fence
	if fence == nil {
		fence = NewLeaseFence()
		fence.SetLease("local", cfg.Epoch)
	}
	r := &Runtime{
		cfg:            cfg,
		acker:          resolveInteractionAcker(cfg),
		ackTimeoutCtx:  ackTimeoutCtx,
		dedupRetryWait: dedupRetryWait,
		fence:          fence,
	}
	r.ownershipCtx, r.ownershipCancel = context.WithCancel(context.Background())
	r.epoch.Store(cfg.Epoch)
	return r, nil
}

// Fence 返回本运行时的 lease fencing 视图。
func (r *Runtime) Fence() *LeaseFence {
	if r == nil {
		return nil
	}
	return r.fence
}

// RevokeOwnership 在 lease 丢失/self-fence/drain 后立即撤销所有权视图（#431/#633）。
//
// 除翻转 fence 外，同时禁用效果通道、取消在途 handler 上下文，使旧 owner
// 即使在慢 handler 排空窗口内也不能继续 Emit 或提交 spool。
func (r *Runtime) RevokeOwnership() {
	if r == nil {
		return
	}
	// 先取消在途 handler/派发上下文，避免持锁等待阻塞中的 Emit/Sink（#633）。
	r.ownMu.RLock()
	cancel := r.ownershipCancel
	r.ownMu.RUnlock()
	if cancel != nil {
		cancel()
	}
	r.ownMu.Lock()
	if r.fence != nil {
		r.fence.SetOwned(false)
	}
	r.effectsReady.Store(false)
	r.ownMu.Unlock()
}

// ownershipHeldLocked 报告当前是否仍持有有效所有权；调用方持 ownMu。
func (r *Runtime) ownershipHeldLocked() bool {
	if r.fence == nil {
		return true
	}
	return r.fence.Owned() && r.fence.Epoch() == r.epoch.Load()
}

// ownershipHeldFor 校验给定 dispatch epoch 仍然有效（#633）。
func (r *Runtime) ownershipHeldFor(epoch uint64) bool {
	r.ownMu.RLock()
	defer r.ownMu.RUnlock()
	return r.ownershipHeldLocked() && r.epoch.Load() == epoch
}

// dispatchEpochKey 把派发时的 lease epoch 绑定到 handler/commit 上下文。
type dispatchEpochKey struct{}

func withDispatchEpoch(ctx context.Context, epoch uint64) context.Context {
	return context.WithValue(ctx, dispatchEpochKey{}, epoch)
}

func dispatchEpochFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	epoch, ok := ctx.Value(dispatchEpochKey{}).(uint64)
	return epoch, ok
}

// dispatchReceiptKey 绑定 spool 持久化记录的真实 receipt，供成功提交使用。
//
// #733：Event.DedupKey 可能与 delivery Receipt 不同；Commit 必须使用 stored receipt，
// 否则 Memory/WAL 返回 ErrNotFound、Redis Stream 静默 no-op。
type dispatchReceiptKey struct{}

func withDispatchReceipt(ctx context.Context, receipt transport.Receipt) context.Context {
	return context.WithValue(ctx, dispatchReceiptKey{}, receipt)
}

func dispatchReceiptFromContext(ctx context.Context) (transport.Receipt, bool) {
	if ctx == nil {
		return "", false
	}
	receipt, ok := ctx.Value(dispatchReceiptKey{}).(transport.Receipt)
	return receipt, ok
}

// dispatchDedupClaimKey 绑定 worker-side dedup claim key，供 handler 成功/失败时
// 更新 claim 终态（#886）；值在 dispatchOne 取得 claim 后写入，随 handler 上下文传播。
type dispatchDedupClaimKey struct{}

func withDispatchDedupClaimKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, dispatchDedupClaimKey{}, key)
}

func dispatchDedupClaimKeyFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	key, ok := ctx.Value(dispatchDedupClaimKey{}).(string)
	return key, ok
}

// resolveInteractionAcker 返回交互平台 ACK 的实现。
//
// 显式配置优先；否则按 Sources 顺序发现，最后尝试 Codec（嵌入式场景常把
// 适配器同时当作 Codec）。适配器不实现 transport.InteractionAcker 时返回 nil。
func resolveInteractionAcker(cfg Config) transport.InteractionAcker {
	if cfg.InteractionAcker != nil {
		return cfg.InteractionAcker
	}
	for _, src := range cfg.Sources {
		if acker, ok := src.(transport.InteractionAcker); ok {
			return acker
		}
	}
	if acker, ok := cfg.Codec.(transport.InteractionAcker); ok {
		return acker
	}
	return nil
}

// Account 返回账号标识。
func (r *Runtime) Account() identity.AccountRef { return r.cfg.Account }

// SetEpoch 在 Start 之前设置当前 lease fencing epoch。
func (r *Runtime) SetEpoch(epoch uint64) {
	r.ownMu.Lock()
	r.epoch.Store(epoch)
	if r.fence != nil {
		r.fence.SetEpoch(epoch)
	}
	r.ownMu.Unlock()
	if s, ok := r.cfg.Outbox.(effect.EpochSetter); ok {
		s.SetEpoch(epoch)
	}
}

// SetLease 在获取/接管账号租约后设置 owner/epoch 并把所有权标记为有效。
func (r *Runtime) SetLease(owner string, epoch uint64) {
	r.ownMu.Lock()
	r.epoch.Store(epoch)
	if r.fence != nil {
		r.fence.SetLease(owner, epoch)
	}
	r.ownMu.Unlock()
	if s, ok := r.cfg.Outbox.(effect.EpochSetter); ok {
		s.SetEpoch(epoch)
	}
}

// Epoch 返回当前 fencing epoch。
func (r *Runtime) Epoch() uint64 { return r.epoch.Load() }

// SpoolStats 返回 spool 计数快照；实现 PendingCounter 的后端使用权威 pending（#636）。
func (r *Runtime) SpoolStats() spool.Stats {
	if r.cfg.Spool == nil {
		return spool.Stats{}
	}
	st := r.cfg.Spool.Stats()
	if counter, ok := r.cfg.Spool.(spool.PendingCounter); ok {
		ctx, cancel := context.WithTimeout(context.Background(), spoolPendingQueryTimeout)
		n, err := counter.PendingCount(ctx)
		cancel()
		if err == nil {
			st.Pending = n
		}
	}
	return st
}

// recordQuotaReason 累计 spool 后端配额背压指标（#351）。
//
// 入口配额拒绝/等待由 Limiter.Stats 记录，QoSStatus 会合并它。
func (r *Runtime) recordQuotaReason(reason qos.Reason) {
	r.throttled.Add(1)
	switch reason {
	case qos.ReasonDailyQuota:
		r.throttledDaily.Add(1)
	default:
		r.throttledRate.Add(1)
	}
}

// observeQueueAge 记录一条事件从 spool 到 handler 的等待时长。
func (r *Runtime) observeQueueAge(d transport.Delivery) {
	if d.ReceivedAt.IsZero() {
		return
	}
	age := max(time.Since(d.ReceivedAt), 0)
	r.queueAgeNanos.Store(int64(age))
	r.queueWait.observe(age)
}

// QoSStatus 返回账号级 QoS 快照（#241）。
func (r *Runtime) QoSStatus() QoSStatus {
	// spool 后端配额背压（#351）与入口 Limiter 统计合并；入口计数以
	// Limiter.Stats 为唯一来源，webhook 直接 append 被拒绝也会进入指标。
	throttled := r.throttled.Load()
	rate := r.throttledRate.Load()
	daily := r.throttledDaily.Load()
	st := QoSStatus{
		OverQuota:             r.cfg.QuotaMode,
		QueueAgeSeconds:       float64(r.queueAgeNanos.Load()) / float64(time.Second),
		InteractiveDispatched: r.interactive.Load(),
		BulkDispatched:        r.bulk.Load(),
	}
	if r.cfg.Quota != nil {
		stats := r.cfg.Quota.Stats(r.cfg.Account)
		st.QuotaEnabled = stats.PerSecond > 0 || stats.DailyQuota > 0
		st.PerSecond = stats.PerSecond
		st.Burst = stats.Burst
		st.DailyQuota = stats.DailyQuota
		st.DailyUsed = stats.DailyUsed
		st.Tokens = stats.Tokens
		throttled += stats.Throttled
		rate += stats.ByReason[qos.ReasonRate]
		daily += stats.ByReason[qos.ReasonDailyQuota]
	}
	st.Throttled = throttled
	if rate > 0 || daily > 0 {
		st.ThrottledByReason = make(map[string]uint64, 2)
		if rate > 0 {
			st.ThrottledByReason[string(qos.ReasonRate)] = rate
		}
		if daily > 0 {
			st.ThrottledByReason[string(qos.ReasonDailyQuota)] = daily
		}
	}
	st.QueueWaitCount, st.QueueWaitSumSeconds, st.QueueWaitBuckets = r.queueWait.snapshot()
	st.AdmissionPending = r.AdmissionPending()
	st.AdmissionWaitingChats = r.AdmissionWaitingChats()
	return st
}

// Stats 返回事件生命周期计数快照。
func (r *Runtime) Stats() Stats {
	return Stats{
		Ingested:      r.ingested.Load(),
		Dispatched:    r.dispatched.Load(),
		Handled:       r.handled.Load(),
		HandlerErrors: r.handlerFails.Load(),
		Effects:       r.effects.Load(),
	}
}

// ExpiredReplies 返回 outbox 中因被动回复窗口过期而终止的效果数。
func (r *Runtime) ExpiredReplies() uint64 {
	if reporter, ok := r.cfg.Outbox.(effect.ExpiredReporter); ok {
		return reporter.ExpiredReplies()
	}
	return 0
}

// ShardStatus 是平台 source 的分片视图。
type ShardStatus struct {
	ID        int  `json:"id"`
	Total     int  `json:"total"`
	Supported bool `json:"supported"`
}

// Shard 返回第一个 source 的分片信息；OneBot 等平台不支持时为 supported=false。
func (r *Runtime) Shard() ShardStatus {
	if len(r.cfg.Sources) == 0 || r.cfg.Sources[0] == nil {
		return ShardStatus{}
	}
	id, total, ok := r.cfg.Sources[0].Shard()
	return ShardStatus{ID: id, Total: total, Supported: ok}
}

// Dependencies 返回插件跨 scope 依赖的 generation 快照。
func (r *Runtime) Dependencies() []DependencyStatus {
	if r.cfg.Dependencies == nil {
		return nil
	}
	return r.cfg.Dependencies()
}

// Stale 报告是否存在已过期的跨 scope 依赖。
func (r *Runtime) Stale() bool {
	for _, dep := range r.Dependencies() {
		if dep.Stale {
			return true
		}
	}
	return false
}

// ReplyPolicy 返回当前被动回复过期策略。
func (r *Runtime) ReplyPolicy() effect.ReplyPolicy {
	if r.cfg.ReplyPolicy == "" {
		return effect.ReplyPolicyFail
	}
	return r.cfg.ReplyPolicy
}

// Active 报告运行时当前是否处于 active 状态（已启动且未停止/未进入 drain）。
func (r *Runtime) Active() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.started && !r.stopped && r.active
}

// Ready 报告运行时是否已启动、未停止且入口健康（#267）。
// 适配器通过 LastError/LastErrorAt 或 GatewayHealthy 暴露的入口故障同样
// 会使 Ready 为 false，恢复后自动回到 true。
func (r *Runtime) Ready() bool {
	return r.Health().Ready
}

// readyLocked 报告运行时是否就绪；调用方必须持有 r.mu。
func (r *Runtime) readyLocked() bool {
	return r.started && !r.stopped && r.active && r.health.reason == ""
}

// sourceHealthReporter 是 Source 可选实现的入口健康信号（#267）。
//
// Telegram 的 LastError/LastErrorAt、WeChat 的踢下线错误共享同一语义：
// 非 nil 表示最近一次平台入口错误尚未恢复。Runtime 在 Ready()/Health()
// 中实时读取，适配器成功拉取/重连后自动恢复，不需要重启 runtime。
type sourceHealthReporter interface {
	LastError() error
	LastErrorAt() time.Time
}

// sourceGatewayHealthReporter 是 WS gateway 适配器额外暴露的健康信号（#267）。
type sourceGatewayHealthReporter interface {
	GatewayHealthy() bool
	LastGatewayError() error
	LastGatewayErrorAt() time.Time
}

// sourceHealth 返回单个 source 当前的健康状态；健康时 unhealthy=false。
func sourceHealth(src transport.Source) (reason, lastError string, at time.Time, unhealthy bool) {
	if gw, ok := src.(sourceGatewayHealthReporter); ok && !gw.GatewayHealthy() {
		at = gw.LastGatewayErrorAt()
		if err := gw.LastGatewayError(); err != nil {
			return "source gateway unhealthy", err.Error(), at, true
		}
		return "source gateway unhealthy", "", at, true
	}
	if rep, ok := src.(sourceHealthReporter); ok {
		if err := rep.LastError(); err != nil {
			return "source unhealthy", err.Error(), rep.LastErrorAt(), true
		}
	}
	return "", "", time.Time{}, false
}

// Health 返回就绪诊断快照；runtime 内部故障（source Recv 错误、source
// 连接失败、spool 配额背压）或适配器暴露的入口/gateway 故障都会使
// Ready=false，并带原因、最后错误与发生时间（#267）。适配器恢复后自动
// 清除其错误；Start 调用方 ctx 取消不会停止运行期入口，因此不算故障。
func (r *Runtime) Health() Health {
	r.mu.Lock()
	h := Health{
		Ready:        r.readyLocked(),
		Reason:       r.health.reason,
		LastError:    r.health.lastError,
		LastErrorAt:  r.health.lastErrorAt,
		SourceErrors: r.health.failures,
	}
	active := r.started && !r.stopped && r.active
	sources := r.cfg.Sources
	r.mu.Unlock()
	if !active {
		return h
	}
	for _, src := range sources {
		if src == nil {
			continue
		}
		reason, lastErr, at, unhealthy := sourceHealth(src)
		if !unhealthy {
			continue
		}
		h.Ready = false
		if h.Reason == "" {
			h.Reason = reason
		}
		if h.LastError == "" {
			h.LastError = lastErr
		}
		if !at.IsZero() && (h.LastErrorAt.IsZero() || at.After(h.LastErrorAt)) {
			h.LastErrorAt = at
		}
	}
	return h
}

// isSpoolQuotaError 报告 spool 后端配额耗尽错误（#351）。
func (r *Runtime) isSpoolQuotaError(err error) bool {
	if r != nil && r.cfg.QuotaClassifier != nil {
		return r.cfg.QuotaClassifier(err)
	}
	return DefaultSpoolQuotaClassifier(err)
}

// markSpoolQuotaBlocked 标记 spool 配额背压并使 Ready() 变为 false（#351）。
// 多个 source 同时阻塞时只保留一个健康原因，返回是否由本次调用完成标记。
func (r *Runtime) markSpoolQuotaBlocked(err error) bool {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return false
	}
	r.spoolQuotaBlocked++
	first := r.spoolQuotaBlocked == 1
	if first {
		r.health.reason = spoolQuotaHealthReason
		if err != nil {
			r.health.lastError = err.Error()
		}
		r.health.lastErrorAt = r.cfg.Primitives.Now()
		r.health.failures++
	} else if err != nil {
		r.health.lastError = err.Error()
	}
	r.mu.Unlock()
	if first {
		r.report(fmt.Errorf("runtime: spool append quota: %w", err))
	}
	return true
}

// clearSpoolQuotaBlocked 在配额恢复（或背压等待结束）后恢复健康状态（#351）。
func (r *Runtime) clearSpoolQuotaBlocked() {
	r.mu.Lock()
	if r.spoolQuotaBlocked > 0 {
		r.spoolQuotaBlocked--
	}
	if r.spoolQuotaBlocked == 0 && r.health.reason == spoolQuotaHealthReason {
		r.health.reason = ""
		r.health.lastError = ""
	}
	r.mu.Unlock()
}

// appendWithSpoolQuotaBackpressure 在 spool 配额耗尽时阻塞重试当前 delivery，
// 不把推送型入口（Nack 为 no-op）的事件静默丢弃；等待期间 Ready() 为 false（#351）。
func (r *Runtime) appendWithSpoolQuotaBackpressure(ctx, spanCtx context.Context, d transport.Delivery) (spool.Stored, error) {
	stored, err := r.cfg.Spool.Append(spanCtx, d)
	if err == nil || !r.isSpoolQuotaError(err) {
		return stored, err
	}
	// 按 delivery 计数一次配额背压，并让 readiness 反映当前不可接收入口的状态。
	r.recordQuotaReason(qos.ReasonRate)
	if marked := r.markSpoolQuotaBlocked(err); marked {
		defer r.clearSpoolQuotaBlocked()
	}
	delay := spoolQuotaBackoffMin
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return spool.Stored{}, ctx.Err()
		case <-timer.C:
		}
		stored, err = r.cfg.Spool.Append(spanCtx, d)
		if err == nil || !r.isSpoolQuotaError(err) {
			return stored, err
		}
		if delay < spoolQuotaBackoffMax {
			delay *= 2
			if delay > spoolQuotaBackoffMax {
				delay = spoolQuotaBackoffMax
			}
		}
	}
}

// markUnhealthy 记录入口故障并上报；已停止时忽略，避免 shutdown 噪声（#267）。
func (r *Runtime) markUnhealthy(reason string, err error) {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.health.reason = reason
	if err != nil {
		r.health.lastError = err.Error()
	}
	r.health.lastErrorAt = r.cfg.Primitives.Now()
	r.health.failures++
	r.mu.Unlock()
	r.report(err)
}

// stopping 报告 source 退出是否来自正常 Stop/Drain/Start 清理（#267、#236）。
func (r *Runtime) isStopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped || r.stopping || !r.started || r.drain.phase == DrainPhaseDraining || r.drain.phase == DrainPhaseDrained
}

// Prepare 只构造插件/校验资源，不连接 source、不启动 outbox worker、不发消息。
func (r *Runtime) Prepare(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if r.started || r.stopped {
		r.mu.Unlock()
		return errors.New("runtime: cannot prepare after start/stop")
	}
	if r.prepared {
		r.mu.Unlock()
		return nil
	}
	// #764：Prepare singleflight；并发调用等待同一次 Lifecycle.Prepare 的结果，
	// 不会在准备完成前观察到 prepared=true。
	if att := r.runtimePrepareAttempt; att != nil {
		done := att.done
		r.mu.Unlock()
		select {
		case <-done:
			r.mu.Lock()
			err := att.err
			r.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	prepCtx, prepCancel := context.WithCancel(ctx)
	att := &runtimePrepareAttempt{done: make(chan struct{}), cancel: prepCancel}
	r.runtimePrepareAttempt = att
	r.mu.Unlock()

	var err error
	if r.cfg.Lifecycle != nil {
		r.lifecycleMu.Lock()
		err = r.cfg.Lifecycle.Prepare(prepCtx)
		if err != nil {
			_ = r.cfg.Lifecycle.Stop(context.Background())
			err = fmt.Errorf("runtime: prepare lifecycle: %w", err)
		}
		r.lifecycleMu.Unlock()
	}
	prepCancel()
	r.mu.Lock()
	if err == nil {
		r.prepared = true
	}
	att.err = err
	if r.runtimePrepareAttempt == att {
		r.runtimePrepareAttempt = nil
	}
	close(att.done)
	r.mu.Unlock()
	return err
}

// Prepared 报告 Prepare 是否已完成。
func (r *Runtime) Prepared() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.prepared
}

// Start 先连接 source（不启动读取循环），再 replay 未提交记录，最后开始消费。
//
// 这样 replay 产生的效果可以走已建立的发送连接，同时避免 replay 与新事件
// 在 chat 队列中乱序。
func (r *Runtime) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if r.runtimeStartAttempt != nil || r.started {
		r.mu.Unlock()
		return errors.New("runtime: already started")
	}
	if r.stopped {
		r.mu.Unlock()
		return errors.New("runtime: already stopped")
	}
	attempt := &runtimeStartAttempt{done: make(chan struct{})}
	attemptCtx, attemptCancel := context.WithCancel(ctx)
	attempt.cancel = attemptCancel
	r.runtimeStartAttempt = attempt
	r.mu.Unlock()

	defer func() {
		attemptCancel()
		r.mu.Lock()
		if r.runtimeStartAttempt == attempt {
			r.runtimeStartAttempt = nil
		}
		r.mu.Unlock()
		close(attempt.done)
	}()
	aborted := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return attempt.stopRequested || r.stopped
	}

	if err := r.Prepare(attemptCtx); err != nil {
		if aborted() {
			return ErrClosed
		}
		return err
	}
	// Stop 可能在 Prepare 期间到达：尚未连接任何资源，只需停止已准备的 lifecycle。
	if aborted() {
		r.stopPreparedOnAbort()
		return ErrClosed
	}

	r.mu.Lock()
	if attempt.stopRequested || r.stopped {
		r.mu.Unlock()
		r.stopPreparedOnAbort()
		return ErrClosed
	}
	r.started = true
	r.health = healthState{}
	r.stopping = false
	r.drain.resetForStart()
	r.dispatchClosed = false
	r.failedMu.Lock()
	clear(r.failedReceipts)
	r.failedMu.Unlock()
	// #267/#534：运行期 source/dispatch/chat、outbox Starter 与 lifecycle Active
	// 使用独立于 Start 调用方 ctx 的生命周期：调用方取消启动 ctx 不会停止入口、
	// 队列或 outbox worker；只有显式 Stop（或 Drain 完成）才取消 runtime lifetime。
	lifetime := context.WithoutCancel(ctx)
	// sourceHost 仅由显式 Stop/启动失败清理取消，使已连接 source（监听器/连接）
	// 在 Drain 完成取消 lifetimeCtx 后仍可由平台句柄管理到 Stop（#533/#534）。
	r.sourceHostCtx, r.sourceHostCancel = context.WithCancel(lifetime)
	r.lifetimeCtx, r.lifetimeCancel = context.WithCancel(lifetime)
	r.stopCtx, r.stopCancel = context.WithCancel(r.lifetimeCtx)
	r.sourceCtx, r.sourceCancel = context.WithCancel(r.lifetimeCtx)
	r.chatCtx, r.chatCancel = context.WithCancel(engine.WithEmitter(r.lifetimeCtx, r))
	lifetimeCtx := r.lifetimeCtx
	r.dispatch = make(chan dispatchItem, r.cfg.DispatchQueueSize)
	r.chats = NewChatRunnerSetWithOptions(r.chatCtx, r.wrapHandler(), ChatRunnerOptions{
		Workers:           r.cfg.ChatWorkers,
		QueueSize:         r.cfg.ChatQueueSize,
		MaxBatch:          r.cfg.ChatBatch,
		InteractiveWeight: r.cfg.InteractiveWeight,
		BulkWeight:        r.cfg.BulkWeight,
	}, r.cfg.OnError)
	r.initAdmissionLocked()
	sourceCtx := r.sourceCtx
	r.dispatchWG.Add(1)
	go r.dispatchLoop(sourceCtx)
	r.mu.Unlock()

	if err := attemptCtx.Err(); err != nil {
		if aborted() {
			r.cleanupStart()
			return ErrClosed
		}
		r.cleanupStart()
		return fmt.Errorf("runtime: start context: %w", err)
	}
	// #637：启动期间 attemptCtx 取消必须能中止阻塞的 source.Connect；但启动
	// 成功后 source 生命周期必须与启动调用 ctx 解耦（#534），否则 startOne
	// 返回后取消 attemptCtx 会立刻关闭刚建立的监听/连接（#630）。
	connectCtx, connectCancel := context.WithCancel(r.sourceHostCtx)
	stopConnectWatch := context.AfterFunc(attemptCtx, connectCancel)
	connectActive := true
	defer func() {
		if connectActive {
			stopConnectWatch()
			connectCancel()
		}
	}()
	for _, src := range r.cfg.Sources {
		if aborted() {
			r.cleanupStart()
			return ErrClosed
		}
		if err := src.Connect(connectCtx); err != nil {
			connectErr := fmt.Errorf("runtime: connect source: %w", err)
			if aborted() {
				r.cleanupStart()
				return ErrClosed
			}
			// #267：连接失败也要留下健康诊断，避免运行时静默不可用。
			r.markUnhealthy("source connect error", connectErr)
			r.cleanupStart()
			return connectErr
		}
	}
	if !stopConnectWatch() {
		if aborted() {
			r.cleanupStart()
			return ErrClosed
		}
		if err := attemptCtx.Err(); err != nil {
			r.cleanupStart()
			return fmt.Errorf("runtime: start context: %w", err)
		}
	}
	connectActive = false
	if aborted() {
		r.cleanupStart()
		return ErrClosed
	}

	// outbox 可能重放旧效果，必须在 source 连接建立之后启动。
	if starter, ok := r.cfg.Outbox.(effect.Starter); ok {
		if setter, ok := r.cfg.Outbox.(effect.EpochSetter); ok {
			setter.SetEpoch(r.Epoch())
		}
		if err := starter.Start(lifetimeCtx); err != nil {
			if aborted() {
				r.cleanupStart()
				return ErrClosed
			}
			r.cleanupStart()
			return fmt.Errorf("runtime: start outbox: %w", err)
		}
	}
	if aborted() {
		r.cleanupStart()
		return ErrClosed
	}
	r.effectsReady.Store(true)
	if r.cfg.Lifecycle != nil {
		// #764：Activate 与 Reload/Stop 串行化；Stop 已请求时不再激活。
		r.lifecycleMu.Lock()
		if aborted() {
			r.lifecycleMu.Unlock()
			r.cleanupStart()
			return ErrClosed
		}
		activateErr := r.cfg.Lifecycle.Activate(lifetimeCtx)
		r.lifecycleMu.Unlock()
		if activateErr != nil {
			if aborted() {
				r.cleanupStart()
				return ErrClosed
			}
			r.cleanupStart()
			return fmt.Errorf("runtime: activate lifecycle: %w", activateErr)
		}
	}
	if aborted() {
		r.cleanupStart()
		return ErrClosed
	}

	if r.replayEnabled() {
		if err := r.replay(attemptCtx); err != nil {
			if aborted() {
				r.cleanupStart()
				return ErrClosed
			}
			r.cleanupStart()
			return err
		}
	}
	if aborted() {
		r.cleanupStart()
		return ErrClosed
	}

	r.mu.Lock()
	// 最后一次提交检查：Stop 在 r.mu 下设置 stopRequested；若先于此处则中止，
	// 若晚于此处则会等待 attempt.done 后走正常 Stop 停止已启动实例。
	if attempt.stopRequested || r.stopped {
		r.mu.Unlock()
		r.cleanupStart()
		return ErrClosed
	}
	for range r.cfg.Sources {
		r.wg.Add(1)
	}
	r.active = true
	r.mu.Unlock()
	for _, src := range r.cfg.Sources {
		go r.runSource(sourceCtx, src)
	}
	return nil
}

// stopPreparedOnAbort 在 Start 尚未连接 source/启动 outbox 前被 Stop 中止时，
// 仅关闭已经成功 Prepare 的 lifecycle（#764）。
func (r *Runtime) stopPreparedOnAbort() {
	r.mu.Lock()
	prepared := r.prepared
	r.prepared = false
	r.mu.Unlock()
	if !prepared || r.cfg.Lifecycle == nil {
		return
	}
	r.lifecycleMu.Lock()
	_ = r.cfg.Lifecycle.Stop(context.Background())
	r.lifecycleMu.Unlock()
}

func (r *Runtime) cleanupStart() {
	r.mu.Lock()
	r.stopping = true
	prepared := r.prepared
	r.prepared = false
	lifetimeCancel := r.lifetimeCancel
	sourceHostCancel := r.sourceHostCancel
	stopCancel := r.stopCancel
	admissionCancel := r.admissionCancel
	r.mu.Unlock()
	if admissionCancel != nil {
		admissionCancel()
	}
	if stopCancel != nil {
		stopCancel()
	}
	if sourceHostCancel != nil {
		sourceHostCancel()
	}
	sourcesDone := r.stopSources()
	r.mu.Lock()
	var dispatch chan dispatchItem
	if sourcesDone {
		dispatch = r.closeDispatchLocked()
	}
	r.mu.Unlock()
	if dispatch != nil {
		close(dispatch)
		// source 未退出时不能关闭 dispatch（否则 runSource 发送会 panic）；
		// 此时保留协程等待下一次 Stop/进程退出。
		r.dispatchWG.Wait()
	}
	r.admissionWG.Wait()
	if r.chats != nil {
		_ = r.chats.Close(context.Background())
	}
	// chat 队列排空后才禁用效果，保证残余 handler 的 Emit 不会静默失败（#262）。
	r.effectsReady.Store(false)
	if lifetimeCancel != nil {
		lifetimeCancel()
	}
	if r.chatCancel != nil {
		r.chatCancel()
	}
	for _, src := range r.cfg.Sources {
		_ = src.Close(context.Background())
	}
	if r.cfg.CloseOutbox && r.cfg.Outbox != nil {
		_ = r.cfg.Outbox.Close(context.Background())
	}
	if prepared && r.cfg.Lifecycle != nil {
		r.lifecycleMu.Lock()
		_ = r.cfg.Lifecycle.Stop(context.Background())
		r.lifecycleMu.Unlock()
	}
	if r.cfg.OnStop != nil {
		_ = r.cfg.OnStop(context.Background())
	}
	r.mu.Lock()
	r.started = false
	r.prepared = false
	r.active = false
	r.stopping = false
	r.drain.phase = ""
	if att := r.runtimeStartAttempt; att != nil && att.stopRequested {
		// Stop 已请求中止启动：至此启动清理完成，实例进入终态 stopped，
		// 后续 Stop 返回同一结果，Start 拒绝。
		r.stopped = true
		r.drain.phase = DrainPhaseStopped
		if r.stopDone == nil {
			r.stopErr = nil
			done := make(chan struct{})
			r.stopDone = done
			close(done)
		}
	}
	r.mu.Unlock()
	r.RevokeOwnership()
}

func (r *Runtime) replayEnabled() bool {
	return r.cfg.ReplayOnStart == nil || *r.cfg.ReplayOnStart
}

func (r *Runtime) replay(ctx context.Context) error {
	ch, err := r.cfg.Spool.Replay(ctx)
	if err != nil {
		return fmt.Errorf("runtime: replay: %w", err)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-ch:
			if !ok {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case r.dispatch <- dispatchItem{ctx: ctx, delivery: d, stored: spool.Stored{Receipt: d.Receipt, Seq: d.Seq, Pos: d.Pos}}:
			}
		}
	}
}

// Emit 把效果交给 outbox；没有 outbox 时退化为直接 Sink.Send。
func (r *Runtime) Emit(ctx context.Context, e effect.Effect) error {
	if !r.effectsReady.Load() {
		return ErrNotActive
	}
	// #183：Markdown 是平台相关渲染。这里在入队前给发送效果补一份纯文本
	// 投影到 Segments，让不认识 Markdown 的适配器自然降级；认识 Markdown 的
	// 适配器（QQ、Discord 等）仍优先使用 Markdown，不会重复正文。
	if e.Action == effect.ActionSend {
		// #238：先把本地媒体写入内容寻址缓存并补 MediaHash；缓存失败只上报，
		// 不阻断发送。effect/outbox 仍然只有 hash/URL/路径，不含媒体字节。
		if r.cfg.MediaPreparer != nil {
			prepared, prepErr := r.cfg.MediaPreparer.PrepareEffect(ctx, e)
			if prepErr != nil {
				r.report(fmt.Errorf("runtime: media prepare: %w", prepErr))
			}
			e = prepared
		} else if r.cfg.Media != nil {
			prepared, prepErr := media.PrepareEffect(ctx, r.cfg.Media, e)
			if prepErr != nil {
				r.report(fmt.Errorf("runtime: media prepare: %w", prepErr))
			}
			e = prepared
		}
		e.Message = e.Message.WithTextFallback()
	}
	r.ownMu.RLock()
	defer r.ownMu.RUnlock()
	// #633：所有权撤销后旧 handler 的输出必须立即被 fence，不能等到 Stop 完成。
	if !r.effectsReady.Load() || !r.ownershipHeldLocked() {
		return ErrNotActive
	}
	currentEpoch := r.epoch.Load()
	if expected, ok := dispatchEpochFromContext(ctx); ok && expected != currentEpoch {
		return ErrNotActive
	}
	if e.Epoch != 0 && e.Epoch != currentEpoch {
		return ErrNotActive
	}
	e.Epoch = currentEpoch
	ctx, span := observability.StartEffectOp(ctx, "effect.emit", e,
		attribute.String("account.key", r.cfg.Account.Key()))
	defer span.End()
	var err error
	if r.cfg.Outbox != nil {
		err = r.cfg.Outbox.Enqueue(ctx, e)
	} else {
		if r.cfg.Sink == nil {
			err = errors.New("runtime: sink is not configured")
		} else {
			var cmd transport.RawCommand
			// #184：不支持流式的平台只发送 Final 分片；非 Final 分片按成功丢弃。
			e, ok := transport.StreamFallback(transport.CapabilitiesOf(r.cfg.Sink), e)
			if !ok {
				err = nil
			} else {
				cmd, err = r.cfg.Codec.Encode(e)
				if err == nil {
					_, err = r.cfg.Sink.Send(ctx, cmd)
				}
			}
		}
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "emit")
		return err
	}
	r.effects.Add(1)
	return nil
}

// Stop 停止 source、排空 dispatch/chat 队列并关闭连接。
//
// #262：效果通道必须保持可用直到 chat 队列真正排空，否则 shutdown 期间
// 已排队事件产生的回复会被 ErrNotActive 丢弃，却仍然提交 spool。
//
// #571：Stop 是一次共享清理（singleflight）。首个调用者启动清理并等待完成；
// 并发调用者不会在 stopped=true 后提前返回 nil，而是等待同一完成信号并观察
// 相同结果。每个调用者的 ctx 只限制其等待时间：ctx 取消/超时返回对应错误，
// 但不会中止正在进行的共享清理；清理完成后重复 Stop 返回该次清理的最终结果。
func (r *Runtime) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// #764：若 Start 正在进行，Stop 在其 runtimeStartAttempt 上登记取消并等待启动侧完成
	// 清理/提交，再在线性化后的状态上执行正常停止；不会与 Start 交错关闭 dispatch。
	waitedStart := false
	for {
		r.mu.Lock()
		if r.stopped {
			done := r.stopDone
			if done == nil {
				r.mu.Unlock()
				return nil
			}
			r.mu.Unlock()
			return r.waitStop(ctx, done)
		}
		if att := r.runtimeStartAttempt; att != nil {
			att.stopRequested = true
			cancel := att.cancel
			lifetimeCancel := r.lifetimeCancel
			sourceHostCancel := r.sourceHostCancel
			stopCancel := r.stopCancel
			sourceCancel := r.sourceCancel
			chatCancel := r.chatCancel
			admissionCancel := r.admissionCancel
			done := att.done
			r.mu.Unlock()
			waitedStart = true
			if cancel != nil {
				cancel()
			}
			if admissionCancel != nil {
				admissionCancel()
			}
			if stopCancel != nil {
				stopCancel()
			}
			if sourceCancel != nil {
				sourceCancel()
			}
			if chatCancel != nil {
				chatCancel()
			}
			if lifetimeCancel != nil {
				lifetimeCancel()
			}
			if sourceHostCancel != nil {
				sourceHostCancel()
			}
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if !r.started {
			if att := r.runtimePrepareAttempt; att != nil {
				cancel := att.cancel
				done := att.done
				r.mu.Unlock()
				if cancel != nil {
					cancel()
				}
				select {
				case <-done:
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if !r.prepared {
				if waitedStart {
					// Start 已中止/失败退出：Stop 作为线性化后的终态操作，
					// 标记 stopped 并返回 nil（资源已由启动侧清理一次）。
					r.stopped = true
					r.stopping = false
					r.stopErr = nil
					r.drain.phase = DrainPhaseStopped
					done := make(chan struct{})
					r.stopDone = done
					close(done)
					r.mu.Unlock()
					return nil
				}
				r.mu.Unlock()
				return nil
			}
			done := make(chan struct{})
			r.stopDone = done
			r.stopped = true
			r.prepared = false
			r.drain.phase = DrainPhaseStopped
			r.mu.Unlock()
			go func() {
				err := r.stopPrepared(context.WithoutCancel(ctx))
				r.finishStop(done, err)
			}()
			return r.waitStop(ctx, done)
		}
		done := make(chan struct{})
		r.stopDone = done
		r.stopped = true
		sourceCancel := r.sourceCancel
		lifetimeCancel := r.lifetimeCancel
		sourceHostCancel := r.sourceHostCancel
		stopCancel := r.stopCancel
		chatCancel := r.chatCancel
		admissionCancel := r.admissionCancel
		chats := r.chats
		dispatch := r.closeDispatchLocked()
		r.mu.Unlock()
		if admissionCancel != nil {
			// #638：中止仍在等待满队列空位的 admission waiter；这些事件保持 spool
			// 未提交并可重启重放，Stop 不会在共享 dispatch loop 上死锁。
			admissionCancel()
		}

		// 清理使用去取消上下文：单个调用者超时/取消只影响其自己的等待结果，
		// 不会把半关闭状态留给其他调用者；关闭顺序与既有 #262/#534 契约一致。
		go func() {
			err := r.stopStarted(context.WithoutCancel(ctx), sourceCancel, lifetimeCancel, sourceHostCancel, stopCancel, chatCancel, chats, dispatch)
			r.finishStop(done, err)
		}()
		return r.waitStop(ctx, done)
	}
}

// waitStop 等待共享 Stop 完成；调用者 ctx 超时/取消只结束本次等待并返回 ctx 错误，
// 不中止共享清理，也不返回虚假的 nil 成功（#571）。
func (r *Runtime) waitStop(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return r.stopResult()
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-done:
		if err := ctx.Err(); err != nil {
			return err
		}
		return r.stopResult()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runtime) stopResult() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopErr
}

func (r *Runtime) finishStop(done chan struct{}, err error) {
	r.mu.Lock()
	r.stopErr = err
	close(done)
	r.mu.Unlock()
}

func (r *Runtime) notifyStopStage(stage string) {
	if r.stopStageHook != nil {
		r.stopStageHook(stage)
	}
}

func (r *Runtime) stopPrepared(ctx context.Context) error {
	r.effectsReady.Store(false)
	r.notifyStopStage("prepared")
	var err error
	if r.cfg.Lifecycle != nil {
		r.notifyStopStage("lifecycle")
		r.lifecycleMu.Lock()
		err = r.cfg.Lifecycle.Stop(ctx)
		r.lifecycleMu.Unlock()
	}
	if r.cfg.CloseOutbox && r.cfg.Outbox != nil {
		r.notifyStopStage("outbox")
		if closeErr := r.cfg.Outbox.Close(ctx); closeErr != nil && err == nil {
			err = closeErr
		}
	}
	if r.cfg.OnStop != nil {
		r.notifyStopStage("onstop")
		if stopErr := r.cfg.OnStop(ctx); stopErr != nil && err == nil {
			err = stopErr
		}
	}
	return err
}

func (r *Runtime) stopStarted(ctx context.Context, sourceCancel, lifetimeCancel, sourceHostCancel, stopCancel, chatCancel context.CancelFunc, chats *ChatRunnerSet, dispatch chan dispatchItem) error {
	if stopCancel != nil {
		// 立即中止阻塞中的 claim 重试，避免 Stop 永远等待 dispatchWG；条目留在
		// spool pending 供下次启动重放（#534）。
		stopCancel()
	}
	if sourceCancel != nil {
		sourceCancel()
	}
	r.notifyStopStage("sources")
	r.wg.Wait()
	if dispatch != nil {
		close(dispatch)
	}
	r.notifyStopStage("dispatch")
	r.dispatchWG.Wait()
	r.admissionWG.Wait()
	var closeErr error
	if chats != nil {
		r.notifyStopStage("chats")
		closeErr = chats.Close(ctx)
	}
	// 队列排空后再禁用效果，随后取消 runtime lifetime 并关闭 outbox（#262、#534）。
	r.effectsReady.Store(false)
	if lifetimeCancel != nil {
		lifetimeCancel()
	}
	if r.cfg.CloseOutbox && r.cfg.Outbox != nil {
		r.notifyStopStage("outbox")
		if err := r.cfg.Outbox.Close(ctx); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if r.cfg.Lifecycle != nil {
		r.notifyStopStage("lifecycle")
		r.lifecycleMu.Lock()
		if err := r.cfg.Lifecycle.Stop(ctx); err != nil && closeErr == nil {
			closeErr = err
		}
		r.lifecycleMu.Unlock()
	}
	if r.cfg.OnStop != nil {
		r.notifyStopStage("onstop")
		if err := r.cfg.OnStop(ctx); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if chatCancel != nil {
		chatCancel()
	}
	if sourceHostCancel != nil {
		sourceHostCancel()
	}
	r.notifyStopStage("sources-close")
	for _, src := range r.cfg.Sources {
		if err := src.Close(ctx); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	r.mu.Lock()
	r.prepared = false
	r.active = false
	r.drain.phase = DrainPhaseStopped
	r.mu.Unlock()
	r.RevokeOwnership()
	return closeErr
}

func (r *Runtime) runSource(ctx context.Context, src transport.Source) {
	defer r.wg.Done()
	// #741：Drain 会取消 sourceCtx 停止 intake，但已经 Recv 到的一条 delivery
	// 必须完成 durable Append -> dispatch；显式 Stop 取消 stopCtx 才中止处理。
	procCtx := r.stopCtx
	if procCtx == nil {
		procCtx = ctx
	}
	for {
		select {
		case <-ctx.Done():
			if !r.isStopping() {
				r.markUnhealthy("source context canceled",
					fmt.Errorf("runtime: source %s: %w", src.Identity().Key(), ctx.Err()))
			}
			return
		default:
		}
		deliveries, err := src.Recv(ctx)
		if err != nil {
			if ctx.Err() != nil {
				if !r.isStopping() {
					r.markUnhealthy("source context canceled",
						fmt.Errorf("runtime: source %s: %w", src.Identity().Key(), ctx.Err()))
				}
				return
			}
			// #267：source 退出后 Ready() 必须变为 false，而不是静默停止入口。
			r.markUnhealthy("source recv error", fmt.Errorf("runtime: recv: %w", err))
			return
		}
		for _, d := range deliveries {
			if procCtx.Err() != nil {
				return
			}
			// #241/#533：入口配额统一由 GuardedSpool.Append 在持久化前检查。
			// wait 模式阻塞到配额恢复（source 停止读取形成反压）；reject 模式
			// 返回 *qos.QuotaError（errors.Is(ErrQuotaExceeded)）。
			if d.ReceivedAt.IsZero() {
				d.ReceivedAt = r.cfg.Primitives.Now().UTC()
			}
			// spool.append 覆盖“接收 -> 持久化”阶段；span context 随 dispatchItem
			// 进入 event.ingest，形成同一条 trace。
			spanCtx, span := observability.StartSpan(procCtx, "spool.append",
				attribute.String("event.receipt", string(d.Receipt)),
				attribute.Int64("event.seq", int64(d.Seq)),
			)
			stored, err := r.appendWithSpoolQuotaBackpressure(procCtx, spanCtx, d)
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, "spool append")
				span.End()
				if procCtx.Err() != nil {
					// 显式 Stop 中止处理：直接结束 source（当前 delivery 未 durable 或由上层重投）。
					return
				}
				if ctx.Err() != nil {
					// Drain 已启动且当前 delivery append 失败：intake 结束，不在 drain
					// 期间执行 Nack-and-continue 继续拉取/处理后续 delivery。
					return
				}
				// reject 模式由 GuardedSpool 返回 *qos.QuotaError；Limiter
				// 已记录 throttled，这里只上报错误并 Nack。
				r.report(fmt.Errorf("runtime: spool append: %w", err))
				_ = src.Nack(procCtx, d.Receipt, err)
				continue
			}
			span.SetAttributes(attribute.Int64("spool.seq", int64(stored.Seq)))
			span.End()
			if err := src.Ack(procCtx, d.Receipt); err != nil {
				r.report(fmt.Errorf("runtime: source ack: %w", err))
			}
			if d.Cursor != nil {
				if committer, ok := src.(transport.CursorCommitter); ok {
					if err := committer.CommitCursor(procCtx, *d.Cursor); err != nil {
						r.report(fmt.Errorf("runtime: source cursor commit: %w", err))
					}
				}
			}
			r.ingested.Add(1)
			d.Seq = stored.Seq
			d.Pos = stored.Pos
			select {
			case <-procCtx.Done():
				return
			case r.dispatch <- dispatchItem{ctx: spanCtx, delivery: d, stored: stored}:
			}
		}
	}
}

func (r *Runtime) dispatchLoop(ctx context.Context) {
	defer r.dispatchWG.Done()
	// 只由 dispatch channel 关闭结束循环：Stop/Drain 会先停止 source、再关闭
	// dispatch，因此队列中已 append 的事件必须继续处理，不能因 sourceCtx 取消
	// 被静默丢弃（#236）。
	for item := range r.dispatch {
		r.dispatchOne(ctx, item)
	}
}

func (r *Runtime) dispatchOne(ctx context.Context, item dispatchItem) {
	if item.ctx != nil {
		ctx = item.ctx
	}
	// 事件已经 durable 写入 spool，处理/提交不能因为 source 取消而中断；
	// 否则 drain 会看到永远无法归零的 pending（#236）。span/trace 值仍然保留。
	ctx = context.WithoutCancel(ctx)
	// #241：spool -> handler 的排队时长。gauge 取最近一条，直方图保留分布。
	r.observeQueueAge(item.delivery)
	dispatchEpoch := r.epoch.Load()
	ctx = withDispatchEpoch(ctx, dispatchEpoch)
	ctx = state.WithEpoch(ctx, dispatchEpoch)
	ctx = withDispatchReceipt(ctx, item.stored.Receipt)
	e, err := r.cfg.Codec.Decode(item.delivery)
	if err != nil {
		r.report(fmt.Errorf("runtime: decode: %w", err))
		_ = r.commitSpoolFenced(ctx, item.stored.Receipt, dispatchEpoch)
		return
	}
	if e.Seq == 0 {
		e.Seq = item.stored.Seq
	}
	if e.DedupKey == "" {
		e.DedupKey = string(item.stored.Receipt)
	}
	// event.ingest 覆盖 decode 后的 claim/排队；spool.append 是它的父 span。
	ctx, span := observability.StartEventSpan(ctx, e)
	spanOwned := false
	defer func() {
		if !spanOwned {
			span.End()
		}
	}()
	if e.TraceID == "" {
		// 事件 wire 里的 trace_id 让跨进程/重放日志仍能按同一 trace 关联。
		e.TraceID = observability.TraceID(ctx)
		if e.TraceID != "" {
			span.SetAttributes(attribute.String("event.trace_id", e.TraceID))
		}
	}
	claimKey := ""
	if !r.ownershipHeldFor(dispatchEpoch) {
		return
	}
	if r.cfg.Dedup != nil {
		claimCtx, cancelClaim := context.WithCancel(ctx)
		stopLink := func() bool { return false }
		if r.stopCtx != nil {
			stopLink = context.AfterFunc(r.stopCtx, cancelClaim)
		}
		claimKey = r.cfg.Account.Key() + "/" + state.ClaimKey(string(item.stored.Receipt), dispatchEpoch)
		claim, stopped := r.claimDedup(claimCtx, claimKey)
		stopLink()
		cancelClaim()
		if stopped {
			// 运行期停止导致 claim 重试中止：不调用 handler、不 commit spool，
			// 记录保持 pending，下一次启动重放时继续处理（#534）。
			return
		}
		if !claim.Acquired {
			// #886：只有已确认 done 的 claim 才能安全提交 spool；in_progress
			// （首个 handler 仍在途）或 failed/未知状态必须保持 pending 可重放。
			if claim.State == state.ClaimStateDone {
				_ = r.commitSpoolFenced(ctx, item.stored.Receipt, dispatchEpoch)
			}
			return
		}
		ctx = withDispatchDedupClaimKey(ctx, claimKey)
	}
	if !r.ownershipHeldFor(dispatchEpoch) {
		return
	}
	// 交互事件先完成平台 ACK，再进入 engine；业务处理在 chat worker 中异步
	// 执行，慢 handler 不会拖过 Discord/企业微信的截止时间（#235）。
	r.ackInteraction(ctx, e)
	// chatCtx 上原本挂有 emitter；span ctx 来自 sourceCtx，排队前显式补回，
	// 避免 Engine.Process 在 chat worker 里拿到 nil emitter。
	//
	// #262：排队事件必须在 source 取消后继续完成。sourceCancel 会取消
	// sourceCtx，若把该 ctx 交给 chat worker，Stop 排空时会因 ctx.Done
	// 让 Emit/Commit 失败，事件无法提交。这里去掉取消信号但保留 trace/span
	// 值，由 Chats.Close/outbox 的关闭顺序负责收尾。
	handlerCtx := context.WithoutCancel(ctx)
	handlerCtx = engine.WithEmitter(handlerCtx, r)
	handlerCtx = withDispatchEpoch(handlerCtx, dispatchEpoch)
	class := qos.ClassOf(e)
	async, submitErr := r.admitEvent(admissionEntry{
		ctx:      handlerCtx,
		class:    class,
		ev:       e,
		dedupKey: claimKey,
		span:     span,
	})
	if async {
		spanOwned = true
		return
	}
	if submitErr != nil {
		if claimKey != "" {
			r.releaseDedupClaim(handlerCtx, claimKey)
		}
		span.RecordError(submitErr)
		span.SetStatus(codes.Error, "submit")
		if !errors.Is(submitErr, ErrClosed) && !errors.Is(submitErr, context.Canceled) {
			r.report(fmt.Errorf("runtime: submit: %w", submitErr))
		}
	}
}

// waitDedupClaimRetry 是默认的 dedup claim 重试退避等待（#534）。
func waitDedupClaimRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// claimDedup 在 Dedup.Claim 后端失败时按退避重试，避免 delivery 被静默消费。
//
// 返回 stopped=true 表示运行期生命周期结束、重试被取消；此时既不调用
// handler 也不提交 spool，delivery 保持可重放。claim 成功（首次、done 去重
// 或失败重试）时 stopped=false；result.State 区分 in_progress/done/failed（#886）。
func (r *Runtime) claimDedup(ctx context.Context, key string) (state.ClaimResult, bool) {
	wait := r.dedupRetryWait
	if wait == nil {
		wait = waitDedupClaimRetry
	}
	delay := dedupClaimBackoffMin
	reported := false
	for {
		result, err := r.claimDedupOnce(ctx, key)
		if err == nil {
			return result, false
		}
		if ctx.Err() != nil {
			return state.ClaimResult{}, true
		}
		if !reported {
			reported = true
			r.report(fmt.Errorf("runtime: dedup claim: %w", err))
		}
		if waitErr := wait(ctx, delay); waitErr != nil {
			return state.ClaimResult{}, true
		}
		if delay < dedupClaimBackoffMax {
			delay *= 2
			if delay > dedupClaimBackoffMax {
				delay = dedupClaimBackoffMax
			}
		}
	}
}

// claimDedupOnce 调用支持状态扩展的存储；旧 DedupStore 的 Claim=false 只能
// 证明存在 claim，不能证明已成功完成，因此保守映射为 in_progress（#886）。
func (r *Runtime) claimDedupOnce(ctx context.Context, key string) (state.ClaimResult, error) {
	if store, ok := r.cfg.Dedup.(state.ClaimStatusStore); ok {
		return store.ClaimStatus(ctx, key, r.cfg.ClaimTTL)
	}
	claimed, err := r.cfg.Dedup.Claim(ctx, key, r.cfg.ClaimTTL)
	if err != nil {
		return state.ClaimResult{}, err
	}
	if claimed {
		return state.ClaimResult{Acquired: true, State: state.ClaimStateInProgress}, nil
	}
	return state.ClaimResult{Acquired: false, State: state.ClaimStateInProgress}, nil
}

// emitTracker 记录 handler 执行期间的效果入队失败（#262）。
//
// 只要 handler 期间有任何 Emit 失败，即使 handler 忽略了该错误并返回 nil，
// 事件也不能提交：否则回复会被静默丢弃且无法重放。
type emitTracker struct {
	inner effect.Emitter
	mu    sync.Mutex
	err   error
}

func (t *emitTracker) Emit(ctx context.Context, e effect.Effect) error {
	err := t.inner.Emit(ctx, e)
	if err != nil {
		t.mu.Lock()
		if t.err == nil {
			t.err = err
		}
		t.mu.Unlock()
	}
	return err
}

func (t *emitTracker) firstError() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// commitSpoolFenced 在所有者/epoch 仍有效时提交 spool（#633）。
func (r *Runtime) commitSpoolFenced(ctx context.Context, receipt transport.Receipt, epoch uint64) error {
	if !r.ownershipHeldFor(epoch) {
		return ErrNotActive
	}
	return r.cfg.Spool.Commit(ctx, receipt)
}

func (r *Runtime) wrapHandler() Handler {
	return HandlerFunc(func(ctx context.Context, e event.Event) error {
		epoch := r.epoch.Load()
		if bound, ok := dispatchEpochFromContext(ctx); ok {
			epoch = bound
		}
		if !r.ownershipHeldFor(epoch) {
			return ErrNotActive
		}
		ctx = state.WithEpoch(ctx, epoch)
		// #633：把 handler 上下文链接到 ownershipCtx；lease loss 自围栏时立即取消。
		handlerCtx, cancel := context.WithCancel(ctx)
		r.ownMu.RLock()
		ownedCtx := r.ownershipCtx
		r.ownMu.RUnlock()
		stopOwnership := func() bool { return false }
		if ownedCtx != nil {
			stopOwnership = context.AfterFunc(ownedCtx, cancel)
		}
		defer func() {
			stopOwnership()
			cancel()
		}()
		ctx = handlerCtx
		tracker := &emitTracker{inner: r}
		ctx = engine.WithEmitter(ctx, tracker)
		if err := r.cfg.Handler.Process(ctx, e); err != nil {
			return r.failHandlerFenced(ctx, e, err, epoch)
		}
		if r.cfg.EventDispatch != nil {
			if err := r.cfg.EventDispatch(ctx, e, tracker); err != nil {
				return r.failHandlerFenced(ctx, e, err, epoch)
			}
		}
		if err := tracker.firstError(); err != nil {
			// handler 返回成功但效果入队失败：按 handler 失败处理，交给重放/DLQ（#262）。
			return r.failHandlerFenced(ctx, e, fmt.Errorf("runtime: emit: %w", err), epoch)
		}
		if !r.ownershipHeldFor(epoch) {
			return ErrNotActive
		}
		r.handled.Add(1)
		if claimKey, ok := dispatchDedupClaimKeyFromContext(ctx); ok && claimKey != "" {
			r.completeDedupClaim(ctx, claimKey)
		}
		receipt := transport.Receipt(e.DedupKey)
		if stored, ok := dispatchReceiptFromContext(ctx); ok && stored != "" {
			receipt = stored
		}
		if receipt == "" {
			return nil
		}
		if err := r.commitSpoolFenced(ctx, receipt, epoch); err != nil {
			return err
		}
		r.clearFailedReceipt(receipt)
		return nil
	})
}

// completeDedupClaim 把 handler 成功完成的 claim 标记为 done（#886），使重复
// 投递可安全提交 spool 而无需再次执行 handler。
func (r *Runtime) completeDedupClaim(ctx context.Context, key string) {
	if r.cfg.Dedup == nil || key == "" {
		return
	}
	store, ok := r.cfg.Dedup.(state.ClaimStatusStore)
	if !ok {
		return
	}
	if err := store.MarkClaimDone(context.WithoutCancel(ctx), key, r.cfg.ClaimTTL); err != nil {
		r.report(fmt.Errorf("runtime: dedup claim done: %w", err))
	}
}

// failDedupClaim 把 handler 失败的 claim 标记为 failed（旧存储退化为 Release），
// 使 receipt 保持 pending 并在重放/重投时重新执行（#886）。
func (r *Runtime) failDedupClaim(ctx context.Context, key string) {
	if r.cfg.Dedup == nil || key == "" {
		return
	}
	cleanCtx := context.WithoutCancel(ctx)
	if store, ok := r.cfg.Dedup.(state.ClaimStatusStore); ok {
		if err := store.MarkClaimFailed(cleanCtx, key, r.cfg.ClaimTTL); err != nil {
			r.report(fmt.Errorf("runtime: dedup claim failed: %w", err))
		}
		return
	}
	r.releaseDedupClaim(cleanCtx, key)
}

// failHandler 记录 handler 错误并写入 DLQ（可选）；返回的错误阻止 spool 提交。
func (r *Runtime) failHandler(ctx context.Context, e event.Event, err error) error {
	r.handlerFails.Add(1)
	if r.cfg.DeadLetter != nil {
		if dlqErr := r.cfg.DeadLetter(ctx, e, err); dlqErr != nil {
			r.report(fmt.Errorf("runtime: dead-letter: %w", dlqErr))
		}
	}
	return err
}

// failHandlerFenced 在所有权仍有效时记录失败/DLQ；自围栏后的迟到失败不写 DLQ。
func (r *Runtime) failHandlerFenced(ctx context.Context, e event.Event, err error, epoch uint64) error {
	if !r.ownershipHeldFor(epoch) {
		return ErrNotActive
	}
	if receipt, ok := dispatchReceiptFromContext(ctx); ok && receipt != "" {
		r.markFailedReceipt(receipt)
	}
	if claimKey, ok := dispatchDedupClaimKeyFromContext(ctx); ok && claimKey != "" {
		r.failDedupClaim(ctx, claimKey)
	}
	return r.failHandler(ctx, e, err)
}

func (r *Runtime) markFailedReceipt(receipt transport.Receipt) {
	r.failedMu.Lock()
	if r.failedReceipts == nil {
		r.failedReceipts = make(map[transport.Receipt]struct{})
	}
	r.failedReceipts[receipt] = struct{}{}
	r.failedMu.Unlock()
}

func (r *Runtime) clearFailedReceipt(receipt transport.Receipt) {
	if receipt == "" {
		return
	}
	r.failedMu.Lock()
	delete(r.failedReceipts, receipt)
	r.failedMu.Unlock()
}

func (r *Runtime) isFailedReceipt(receipt transport.Receipt) bool {
	r.failedMu.Lock()
	_, ok := r.failedReceipts[receipt]
	r.failedMu.Unlock()
	return ok
}

func (r *Runtime) report(err error) {
	if err != nil && r.cfg.OnError != nil {
		r.cfg.OnError(err)
	}
}

// ackInteraction 在 engine 分发之前给交互事件一个有限的平台 ACK 窗口。
//
// ACK 错误只上报、不阻断：交互事件已经持久化在 spool，业务 handler 仍然会
// 执行；平台侧超时由适配器/运维告警处理。
func (r *Runtime) ackInteraction(ctx context.Context, ev event.Event) {
	if r.acker == nil || ev.Kind != event.KindInteraction {
		return
	}
	timeout := r.cfg.AckTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ackCtx, cancel := r.ackTimeoutCtx(context.WithoutCancel(ctx), timeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.acker.AckInteraction(ackCtx, ev) }()
	select {
	case err := <-done:
		if err != nil {
			r.report(fmt.Errorf("runtime: ack interaction: %w", err))
		}
	case <-ackCtx.Done():
		// 适配器不响应 ctx 时也不能拖住 dispatch 循环；goroutine 会随平台
		// 请求结束自行退出，错误统一上报。
		r.report(fmt.Errorf("runtime: ack interaction: %w", ackCtx.Err()))
	}
}

// closeDispatchLocked 关闭 dispatch 队列；重复调用安全（返回 nil），
// 调用方必须持有 r.mu 并在释放锁后 close 返回值（#236）。
func (r *Runtime) closeDispatchLocked() chan dispatchItem {
	if r.dispatchClosed || r.dispatch == nil {
		return nil
	}
	r.dispatchClosed = true
	return r.dispatch
}

// stopSources 取消 source 并等待读取协程退出；超时返回 false（#267）。
func (r *Runtime) stopSources() bool {
	if r.sourceCancel != nil {
		r.sourceCancel()
	}
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}
