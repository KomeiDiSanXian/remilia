package spool

import (
	"context"
	"errors"
	"sync"

	deliverywire "github.com/KomeiDiSanXian/remilia/v2/delivery"
)

// ErrDraining 表示 spool 已进入 drain 状态，拒绝新的直接 Append。
var ErrDraining = errors.New("spool: draining")

// DrainGate 包装 Spool，在 BeginDrain 后拒绝新的 Append（#759）。
//
// BeginDrain 等待已经进入的在途 Append 完成后再返回，因此调用返回后
// 不会再有新的 direct append 写入底层 spool；Commit/Read/Replay/Stats 等
// 读/提交路径正常转发。适配器把 Append 错误映射为 5xx/503，由平台重投给
// 新 owner。
type DrainGate struct {
	inner Spool

	mu       sync.RWMutex
	draining bool
}

// NewDrainGate 包装 spool；inner 为 nil 时返回 nil。
func NewDrainGate(inner Spool) *DrainGate {
	if inner == nil {
		return nil
	}
	return &DrainGate{inner: inner}
}

// BeginDrain 原子关闭新 Append 入口并等待在途 Append 结束。
func (g *DrainGate) BeginDrain() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.draining = true
	g.mu.Unlock()
}

// Draining 报告 gate 是否已关闭。
func (g *DrainGate) Draining() bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.draining
}

// Append 在 drain 前转发；在途 Append 持读锁，BeginDrain 通过写锁等待其结束。
func (g *DrainGate) Append(ctx context.Context, d deliverywire.Delivery) (Stored, error) {
	if g == nil || g.inner == nil {
		return Stored{}, errors.New("spool: nil drain gate")
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.draining {
		return Stored{}, ErrDraining
	}
	return g.inner.Append(ctx, d)
}

// Read 实现 Spool。
func (g *DrainGate) Read(ctx context.Context, from deliverywire.Pos) ([]deliverywire.Delivery, error) {
	if g == nil || g.inner == nil {
		return nil, errors.New("spool: nil drain gate")
	}
	return g.inner.Read(ctx, from)
}

// Commit 实现 Spool。
func (g *DrainGate) Commit(ctx context.Context, receipt deliverywire.Receipt) error {
	if g == nil || g.inner == nil {
		return errors.New("spool: nil drain gate")
	}
	return g.inner.Commit(ctx, receipt)
}

// Replay 实现 Spool。
func (g *DrainGate) Replay(ctx context.Context) (<-chan deliverywire.Delivery, error) {
	if g == nil || g.inner == nil {
		return nil, errors.New("spool: nil drain gate")
	}
	return g.inner.Replay(ctx)
}

// Stats 实现 Spool。
func (g *DrainGate) Stats() Stats {
	if g == nil || g.inner == nil {
		return Stats{}
	}
	return g.inner.Stats()
}

// PendingCount 转发权威 PendingCounter（含 Unwrap 链），否则回退 Stats.Pending。
func (g *DrainGate) PendingCount(ctx context.Context) (uint64, error) {
	if g == nil || g.inner == nil {
		return 0, nil
	}
	if counter, ok := pendingCounter(g.inner); ok {
		return counter.PendingCount(ctx)
	}
	return g.inner.Stats().Pending, nil
}

func pendingCounter(inner Spool) (PendingCounter, bool) {
	switch v := inner.(type) {
	case PendingCounter:
		return v, true
	case interface{ Unwrap() Spool }:
		return pendingCounter(v.Unwrap())
	default:
		return nil, false
	}
}

// Unwrap 返回底层 spool。
func (g *DrainGate) Unwrap() Spool {
	if g == nil {
		return nil
	}
	return g.inner
}
