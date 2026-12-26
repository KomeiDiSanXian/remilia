package qos

import (
	"context"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/delivery"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

// GuardedSpool 在 spool.Append 之前做 per-account 配额检查。
//
// reject 模式在超配额时让 Append 返回 *QuotaError（errors.Is(err,
// ErrQuotaExceeded)），调用方映射为 HTTP 503；wait 模式在 Append 内阻塞等待
// 配额恢复，ctx 取消时返回 ctx.Err()，让 webhook 入口以有界等待和 503 形成
// 反压。runtime 与直接 append 的 webhook 适配器必须共享同一个 GuardedSpool
// （#533）：适配器完成持久化后投递到 runtime source，runtime 再次经过同一
// receipt 的 Append 时只做内层去重、不重复扣配额。
//
// Guard 在 limiter 为 nil 或未配置配额时直接返回 inner，不产生包装开销。
type GuardedSpool struct {
	inner   spool.Spool
	limiter *Limiter
	account identity.AccountRef
	mode    OverQuota

	mu sync.Mutex
	// accepted 记录已成功持久化、尚未 Commit 的 receipt；同 receipt 的后续
	// Append（webhook 适配器写入后 runtime 再写、平台重投）不再重复扣配额。
	// Commit 成功后移除，避免无界增长。
	accepted map[delivery.Receipt]struct{}
	// inflight 串行化同 receipt 的并发 Append，避免两个请求同时错过 accepted
	// 后重复消费配额；等待者在前一次失败后重新尝试获取配额。
	inflight map[delivery.Receipt]chan struct{}
}

var _ spool.Spool = (*GuardedSpool)(nil)

// Guard 包装 spool 为 reject 模式；nil limiter 或未启用配额时原样返回。
//
// 保留既有默认语义；wait 模式使用 GuardWithMode。
func Guard(inner spool.Spool, limiter *Limiter, account identity.AccountRef) spool.Spool {
	return GuardWithMode(inner, limiter, account, OverQuotaReject)
}

// GuardWithMode 按配额用尽行为包装 spool；nil limiter 或未启用配额时原样返回。
//
// 对相同 limiter/account/mode 已包装的 spool 幂等返回原值，避免 app 与
// runtime 分别包装导致重复扣配额（#533）。
func GuardWithMode(inner spool.Spool, limiter *Limiter, account identity.AccountRef, mode OverQuota) spool.Spool {
	if inner == nil || limiter == nil || !limiter.Enabled() {
		return inner
	}
	switch mode {
	case OverQuotaWait, OverQuotaReject:
	default:
		mode = OverQuotaReject
	}
	if g := existingGuarded(inner); g != nil && g.limiter == limiter && g.account == account && g.mode == mode {
		return inner
	}
	return &GuardedSpool{
		inner:   inner,
		limiter: limiter,
		account: account,
		mode:    mode,
	}
}

// existingGuarded 沿 Unwrap 链查找已有 GuardedSpool，使外层包装（如
// spool.DrainGate）不导致 runtime 重复扣配额（#759）。
func existingGuarded(inner spool.Spool) *GuardedSpool {
	switch v := inner.(type) {
	case *GuardedSpool:
		return v
	case interface{ Unwrap() spool.Spool }:
		return existingGuarded(v.Unwrap())
	default:
		return nil
	}
}

// Append 先做配额检查（reject 立即拒绝 / wait 阻塞等待），再持久化。
func (g *GuardedSpool) Append(ctx context.Context, d delivery.Delivery) (spool.Stored, error) {
	if d.Receipt == "" {
		// 空 receipt 交给内层 spool 返回原有错误，不登记到去重表。
		return g.inner.Append(ctx, d)
	}
	for {
		accepted, wait, owner := g.enterAppend(d.Receipt)
		if accepted {
			// 同 receipt 已持久化：只调用内层 Append 走 receipt 去重，不扣配额。
			return g.inner.Append(ctx, d)
		}
		if !owner {
			// 同 receipt 的另一个 Append 正在进行；等待其结束后重试，
			// 以便成功时走 accepted 快路径，失败时重新尝试获取配额。
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return spool.Stored{}, ctx.Err()
			}
		}
		if err := g.acquire(ctx); err != nil {
			g.finishAppend(d.Receipt, false)
			return spool.Stored{}, err
		}
		stored, err := g.inner.Append(ctx, d)
		g.finishAppend(d.Receipt, err == nil)
		if err != nil {
			return spool.Stored{}, err
		}
		return stored, nil
	}
}

// enterAppend 返回 receipt 是否已 accepted、等待中的信号或本次是否成为 owner。
func (g *GuardedSpool) enterAppend(receipt delivery.Receipt) (accepted bool, wait <-chan struct{}, owner bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.accepted[receipt]; ok {
		return true, nil, false
	}
	if ch, ok := g.inflight[receipt]; ok {
		return false, ch, false
	}
	if g.inflight == nil {
		g.inflight = make(map[delivery.Receipt]chan struct{})
	}
	ch := make(chan struct{})
	g.inflight[receipt] = ch
	return false, nil, true
}

// finishAppend 记录成功 receipt 并唤醒等待同一 receipt 的 Append。
func (g *GuardedSpool) finishAppend(receipt delivery.Receipt, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ok {
		if g.accepted == nil {
			g.accepted = make(map[delivery.Receipt]struct{})
		}
		g.accepted[receipt] = struct{}{}
	}
	if ch := g.inflight[receipt]; ch != nil {
		delete(g.inflight, receipt)
		close(ch)
	}
}

// acquire 按模式获取一个入口配额。
func (g *GuardedSpool) acquire(ctx context.Context) error {
	if g.mode == OverQuotaWait {
		_, err := g.limiter.Acquire(ctx, g.account)
		return err
	}
	return g.limiter.Allow(g.account)
}

// Read 实现 spool.Spool。
func (g *GuardedSpool) Read(ctx context.Context, from delivery.Pos) ([]delivery.Delivery, error) {
	return g.inner.Read(ctx, from)
}

// Commit 实现 spool.Spool；成功后清理已提交 receipt 的配额去重记录。
func (g *GuardedSpool) Commit(ctx context.Context, receipt delivery.Receipt) error {
	if err := g.inner.Commit(ctx, receipt); err != nil {
		return err
	}
	g.mu.Lock()
	delete(g.accepted, receipt)
	g.mu.Unlock()
	return nil
}

// Replay 实现 spool.Spool。
func (g *GuardedSpool) Replay(ctx context.Context) (<-chan delivery.Delivery, error) {
	return g.inner.Replay(ctx)
}

// Stats 实现 spool.Spool。
func (g *GuardedSpool) Stats() spool.Stats { return g.inner.Stats() }

// Unwrap 返回被包装的 spool，供可选接口（如 spool.Historian）使用。
func (g *GuardedSpool) Unwrap() spool.Spool { return g.inner }
