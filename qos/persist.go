package qos

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	defaultPersistNamespace = "qos"
	persistSchemaVersion    = 1
	maxPersistAttempts      = 128
)

var (
	// ErrQuotaStateUnavailable 表示配额状态持久化后端失败或损坏；Acquire/Allow
	// 会 fail closed，绝不静默重置配额。
	ErrQuotaStateUnavailable = errors.New("qos: quota state unavailable")
	// ErrNotOwner 表示当前节点不再持有账号 lease，不能修改持久化配额状态。
	ErrNotOwner = errors.New("qos: quota state owner is not active")
	// ErrStaleOwner 表示持久化记录已属于更高 epoch，旧持有者提交被 fencing 拒绝。
	ErrStaleOwner = errors.New("qos: stale quota state owner or epoch")
)

// Ownership 是 qos 持久化配额状态所需的最小 lease fencing 视图（#630）。
//
// runtime.LeaseFence 与 scheduler.Ownership 满足该接口。
type Ownership interface {
	Epoch() uint64
	Owned() bool
}

type persistState struct {
	store     state.Store
	namespace string
	ownership Ownership
}

// WithState 为 Limiter 启用账号级持久化配额状态（#630）。
//
// 记录以 CAS 原子更新并携带 lease epoch：drain/resume/restart 或 failover
// 后新 Limiter 从同一 state.Store 恢复 daily_used/token bucket/throttle 统计。
// ownership 非空时要求当前 epoch 大于等于持久化 epoch 且仍持有 lease；
// 旧所有者提交会被 ErrNotOwner/ErrStaleOwner 拒绝。
func WithState(store state.Store, ownership Ownership) Option {
	return func(l *Limiter) {
		if l == nil {
			return
		}
		if store == nil {
			return
		}
		ns := defaultPersistNamespace
		if l.persist != nil && l.persist.namespace != "" {
			ns = l.persist.namespace
		}
		l.persist = &persistState{store: store, namespace: ns, ownership: ownership}
	}
}

// WithStateNamespace 设置持久化配额状态使用的 state namespace（默认 "qos"）。
func WithStateNamespace(namespace string) Option {
	return func(l *Limiter) {
		if l == nil {
			return
		}
		namespace = trimSpace(namespace)
		if namespace == "" {
			return
		}
		if l.persist == nil {
			l.persist = &persistState{namespace: namespace}
		} else {
			l.persist.namespace = namespace
		}
	}
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

type persistedBucket struct {
	Schema       int               `json:"schema"`
	Account      string            `json:"account"`
	Day          string            `json:"day"`
	Tokens       float64           `json:"tokens"`
	LastUnixNano int64             `json:"last_unix_nano"`
	DailyUsed    int64             `json:"daily_used"`
	Allowed      uint64            `json:"allowed"`
	Throttled    uint64            `json:"throttled"`
	ByReason     map[string]uint64 `json:"by_reason,omitempty"`
	Epoch        uint64            `json:"epoch,omitempty"`
}

func (l *Limiter) persistNamespace() string {
	if l.persist != nil && l.persist.namespace != "" {
		return l.persist.namespace
	}
	return defaultPersistNamespace
}

func (l *Limiter) persistKey(ref identity.AccountRef) string {
	return "bucket/" + ref.Key()
}

func persistedFromBucket(ref identity.AccountRef, b *bucket, now time.Time, epoch uint64) persistedBucket {
	day := b.day
	if day.IsZero() {
		day = utcDay(now)
	}
	var byReason map[string]uint64
	if len(b.byReason) > 0 {
		byReason = make(map[string]uint64, len(b.byReason))
		for reason, count := range b.byReason {
			byReason[string(reason)] = count
		}
	}
	last := b.last
	if last.IsZero() {
		last = now
	}
	return persistedBucket{
		Schema:       persistSchemaVersion,
		Account:      ref.Key(),
		Day:          day.UTC().Format("2006-01-02"),
		Tokens:       b.tokens,
		LastUnixNano: last.UTC().UnixNano(),
		DailyUsed:    b.dailyUsed,
		Allowed:      b.allowed,
		Throttled:    b.throttled,
		ByReason:     byReason,
		Epoch:        epoch,
	}
}

func bucketFromPersisted(pb persistedBucket) *bucket {
	b := &bucket{
		tokens:    pb.Tokens,
		day:       time.Time{},
		dailyUsed: pb.DailyUsed,
		allowed:   pb.Allowed,
		throttled: pb.Throttled,
		byReason:  make(map[Reason]uint64, len(pb.ByReason)),
	}
	if parsed, err := time.Parse("2006-01-02", pb.Day); err == nil {
		b.day = parsed.UTC()
	}
	if pb.LastUnixNano > 0 {
		b.last = time.Unix(0, pb.LastUnixNano).UTC()
	}
	for reason, count := range pb.ByReason {
		b.byReason[Reason(reason)] = count
	}
	return b
}

func cloneBucket(b *bucket) *bucket {
	if b == nil {
		return nil
	}
	out := *b
	if len(b.byReason) > 0 {
		out.byReason = make(map[Reason]uint64, len(b.byReason))
		maps.Copy(out.byReason, b.byReason)
	}
	return &out
}

func (l *Limiter) ownershipEpoch() uint64 {
	if l.persist == nil || l.persist.ownership == nil {
		return 0
	}
	return l.persist.ownership.Epoch()
}

func (l *Limiter) checkOwnership(epoch uint64) error {
	if l.persist == nil || l.persist.ownership == nil {
		return nil
	}
	ownership := l.persist.ownership
	cur := ownership.Epoch()
	if !ownership.Owned() {
		return ErrNotOwner
	}
	if epoch > cur {
		return fmt.Errorf("%w: stored epoch %d > current %d", ErrStaleOwner, epoch, cur)
	}
	return nil
}

// allowPersistent 在持久化配额状态上执行一次 CAS 原子配额检查/更新。
func (l *Limiter) allowPersistent(ctx context.Context, ref identity.AccountRef, now time.Time, record bool) (time.Duration, error) {
	if !l.cfg.QuotaEnabled() {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if l.persist == nil || l.persist.store == nil {
		return l.allowQuiet(ref, now, record)
	}
	l.persistMu.Lock()
	defer l.persistMu.Unlock()

	ns := l.persistNamespace()
	key := l.persistKey(ref)
	for range maxPersistAttempts {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		raw, err := l.persist.store.Get(ctx, ns, key)
		missing := errors.Is(err, state.ErrNotFound)
		if err != nil && !missing {
			return 0, fmt.Errorf("%w: load: %w", ErrQuotaStateUnavailable, err)
		}
		var pb persistedBucket
		if !missing {
			if len(raw) > 0 {
				if uerr := jsonx.Unmarshal(raw, &pb); uerr != nil {
					return 0, fmt.Errorf("%w: decode: %w", ErrQuotaStateUnavailable, uerr)
				}
			}
			if pb.Schema != 0 && pb.Schema != persistSchemaVersion {
				return 0, fmt.Errorf("%w: unsupported schema %d", ErrQuotaStateUnavailable, pb.Schema)
			}
			if pb.Account != "" && pb.Account != ref.Key() {
				return 0, fmt.Errorf("%w: account mismatch %q", ErrQuotaStateUnavailable, pb.Account)
			}
		}
		// #895：缺失记录创建与已有记录更新都必须先校验 lease 所有权/epoch，
		// 失租或自围栏的旧 owner 不得评估并 CAS 创建持久化配额状态。
		if oerr := l.checkOwnership(pb.Epoch); oerr != nil {
			return 0, oerr
		}
		if missing {
			raw = nil
			pb = persistedBucket{
				Schema:       persistSchemaVersion,
				Account:      ref.Key(),
				Day:          utcDay(now).Format("2006-01-02"),
				Tokens:       float64(l.cfg.Burst),
				LastUnixNano: now.UTC().UnixNano(),
			}
		}

		b := bucketFromPersisted(pb)
		if b.last.IsZero() {
			b.last = now.UTC()
		}
		retry, allowErr := evaluateBucket(b, l.cfg, ref, now, record)
		nextEpoch := max(pb.Epoch, l.ownershipEpoch())
		next := persistedFromBucket(ref, b, now, nextEpoch)
		encoded, merr := jsonx.Marshal(next)
		if merr != nil {
			return 0, fmt.Errorf("%w: encode: %w", ErrQuotaStateUnavailable, merr)
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		ok, casErr := l.persist.store.CAS(ctx, ns, key, raw, encoded)
		if casErr != nil {
			return 0, fmt.Errorf("%w: cas: %w", ErrQuotaStateUnavailable, casErr)
		}
		if !ok {
			continue
		}
		l.mu.Lock()
		if l.accounts == nil {
			l.accounts = make(map[string]*bucket)
		}
		l.accounts[key] = cloneBucket(b)
		l.mu.Unlock()
		if allowErr != nil {
			return retry, allowErr
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%w: concurrent update contention", ErrQuotaStateUnavailable)
}

func (l *Limiter) persistentStats(ref identity.AccountRef) (AccountStats, bool) {
	out := AccountStats{
		Account:    ref,
		PerSecond:  l.cfg.PerSecond,
		Burst:      l.cfg.Burst,
		DailyQuota: l.cfg.DailyQuota,
	}
	if !l.cfg.QuotaEnabled() {
		return out, true
	}
	if l.persist == nil || l.persist.store == nil {
		return out, false
	}
	ctx := context.Background()
	raw, err := l.persist.store.Get(ctx, l.persistNamespace(), l.persistKey(ref))
	if errors.Is(err, state.ErrNotFound) {
		out.Tokens = float64(l.cfg.Burst)
		return out, true
	}
	if err != nil || len(raw) == 0 {
		return out, false
	}
	var pb persistedBucket
	if uerr := jsonx.Unmarshal(raw, &pb); uerr != nil || (pb.Schema != 0 && pb.Schema != persistSchemaVersion) {
		return out, false
	}
	if pb.Account != "" && pb.Account != ref.Key() {
		return out, false
	}
	now := l.now()
	b := bucketFromPersisted(pb)
	if b.last.IsZero() {
		b.last = now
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
	return out, true
}
