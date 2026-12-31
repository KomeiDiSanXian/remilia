// Package qos 提供 v2 的公平调度、入口配额与事件优先级。
//
// 设计边界（#241）：
//
//   - 账号之间：每个 Runtime 有自己的 source/chat/outbox worker 和 per-account
//     令牌桶。节点共享的是 Redis spool/outbox 与 CPU，配额决定单个账号最多
//     能占用多少入口带宽，因此一个 noisy account 不能无限推迟其他账号。
//   - 账号内部：outbox 的 shard 使用平滑加权轮询（SWRR）调度，每个 shard
//     一轮最多发送 MaxBatch 条；chat 队列按 interactive/bulk 两档权重调度，
//     单个 chat 一轮最多处理 DispatchBatch 条，随后让出 worker。
//   - 本包只做决策，不持久化状态：进程重启后按 spool/outbox 的现存队列重新
//     建立公平状态；至少一次语义与提交水位不受影响。
//
// 术语：
//
//	account  —— tenant/platform/account 三元组；
//	shard    —— Redis outbox 的效果分片（effect.MakeShardKey，通常按 chat）；
//	chat     —— ChatRunnerSet 的串行单元（同一 chat 的事件必须有序）；
//	class    —— interactive（命令/交互）与 bulk（批量/通知类）两种优先级。
package qos

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// Class 是事件的调度优先级。
type Class string

const (
	// ClassInteractive 是命令/交互类事件：必须尽快得到响应。
	ClassInteractive Class = "interactive"
	// ClassBulk 是批量/通知类事件：可以延后，但不能被永久饿死。
	ClassBulk Class = "bulk"
)

// Valid 报告优先级是否合法。
func (c Class) Valid() bool { return c == ClassInteractive || c == ClassBulk }

// String 返回稳定的字符串形式。
func (c Class) String() string { return string(c) }

// Reason 是入口配额拒绝的原因，用作 metrics 的 reason label。
type Reason string

const (
	// ReasonRate 表示令牌桶为空（per_second/burst）。
	ReasonRate Reason = "rate"
	// ReasonDailyQuota 表示当天的 entry 配额已用尽（daily_quota）。
	ReasonDailyQuota Reason = "daily_quota"
)

// Valid 报告 reason 是否合法。
func (r Reason) Valid() bool { return r == ReasonRate || r == ReasonDailyQuota }

// ErrQuotaExceeded 是入口配额拒绝的类型化错误。
//
// 调用方可以用 errors.Is(err, ErrQuotaExceeded) 判断；HTTP 入口应映射为 503。
var ErrQuotaExceeded = errors.New("qos: quota exceeded")

// QuotaError 携带账号、原因与建议重试时间。
type QuotaError struct {
	Account    identity.AccountRef `json:"account"`
	Reason     Reason              `json:"reason"`
	Limit      float64             `json:"limit"`
	RetryAfter time.Duration       `json:"retry_after"`
}

// Error 实现 error。
func (e *QuotaError) Error() string {
	msg := fmt.Sprintf("qos: quota exceeded for %s (%s)", e.Account.Key(), e.Reason)
	if e.RetryAfter > 0 {
		msg += fmt.Sprintf(", retry after %s", e.RetryAfter.Round(time.Millisecond))
	}
	return msg
}

// Unwrap 让 errors.Is(err, ErrQuotaExceeded) 成立。
func (e *QuotaError) Unwrap() error { return ErrQuotaExceeded }

// OverQuota 是入口配额用尽时的行为。
type OverQuota string

const (
	// OverQuotaWait 阻塞等待配额恢复（默认）：保留 at-least-once，反压到平台。
	// 等待期间 source 不再读取，平台侧有界队列填满后返回 503。
	OverQuotaWait OverQuota = "wait"
	// OverQuotaReject 立即返回 *QuotaError（errors.Is 为 ErrQuotaExceeded）；
	// HTTP 入口映射为 503。拉取型平台会在下一轮重投，推送型平台可能丢事件。
	OverQuotaReject OverQuota = "reject"
)

// Valid 报告 OverQuota 是否合法。
func (o OverQuota) Valid() bool { return o == OverQuotaWait || o == OverQuotaReject }

// 默认值。修改默认值时必须同步 docs/04-operations/QOS.md。
const (
	// DefaultWorkers 是公平调度的并发 shard 数，同时也是 Redis outbox 的 worker 数。
	DefaultWorkers = 8
	// DefaultWeight 是未显式配置权重时的 shard/账号权重。
	DefaultWeight = 1
	// DefaultMaxBatch 是单个 shard 一轮最多处理的效果数。
	DefaultMaxBatch = 64
	// DefaultShardIdleTTL 是调度器自动淘汰未观测 shard 的安全窗口。
	DefaultShardIdleTTL = 5 * time.Minute
	// DefaultDispatchBatch 是单个 chat 一轮最多处理的事件数。
	DefaultDispatchBatch = 32
	// DefaultInteractiveWeight 是 interactive 相对 bulk 的调度权重（4:1）。
	DefaultInteractiveWeight = 4
	// DefaultBulkWeight 是 bulk 的调度权重。
	DefaultBulkWeight = 1
)

// Config 是 QoS 的纯配置值（不含 YAML 解析）。
type Config struct {
	// Workers 是 outbox 公平调度的并发 shard 数；<=0 使用 DefaultWorkers。
	Workers int
	// DefaultWeight 是没有显式权重的 shard 的权重；<=0 使用 DefaultWeight。
	DefaultWeight int
	// Weights 是 shard 权重表。键可以是完整 shard key
	// （tenant/platform/account/chat/<chatID>）或最后一段 chat ID。
	Weights map[string]int
	// MaxBatch 是单个 shard 一轮最多处理的效果数；<=0 使用 DefaultMaxBatch。
	MaxBatch int
	// ShardIdleTTL 是调度器淘汰未观测 shard 的安全窗口；<=0 使用默认 5m。
	ShardIdleTTL time.Duration
	// PerSecond 是每账号入口令牌桶速率；0 表示不启用速率限制，必须为有限
	// 非负值，NaN/±Inf 被 Validate/NewLimiter 拒绝（#681）；其 ceil 必须能
	// 表示为 int（<= MaxInt），否则 Validate/NewLimiter 拒绝（#895）。
	PerSecond float64
	// Burst 是每账号令牌桶容量；0 时取 max(1, ceil(per_second))。
	Burst int
	// DailyQuota 是每账号每天（UTC）允许的入口条数；0 表示不限制。
	DailyQuota int64
	// DispatchBatch 是单个 chat 一轮最多处理的事件数；<=0 使用默认 32。
	DispatchBatch int
	// InteractiveWeight 是 interactive 的调度权重；<=0 使用默认 4。
	InteractiveWeight int
	// BulkWeight 是 bulk 的调度权重；<=0 使用默认 1。
	BulkWeight int
}

// DefaultConfig 返回带默认值的配置。
func DefaultConfig() Config {
	return Config{
		Workers:           DefaultWorkers,
		DefaultWeight:     DefaultWeight,
		MaxBatch:          DefaultMaxBatch,
		ShardIdleTTL:      DefaultShardIdleTTL,
		DispatchBatch:     DefaultDispatchBatch,
		InteractiveWeight: DefaultInteractiveWeight,
		BulkWeight:        DefaultBulkWeight,
	}
}

// Normalize 返回填充默认值后的副本；不修改调用方配置。
func (c Config) Normalize() Config {
	if c.Workers <= 0 {
		c.Workers = DefaultWorkers
	}
	if c.DefaultWeight <= 0 {
		c.DefaultWeight = DefaultWeight
	}
	if c.MaxBatch <= 0 {
		c.MaxBatch = DefaultMaxBatch
	}
	if c.ShardIdleTTL <= 0 {
		c.ShardIdleTTL = DefaultShardIdleTTL
	}
	if c.Burst <= 0 && c.PerSecond > 0 && !math.IsNaN(c.PerSecond) && !math.IsInf(c.PerSecond, 0) {
		c.Burst = autoBurst(c.PerSecond)
	}
	if c.DispatchBatch <= 0 {
		c.DispatchBatch = DefaultDispatchBatch
	}
	if c.InteractiveWeight <= 0 {
		c.InteractiveWeight = DefaultInteractiveWeight
	}
	if c.BulkWeight <= 0 {
		c.BulkWeight = DefaultBulkWeight
	}
	if len(c.Weights) > 0 {
		weights := make(map[string]int, len(c.Weights))
		maps.Copy(weights, c.Weights)
		c.Weights = weights
	}
	return c
}

// QuotaEnabled 报告是否配置了任何入口配额。
func (c Config) QuotaEnabled() bool {
	return c.PerSecond > 0 || c.Burst > 0 || c.DailyQuota > 0
}

// autoBurst 返回 Burst=0 时的默认令牌桶容量 max(1, ceil(perSecond))。
//
// 超出 int 可表示范围的 ceil 饱和到 MaxInt，避免平台相关的 int 溢出回绕；
// Validate 对同一上界显式拒绝，二者保持一致（#895）。
func autoBurst(perSecond float64) int {
	if perSecond <= 0 || math.IsNaN(perSecond) || math.IsInf(perSecond, 0) {
		return 0
	}
	ceil := math.Ceil(perSecond)
	if ceil < 1 {
		return 1
	}
	if ceil >= maxBurstExclusive() {
		return math.MaxInt
	}
	return int(ceil)
}

// maxBurstExclusive 是 ceil(per_second) 可安全转换为 int 的排他上界。
//
// 64 位下 float64(math.MaxInt) 会舍入到 2^63（已超出 MaxInt），不能用
// `ceil <= float64(math.MaxInt)` 判断；+1 后 64 位仍为 2^63、32 位为 2^31，
// 恰好把可表示整数与溢出区间分开。
func maxBurstExclusive() float64 {
	maxInt := int(^uint(0) >> 1)
	return float64(maxInt) + 1
}

// Validate 校验配置；返回第一个错误。
//
// 所有 <=0 的“可选数值”在 Normalize 后都变成默认值，因此 Validate 只在
// 显式配置了非法负值或相互矛盾的组合时失败。
func (c Config) Validate() error {
	if c.Workers < 0 || c.Workers > 4096 {
		return fmt.Errorf("qos: workers must be between 1 and 4096, got %d", c.Workers)
	}
	if c.DefaultWeight <= 0 {
		return fmt.Errorf("qos: default_weight must be > 0, got %d", c.DefaultWeight)
	}
	for key, weight := range c.Weights {
		if strings.TrimSpace(key) == "" {
			return errors.New("qos: weights key must not be empty")
		}
		if weight <= 0 || weight > 1000 {
			return fmt.Errorf("qos: weights[%q] must be between 1 and 1000, got %d", key, weight)
		}
	}
	if c.MaxBatch <= 0 || c.MaxBatch > 1<<16 {
		return fmt.Errorf("qos: max_batch must be between 1 and 65536, got %d", c.MaxBatch)
	}
	if c.ShardIdleTTL <= 0 {
		return fmt.Errorf("qos: shard_idle_ttl must be > 0, got %s", c.ShardIdleTTL)
	}
	if math.IsNaN(c.PerSecond) || math.IsInf(c.PerSecond, 0) {
		return fmt.Errorf("qos: per_second must be finite, got %v", c.PerSecond)
	}
	if c.PerSecond < 0 || (c.PerSecond == 0 && math.Signbit(c.PerSecond)) {
		return fmt.Errorf("qos: per_second must be >= 0, got %v", c.PerSecond)
	}
	if c.PerSecond > 0 && math.Ceil(c.PerSecond) >= maxBurstExclusive() {
		return fmt.Errorf("qos: per_second overflows burst capacity (ceil must fit in int), got %v", c.PerSecond)
	}
	if c.Burst < 0 {
		return fmt.Errorf("qos: burst must be >= 0, got %d", c.Burst)
	}
	if c.Burst > 0 && c.PerSecond == 0 {
		return errors.New("qos: burst requires per_second > 0")
	}
	if c.DailyQuota < 0 {
		return fmt.Errorf("qos: daily_quota must be >= 0, got %d", c.DailyQuota)
	}
	if c.DispatchBatch <= 0 || c.DispatchBatch > 1<<16 {
		return fmt.Errorf("qos: dispatch_batch must be between 1 and 65536, got %d", c.DispatchBatch)
	}
	if c.InteractiveWeight <= 0 || c.BulkWeight <= 0 {
		return fmt.Errorf("qos: interactive_weight and bulk_weight must be > 0, got %d:%d",
			c.InteractiveWeight, c.BulkWeight)
	}
	return nil
}

// ShardPolicy 把 Config 中与 shard 调度相关的字段投影为策略。
func (c Config) ShardPolicy() ShardPolicy {
	c = c.Normalize()
	return ShardPolicy{
		DefaultWeight: c.DefaultWeight,
		Weights:       c.Weights,
		MaxBatch:      c.MaxBatch,
		IdleTTL:       c.ShardIdleTTL,
	}.Normalize()
}

// ClassOf 返回事件的调度优先级。
//
// 分类是“便宜且保守”的启发式，只影响调度顺序，不影响正确性：
//
//   - interaction / request / private_message：interactive；
//   - group_message / guild_message 且 Caps.DirectedAtBot（@ 机器人）；
//   - 首条文本段以 "/" 或 "!" 开头（内置命令前缀）；
//   - 其余（通知、成员变动、消息编辑/撤回、反应、system 等）：bulk。
//
// 插件使用自定义命令前缀时可能被归为 bulk；需要严格优先级时可以在插件内
// 生成独立 chat（命令走私聊/单独会话）或提高 interactive_weight。
func ClassOf(e event.Event) Class {
	switch e.Kind {
	case event.KindInteraction, event.KindRequest, event.KindPrivateMessage:
		return ClassInteractive
	}
	if e.Caps.DirectedAtBot {
		return ClassInteractive
	}
	if commandLike(e.Segments) {
		return ClassInteractive
	}
	return ClassBulk
}

// commandLike 只做前缀判断，不解析完整命令行。
func commandLike(segments []event.Segment) bool {
	for _, seg := range segments {
		if seg.Type != event.SegmentText {
			continue
		}
		text := strings.TrimLeft(seg.Text, " \t\r\n")
		if text == "" {
			continue
		}
		return strings.HasPrefix(text, "/") || strings.HasPrefix(text, "!")
	}
	return false
}

// NextIndex 是 chat 队列两档调度的下一次选择结果。
//
// 由 runtime.ChatRunnerSet 使用；导出是为了单元测试可以验证权重边界。
type NextIndex int

const (
	// NextInteractive 表示本轮应选择 interactive 队列。
	NextInteractive NextIndex = iota
	// NextBulk 表示本轮应选择 bulk 队列。
	NextBulk
)

// PickTable 实现 interactive:bulk 的确定性加权选择。
//
// 两档各自维护当前周期的剩余信用；两档都就绪时按
// interactive×interactiveWeight、bulk×bulkWeight 的周期顺序选择，周期信用
// 耗尽后重置。稳态（两档都持续积压）下选择序列是 I×interactiveWeight,
// B×bulkWeight 的循环；因此 bulk 最多等待 interactiveWeight 个 interactive
// 轮次，interactive 最多等待 bulkWeight 个 bulk 轮次（默认 4:1 时分别 4/1 轮）。
//
// 任一档为空时只选择非空档并重置周期信用：空队列不会阻塞另一档，空闲期间
// 也不会积累信用或压迫随后就绪的 interactive。
type PickTable struct {
	Interactive int
	Bulk        int

	interactiveCredit int
	bulkCredit        int
}

// NewPickTable 创建选择表；权重 <=0 时使用默认值。
func NewPickTable(interactive, bulk int) *PickTable {
	if interactive <= 0 {
		interactive = DefaultInteractiveWeight
	}
	if bulk <= 0 {
		bulk = DefaultBulkWeight
	}
	return &PickTable{
		Interactive:       interactive,
		Bulk:              bulk,
		interactiveCredit: interactive,
		bulkCredit:        bulk,
	}
}

// Next 返回本轮应选择的队列；两个队列都为空时返回 ok=false。
func (p *PickTable) Next(interactiveReady, bulkReady bool) (NextIndex, bool) {
	switch {
	case !interactiveReady && !bulkReady:
		return NextBulk, false
	case !bulkReady:
		p.Reset()
		return NextInteractive, true
	case !interactiveReady:
		p.Reset()
		return NextBulk, true
	}
	if p.interactiveCredit <= 0 && p.bulkCredit <= 0 {
		p.Reset()
	}
	if p.interactiveCredit > 0 {
		p.interactiveCredit--
		return NextInteractive, true
	}
	if p.bulkCredit > 0 {
		p.bulkCredit--
		return NextBulk, true
	}
	// 周期信用异常时兜底重新开始，避免返回未初始化状态。
	p.Reset()
	p.interactiveCredit--
	return NextInteractive, true
}

// Reset 把两档周期信用重置为满额（停止/恢复或空队列后调用）。
func (p *PickTable) Reset() {
	interactive, bulk := p.Interactive, p.Bulk
	if interactive <= 0 {
		interactive = DefaultInteractiveWeight
	}
	if bulk <= 0 {
		bulk = DefaultBulkWeight
	}
	p.interactiveCredit = interactive
	p.bulkCredit = bulk
}
