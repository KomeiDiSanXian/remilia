package qos

import (
	"context"
	"errors"
	"maps"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// Option 配置 Limiter。
type Option func(*Limiter)

// WithClock 注入当前时间函数，供测试控制令牌补充与每日配额重置。
func WithClock(now func() time.Time) Option {
	return func(l *Limiter) {
		if now != nil {
			l.now = now
		}
	}
}

// withWait 替换 Acquire 的等待实现，仅供包内测试确定性验证取消与重试。
func withWait(wait func(context.Context, time.Duration) error) Option {
	return func(l *Limiter) {
		if wait != nil {
			l.wait = wait
		}
	}
}

func waitTimer(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Limiter 是 per-account 入口配额。
//
// 一个 Limiter 可以管理多个账号（按 AccountRef.Key 分桶），也可以每个 Runtime
// 各持有一个；两种方式语义相同。令牌桶只在 PerSecond > 0 时生效，每日配额只在
// DailyQuota > 0 时生效，两者可以独立或同时使用。
type Limiter struct {
	cfg  Config
	now  func() time.Time
	wait func(context.Context, time.Duration) error

	mu       sync.Mutex
	accounts map[string]*bucket

	// #630：可选持久化配额状态与本地串行化锁。
	persist   *persistState
	persistMu sync.Mutex
}

type bucket struct {
	tokens float64
	// last 是上次补充令牌的时间（UTC）。
	last time.Time
	// day 是当前每日配额的 UTC 日期窗口起点。
	day       time.Time
	dailyUsed int64

	allowed   uint64
	throttled uint64
	byReason  map[Reason]uint64
}

// NewLimiter 创建 Limiter；配置先 Normalize，再按需校验。
func NewLimiter(cfg Config, opts ...Option) (*Limiter, error) {
	cfg = cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	l := &Limiter{
		cfg:      cfg,
		now:      func() time.Time { return time.Now().UTC() },
		wait:     waitTimer,
		accounts: make(map[string]*bucket),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	return l, nil
}

// Config 返回规范化后的配置副本。
func (l *Limiter) Config() Config { return l.cfg }

// Enabled 报告是否配置了任何配额。
func (l *Limiter) Enabled() bool { return l.cfg.QuotaEnabled() }

// Allow 立即检查一次入口配额；超限返回 *QuotaError。
//
// 无配额配置时总是返回 nil，不分配任何状态，调用方可以无条件调用。
func (l *Limiter) Allow(ref identity.AccountRef) error {
	_, err := l.allowAt(context.Background(), ref, l.now(), true)
	return err
}

func (l *Limiter) allowAt(ctx context.Context, ref identity.AccountRef, now time.Time, record bool) (time.Duration, error) {
	if l.persist != nil && l.persist.store != nil {
		return l.allowPersistent(ctx, ref, now, record)
	}
	return l.allowQuiet(ref, now, record)
}

// WaitInfo 描述一次 Acquire 的等待情况。
type WaitInfo struct {
	// Wait 为 true 表示本次 Acquire 至少等待过一次配额恢复。
	Wait bool
	// Reason 是最后一次拒绝原因。
	Reason Reason
	// RetryAfter 是最后一次拒绝时建议的等待时间。
	RetryAfter time.Duration
}

// Acquire 在配额恢复后返回；ctx 取消时返回 ctx.Err()。
//
// 它用于“不能丢事件”的入口（runtime.runSource）：等待期间 source 不再读取
// 新 delivery，平台侧有界队列填满后自然返回 503，形成端到端反压。
// 无配额配置时立即返回。
func (l *Limiter) Acquire(ctx context.Context, ref identity.AccountRef) (WaitInfo, error) {
	var info WaitInfo
	if !l.cfg.QuotaEnabled() {
		return info, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	first := true
	for {
		retry, err := l.allowAt(ctx, ref, l.now(), first)
		if err == nil {
			return info, nil
		}
		var quota *QuotaError
		if !errors.As(err, &quota) {
			return info, err
		}
		// allowQuiet 只在 first=true 时记录本次等待的首个拒绝（#533）；
		// 后续轮询重试传 record=false，不放大 throttled/byReason 计数。
		first = false
		info.Wait = true
		info.Reason = quota.Reason
		info.RetryAfter = retry
		wait := min(retry,
			// 每日配额可能要等数小时；分段等待以便时钟注入/日切在测试与
			// 长连接场景下都能及时生效。
			time.Second)
		if wait <= 0 {
			wait = time.Millisecond
		}
		if err := l.wait(ctx, wait); err != nil {
			return info, err
		}
	}
}

// allowQuiet 是 Allow/Acquire 的共享实现。
//
// record=false 时只做判定，不累计 throttled；Acquire 以 record=first 调用，
// 首个拒绝记录一次，轮询重试不重复计数。
func (l *Limiter) allowQuiet(ref identity.AccountRef, now time.Time, record bool) (time.Duration, error) {
	if !l.cfg.QuotaEnabled() {
		return 0, nil
	}
	key := ref.Key()
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.accounts[key]
	if b == nil {
		b = &bucket{
			tokens:   float64(l.cfg.Burst),
			last:     now,
			day:      utcDay(now),
			byReason: make(map[Reason]uint64),
		}
		l.accounts[key] = b
	}
	return evaluateBucket(b, l.cfg, ref, now, record)
}

// evaluateBucket 在可锁定或 CAS 读到的 bucket 上执行一次配额判定与更新。
func evaluateBucket(b *bucket, cfg Config, ref identity.AccountRef, now time.Time, record bool) (time.Duration, error) {
	if b.byReason == nil {
		b.byReason = make(map[Reason]uint64)
	}
	if !b.day.Equal(utcDay(now)) {
		b.day = utcDay(now)
		b.dailyUsed = 0
	}
	if cfg.DailyQuota > 0 && b.dailyUsed >= cfg.DailyQuota {
		if record {
			b.throttled++
			b.byReason[ReasonDailyQuota]++
		}
		return untilNextUTCDay(now), &QuotaError{
			Account:    ref,
			Reason:     ReasonDailyQuota,
			Limit:      float64(cfg.DailyQuota),
			RetryAfter: untilNextUTCDay(now),
		}
	}
	if cfg.PerSecond > 0 {
		elapsed := now.Sub(b.last)
		if elapsed > 0 {
			b.tokens += elapsed.Seconds() * cfg.PerSecond
			if b.tokens > float64(cfg.Burst) {
				b.tokens = float64(cfg.Burst)
			}
			b.last = now
		}
		if b.tokens < 1 {
			retry := durationForToken(1-b.tokens, cfg.PerSecond)
			if record {
				b.throttled++
				b.byReason[ReasonRate]++
			}
			return retry, &QuotaError{
				Account:    ref,
				Reason:     ReasonRate,
				Limit:      cfg.PerSecond,
				RetryAfter: retry,
			}
		}
		b.tokens--
	}
	b.dailyUsed++
	b.allowed++
	return 0, nil
}

// durationForToken 返回补足 deficit 个令牌需要的时间。
func durationForToken(deficit, perSecond float64) time.Duration {
	if deficit <= 0 {
		return 0
	}
	if perSecond <= 0 {
		return time.Hour
	}
	d := time.Duration(deficit / perSecond * float64(time.Second))
	if d <= 0 {
		d = time.Millisecond
	}
	return d
}

// utcDay 返回 t 所在 UTC 日期的零点。
func utcDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// untilNextUTCDay 返回距离下一个 UTC 零点的时长。
func untilNextUTCDay(t time.Time) time.Duration {
	next := utcDay(t).Add(24 * time.Hour)
	d := next.Sub(t)
	if d <= 0 {
		return time.Second
	}
	return d
}

// AccountStats 是单个账号的配额快照。
type AccountStats struct {
	Account    identity.AccountRef `json:"account"`
	PerSecond  float64             `json:"per_second"`
	Burst      int                 `json:"burst"`
	DailyQuota int64               `json:"daily_quota"`
	// Tokens 是当前令牌桶余量（未启用速率限制时为 0）。
	Tokens float64 `json:"tokens"`
	// DailyUsed 是当前 UTC 日已放行的入口条数。
	DailyUsed int64 `json:"daily_used"`
	// Allowed/Throttled 是进程生命周期内的累计计数。
	Allowed   uint64            `json:"allowed"`
	Throttled uint64            `json:"throttled"`
	ByReason  map[Reason]uint64 `json:"throttled_by_reason,omitempty"`
}

// Stats 返回单个账号的配额快照；未出现过的账号返回零值快照。
func (l *Limiter) Stats(ref identity.AccountRef) AccountStats {
	out := AccountStats{
		Account:    ref,
		PerSecond:  l.cfg.PerSecond,
		Burst:      l.cfg.Burst,
		DailyQuota: l.cfg.DailyQuota,
	}
	if !l.cfg.QuotaEnabled() {
		return out
	}
	if persisted, ok := l.persistentStats(ref); ok {
		return persisted
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.accounts[ref.Key()]
	if b == nil {
		out.Tokens = float64(l.cfg.Burst)
		return out
	}
	if !b.day.Equal(utcDay(now)) {
		out.Tokens = float64(l.cfg.Burst)
		out.DailyUsed = 0
	} else {
		out.Tokens = b.tokens
		out.DailyUsed = b.dailyUsed
	}
	if b.last.Before(now) && l.cfg.PerSecond > 0 {
		out.Tokens += now.Sub(b.last).Seconds() * l.cfg.PerSecond
		if out.Tokens > float64(l.cfg.Burst) {
			out.Tokens = float64(l.cfg.Burst)
		}
	}
	out.Allowed = b.allowed
	out.Throttled = b.throttled
	if len(b.byReason) > 0 {
		out.ByReason = make(map[Reason]uint64, len(b.byReason))
		maps.Copy(out.ByReason, b.byReason)
	}
	return out
}
