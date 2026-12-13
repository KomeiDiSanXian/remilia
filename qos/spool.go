package qos

import (
	"context"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// GuardedSpool 在 spool.Append 之前做 per-account 配额检查。
//
// 它适合“失败可以返回 503、由平台重投”的入口（例如 transport/webhook）：
// 超配额时 Append 返回 *QuotaError（errors.Is(err, ErrQuotaExceeded)），
// 调用方映射为 HTTP 503。runtime 默认使用 Limiter.Acquire 等待配额，
// 因为推送型适配器的 Nack 是 no-op，立即拒绝会丢事件。
//
// Guard 在 limiter 为 nil 或未配置配额时直接返回 inner，不产生包装开销。
type GuardedSpool struct {
	inner   spool.Spool
	limiter *Limiter
	account identity.AccountRef
}

var _ spool.Spool = (*GuardedSpool)(nil)

// Guard 包装 spool；nil limiter 或未启用配额时原样返回。
func Guard(inner spool.Spool, limiter *Limiter, account identity.AccountRef) spool.Spool {
	if inner == nil || limiter == nil || !limiter.Enabled() {
		return inner
	}
	return &GuardedSpool{inner: inner, limiter: limiter, account: account}
}

// Append 先检查配额，再持久化。
func (g *GuardedSpool) Append(ctx context.Context, d transport.Delivery) (spool.Stored, error) {
	if err := g.limiter.Allow(g.account); err != nil {
		return spool.Stored{}, err
	}
	return g.inner.Append(ctx, d)
}

// Read 实现 spool.Spool。
func (g *GuardedSpool) Read(ctx context.Context, from transport.Pos) ([]transport.Delivery, error) {
	return g.inner.Read(ctx, from)
}

// Commit 实现 spool.Spool。
func (g *GuardedSpool) Commit(ctx context.Context, receipt transport.Receipt) error {
	return g.inner.Commit(ctx, receipt)
}

// Replay 实现 spool.Spool。
func (g *GuardedSpool) Replay(ctx context.Context) (<-chan transport.Delivery, error) {
	return g.inner.Replay(ctx)
}

// Stats 实现 spool.Spool。
func (g *GuardedSpool) Stats() spool.Stats { return g.inner.Stats() }

// Unwrap 返回被包装的 spool，供可选接口（如 spool.Historian）使用。
func (g *GuardedSpool) Unwrap() spool.Spool { return g.inner }
