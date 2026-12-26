package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

var (
	// ErrDrainIncomplete 表示 drain 在 ctx 到期前没有完成；错误同时实现
	// DrainIncompleteError，可用 errors.Is(err, context.DeadlineExceeded) 区分原因。
	ErrDrainIncomplete = errors.New("runtime: drain incomplete")
	// ErrNotOwned 表示本节点当前没有持有该账号。
	ErrNotOwned = errors.New("runtime: account not owned")
)

// DrainPhase 是账号 handover 状态机状态（#236）。
type DrainPhase string

const (
	// DrainPhaseRunning 表示账号由本节点持有并正常 intake。
	DrainPhaseRunning DrainPhase = "running"
	// DrainPhaseDraining 表示 intake 已停止，正在排空 chat/spool/outbox。
	DrainPhaseDraining DrainPhase = "draining"
	// DrainPhaseDrained 表示排空完成，可以立即释放租约。
	DrainPhaseDrained DrainPhase = "drained"
	// DrainPhaseStopped 表示运行时资源已关闭。
	DrainPhaseStopped DrainPhase = "stopped"
)

// Drain 的阶段名，写入 DrainIncompleteError.Stage 与审计日志。
const (
	// DrainStageStart 是等待并发 startOne 清理/释放租约的阶段（#637）。
	DrainStageStart    = "start"
	DrainStageSources  = "sources"
	DrainStageDispatch = "dispatch"
	DrainStageChats    = "chats"
	DrainStageSpool    = "spool"
	DrainStageOutbox   = "outbox"
)

// spoolDrainInterval 是等待 spool pending 归零的轮询间隔。
const spoolDrainInterval = 10 * time.Millisecond

// DrainResult 是一次账号 drain 的结果；同时写入 admin/metrics/审计日志。
type DrainResult struct {
	Account         identity.AccountRef `json:"account"`
	Phase           DrainPhase          `json:"phase"`
	Reason          string              `json:"reason,omitempty"`
	Epoch           uint64              `json:"epoch"`
	NextEpoch       uint64              `json:"next_epoch"`
	StartedAt       time.Time           `json:"started_at,omitzero"`
	FinishedAt      time.Time           `json:"finished_at,omitzero"`
	DurationSeconds float64             `json:"duration_seconds"`
	SpoolPending    uint64              `json:"spool_pending"`
	OutboxPending   int                 `json:"outbox_pending"`
	Error           string              `json:"error,omitempty"`
}

// DrainStatus 是 AccountStatus 暴露的 handover 状态快照（#236）。
type DrainStatus struct {
	Phase           DrainPhase `json:"phase"`
	Reason          string     `json:"reason,omitempty"`
	StartedAt       time.Time  `json:"started_at,omitzero"`
	FinishedAt      time.Time  `json:"finished_at,omitzero"`
	DurationSeconds float64    `json:"duration_seconds"`
	Epoch           uint64     `json:"epoch"`
	NextEpoch       uint64     `json:"next_epoch"`
	SpoolPending    uint64     `json:"spool_pending"`
	OutboxPending   int        `json:"outbox_pending"`
	Error           string     `json:"error,omitempty"`
}

// DrainIncompleteError 表示 drain 在指定阶段被 ctx 中断。
//
// 这是一个部分 drain 状态：intake 已停止、效果通道仍然可用，但租约尚未释放。
// 调用方可以重试 Drain（幂等，会从剩余阶段继续），或在放弃时调用 Stop。
type DrainIncompleteError struct {
	Account       identity.AccountRef
	Stage         string
	SpoolPending  uint64
	OutboxPending int
	Err           error
}

// Error 实现 error。
func (e *DrainIncompleteError) Error() string {
	return fmt.Sprintf("runtime: drain %s incomplete at %s (spool_pending=%d outbox_pending=%d): %v",
		e.Account.Key(), e.Stage, e.SpoolPending, e.OutboxPending, e.Err)
}

// Unwrap 返回底层错误（通常是 context.DeadlineExceeded/Canceled）。
func (e *DrainIncompleteError) Unwrap() error { return e.Err }

// Is 让 errors.Is(err, ErrDrainIncomplete) 成立。
func (e *DrainIncompleteError) Is(target error) bool { return target == ErrDrainIncomplete }

// drainState 是 Runtime 独占的 drain 执行状态（#626）。
//
// 所有字段只在 Runtime.mu 下读写；AccountManager 不保存副本，只通过
// Runtime.DrainSnapshot / DrainPhase 观察，从而保证直接 Runtime.Drain 与
// AccountManager.Status/Draining 在任何观察点一致。
type drainState struct {
	phase    DrainPhase
	started  time.Time
	finished time.Time
	err      string
}

func (s *drainState) resetForStart() {
	s.phase = DrainPhaseRunning
	s.started = time.Time{}
	s.finished = time.Time{}
	s.err = ""
}

// DrainSnapshot 是不可变的 drain 状态快照（#626）。
type DrainSnapshot struct {
	Phase           DrainPhase `json:"phase"`
	Reason          string     `json:"reason,omitempty"`
	StartedAt       time.Time  `json:"started_at,omitzero"`
	FinishedAt      time.Time  `json:"finished_at,omitzero"`
	DurationSeconds float64    `json:"duration_seconds"`
	SpoolPending    uint64     `json:"spool_pending"`
	OutboxPending   int        `json:"outbox_pending"`
	Error           string     `json:"error,omitempty"`
}

// drainPhaseLocked 在持有 r.mu 时根据 stopped/phase 计算对外 phase。
func (r *Runtime) drainPhaseLocked() DrainPhase {
	switch {
	case r.drain.phase == "":
		return DrainPhaseRunning
	case r.stopped && r.drain.phase != DrainPhaseDrained:
		return DrainPhaseStopped
	default:
		return r.drain.phase
	}
}

// DrainPhase 返回当前 handover 状态。
func (r *Runtime) DrainPhase() DrainPhase {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.drainPhaseLocked()
}

// DrainSnapshot 返回 Runtime 当前 drain 状态的不可变快照（#626）。
func (r *Runtime) DrainSnapshot() DrainSnapshot {
	if r == nil {
		return DrainSnapshot{Phase: DrainPhaseRunning}
	}
	r.mu.Lock()
	phase := r.drainPhaseLocked()
	started := r.drain.started
	finished := r.drain.finished
	errText := r.drain.err
	r.mu.Unlock()
	snap := DrainSnapshot{
		Phase:      phase,
		StartedAt:  started.UTC(),
		FinishedAt: finished.UTC(),
		Error:      errText,
	}
	if phase != DrainPhaseRunning {
		snap.Reason = lease.ReasonDrained
	}
	if !started.IsZero() && !finished.IsZero() {
		if d := finished.Sub(started); d > 0 {
			snap.DurationSeconds = d.Seconds()
		}
	}
	snap.SpoolPending, snap.OutboxPending = r.drainProgress(context.Background())
	return snap
}

// OutboxPending 返回本进程 outbox 待处理效果数；未实现 PendingReporter 时为 0。
func (r *Runtime) OutboxPending() int {
	reporter, ok := r.cfg.Outbox.(effect.PendingReporter)
	if !ok {
		return 0
	}
	return reporter.Pending()
}

// Drain 执行计划内 handover：停止 intake，排空 chat/spool/outbox，然后返回。
//
// 它不会释放租约——租约由 AccountManager.Drain 在 Drain 成功后立即释放，
// 保证 “排空 -> Release” 之间不会出现两个 owner。Drain 可以在 ctx 超时后重试：
// 已停止的 intake 不会恢复，剩余阶段从当前状态继续。
//
// 效果通道在 Drain 期间保持可用，已排队 handler 的 Emit 不会因 drain 被拒绝；
// 只有 Stop 才会关闭 outbox。
func (r *Runtime) Drain(ctx context.Context) (DrainResult, error) {
	r.drainMu.Lock()
	defer r.drainMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}

	started := r.cfg.Primitives.Now()
	res := DrainResult{
		Account:   r.cfg.Account,
		Reason:    lease.ReasonDrained,
		StartedAt: started.UTC(),
	}

	r.mu.Lock()
	res.Epoch = r.epoch.Load()
	res.NextEpoch = res.Epoch + 1
	if r.stopped {
		r.mu.Unlock()
		res.Phase = DrainPhaseStopped
		return r.finishDrainResult(res, started), nil
	}
	if !r.active {
		switch r.drain.phase {
		case DrainPhaseDrained, DrainPhaseStopped:
			// prepared 或已经完整 drain 过：没有 intake/在途事件需要排空。
			r.mu.Unlock()
			res.Phase = r.drain.phase
			res.SpoolPending, res.OutboxPending = r.drainProgress(ctx)
			return r.finishDrainResult(res, started), nil
		case DrainPhaseDraining:
			// ctx 超时后的重试：intake 已停止，继续等待剩余阶段。
		default:
			r.drain.phase = DrainPhaseDrained
			r.drain.finished = r.cfg.Primitives.Now()
			r.mu.Unlock()
			res.Phase = DrainPhaseDrained
			res.SpoolPending, res.OutboxPending = r.drainProgress(ctx)
			return r.finishDrainResult(res, started), nil
		}
	} else {
		r.drain.phase = DrainPhaseDraining
		if r.drain.started.IsZero() {
			r.drain.started = started
		}
		r.drain.err = ""
		// Ready 立即变为 false：节点不再接收新流量，但 runtime 仍可处理已排队事件。
		r.active = false
	}
	sourceCancel := r.sourceCancel
	chats := r.chats
	r.mu.Unlock()

	// #759：立即关闭直接 append 入口并等待在途 Append 完成后才继续；
	// 之后到达的 webhook 直接 append 返回 spool.ErrDraining（适配器 503）。
	if gate, ok := r.cfg.Spool.(interface{ BeginDrain() }); ok {
		gate.BeginDrain()
	}

	// 1. 停止 intake：取消 source 读取循环，保留 spool/chat/outbox 运行。
	if sourceCancel != nil {
		sourceCancel()
	}
	if err := r.waitSources(ctx); err != nil {
		return r.drainIncomplete(ctx, res, DrainStageSources, err, started)
	}

	// 2. 关闭 dispatch 并等待已 append 的事件全部转交 chat 队列。
	r.mu.Lock()
	dispatch := r.closeDispatchLocked()
	r.mu.Unlock()
	if dispatch != nil {
		close(dispatch)
	}
	r.notifyDrainStage(DrainStageDispatch)
	if err := waitGroup(ctx, &r.dispatchWG); err != nil {
		return r.drainIncomplete(ctx, res, DrainStageDispatch, err, started)
	}
	// #638：dispatch 队列中的事件可能因目标 chat 队列满而进入 admission waiter；
	// 必须等它们真正交给 chat 队列后才能进入 chats 阶段。
	if err := waitGroup(ctx, &r.admissionWG); err != nil {
		return r.drainIncomplete(ctx, res, DrainStageDispatch, err, started)
	}

	// 3. 等待所有 chat 队列与在途 handler 完成（有界于 ctx）。
	if chats != nil {
		r.notifyDrainStage(DrainStageChats)
		if err := chats.WaitIdle(ctx); err != nil {
			return r.drainIncomplete(ctx, res, DrainStageChats, err, started)
		}
	}

	// 4. 等待 spool pending 归零（handler 成功提交，或 decode 失败显式 commit）。
	// #759：chats idle 后仍存在非 handler failure 的 pending 记录（例如 drain
	// 前落入 spool 但未进入 dispatch 的 direct append）时先做一次有界 orphan
	// replay；失败记录保持未提交，避免误提交。
	r.notifyDrainStage(DrainStageSpool)
	if err := r.recoverOrphanedPending(ctx); err != nil {
		return r.drainIncomplete(ctx, res, DrainStageSpool, err, started)
	}
	if err := r.waitSpoolEmpty(ctx); err != nil {
		return r.drainIncomplete(ctx, res, DrainStageSpool, err, started)
	}

	// 5. 等待 outbox 排空；分布式 outbox 只保证本实例在途效果结束。
	r.notifyDrainStage(DrainStageOutbox)
	if err := r.waitOutboxIdle(ctx); err != nil {
		return r.drainIncomplete(ctx, res, DrainStageOutbox, err, started)
	}
	// #759：与 Emit 的 ownMu 读写锁同步，永久关闭 effectsReady 后再确认一次
	// outbox idle；Drain 返回后 Emit 一律 ErrNotActive，不会漏下 race 入队效果。
	r.ownMu.Lock()
	r.effectsReady.Store(false)
	r.ownMu.Unlock()
	if err := r.waitOutboxIdle(ctx); err != nil {
		return r.drainIncomplete(ctx, res, DrainStageOutbox, err, started)
	}

	r.mu.Lock()
	if r.stopped {
		r.drain.phase = DrainPhaseStopped
	} else {
		r.drain.phase = DrainPhaseDrained
		r.drain.finished = r.cfg.Primitives.Now()
	}
	phase := r.drain.phase
	lifetimeCancel := r.lifetimeCancel
	r.mu.Unlock()
	if phase == DrainPhaseDrained && lifetimeCancel != nil {
		// Drain 成功完成才取消运行期 lifetime；未完成/可重试的 drain 仍保留
		// outbox/lifecycle 以便继续排空或恢复（#534）。
		lifetimeCancel()
	}
	res.Phase = phase
	res.SpoolPending, res.OutboxPending = r.drainProgress(ctx)
	return r.finishDrainResult(res, started), nil
}

// notifyDrainStage 通知测试钩子已进入指定 Drain 阶段。
func (r *Runtime) notifyDrainStage(stage string) {
	if r.drainStageHook != nil {
		r.drainStageHook(stage)
	}
}

// waitSources 等待所有 source 读取协程退出；ctx 到期返回其错误。
func (r *Runtime) waitSources(ctx context.Context) error {
	r.notifyDrainStage(DrainStageSources)
	return waitGroup(ctx, &r.wg)
}

// waitGroup 在独立 goroutine 中等待 wg，允许 ctx 中断等待。
func waitGroup(ctx context.Context, wg *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitSpoolEmpty 轮询 spool pending，直到为 0 或 ctx 到期。
// 实现 spool.PendingCounter 的共享后端（Redis Stream）使用权威 pending（#636）；
// 查询错误不会当作 0，而是重试到 ctx 到期并返回 incomplete。
func (r *Runtime) waitSpoolEmpty(ctx context.Context) error {
	if r.cfg.Spool == nil {
		return nil
	}
	counter, authoritative := r.cfg.Spool.(spool.PendingCounter)
	ticker := time.NewTicker(spoolDrainInterval)
	defer ticker.Stop()
	reported := false
	var lastErr error
	for {
		var pending uint64
		if authoritative {
			n, err := counter.PendingCount(ctx)
			if err != nil {
				lastErr = err
				if ctx.Err() == nil && !reported {
					reported = true
					r.report(fmt.Errorf("runtime: spool pending: %w", err))
				}
			} else {
				lastErr = nil
				pending = n
			}
		} else {
			pending = r.cfg.Spool.Stats().Pending
		}
		if authoritative {
			if lastErr == nil && pending == 0 {
				return nil
			}
		} else if pending == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("%w (spool pending: %v)", ctx.Err(), lastErr)
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// recoverOrphanedPending 在 chats idle 后重放 spool 中未提交且非 handler failure
// 的记录（#759）；由 drain 的 spool 阶段调用，返回后由 waitSpoolEmpty 判定最终状态。
func (r *Runtime) recoverOrphanedPending(ctx context.Context) error {
	if r.cfg.Spool == nil {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pending, err := r.drainSpoolPending(ctx)
		if err != nil {
			return err
		}
		if pending == 0 {
			return nil
		}
		ch, err := r.cfg.Spool.Replay(ctx)
		if err != nil {
			return fmt.Errorf("runtime: orphan replay: %w", err)
		}
		processed := 0
		seen := make(map[transport.Receipt]struct{})
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case d, ok := <-ch:
				if !ok {
					goto replayed
				}
				if r.isFailedReceipt(d.Receipt) {
					continue
				}
				if _, dup := seen[d.Receipt]; dup {
					continue
				}
				seen[d.Receipt] = struct{}{}
				r.dispatchOne(ctx, dispatchItem{
					ctx:      ctx,
					delivery: d,
					stored:   spool.Stored{Receipt: d.Receipt, Seq: d.Seq, Pos: d.Pos},
				})
				processed++
			}
		}
	replayed:
		if processed == 0 {
			// 剩余 pending 全部是 handler failure（或空 replay）：保持 incomplete 语义。
			return nil
		}
		if err := waitGroup(ctx, &r.admissionWG); err != nil {
			return err
		}
		if r.chats != nil {
			if err := r.chats.WaitIdle(ctx); err != nil {
				return err
			}
		}
		// 再检查 pending；若仍有 pending 循环下一轮，但失败记录会被跳过。
		next, err := r.drainSpoolPending(ctx)
		if err != nil {
			return err
		}
		if next >= pending && next > 0 {
			// 没有观测到进展（例如提交失败/失败标记）：交给 waitSpoolEmpty 按 ctx 语义处理。
			return nil
		}
	}
}

func (r *Runtime) drainSpoolPending(ctx context.Context) (uint64, error) {
	if r.cfg.Spool == nil {
		return 0, nil
	}
	if counter, ok := r.cfg.Spool.(spool.PendingCounter); ok {
		return counter.PendingCount(ctx)
	}
	return r.cfg.Spool.Stats().Pending, nil
}

// waitOutboxIdle 等待 outbox 实现的可选 IdleWaiter；没有该接口时视为已排空。
func (r *Runtime) waitOutboxIdle(ctx context.Context) error {
	if r.cfg.Outbox == nil {
		return nil
	}
	waiter, ok := r.cfg.Outbox.(effect.IdleWaiter)
	if !ok {
		return nil
	}
	return waiter.WaitIdle(ctx)
}

// drainProgress 返回 spool/outbox 的待处理计数，供结果与超时诊断使用。
func (r *Runtime) drainProgress(ctx context.Context) (uint64, int) {
	var spoolPending uint64
	if r.cfg.Spool != nil {
		if counter, ok := r.cfg.Spool.(spool.PendingCounter); ok {
			queryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), spoolPendingQueryTimeout)
			n, err := counter.PendingCount(queryCtx)
			cancel()
			if err == nil {
				spoolPending = n
			} else {
				spoolPending = r.cfg.Spool.Stats().Pending
			}
		} else {
			spoolPending = r.cfg.Spool.Stats().Pending
		}
	}
	var outboxPending int
	if reporter, ok := r.cfg.Outbox.(effect.PendingReporter); ok {
		outboxPending = reporter.Pending()
	}
	return spoolPending, outboxPending
}

// drainIncomplete 构造部分 drain 结果与类型化错误。
func (r *Runtime) drainIncomplete(ctx context.Context, res DrainResult, stage string, cause error, started time.Time) (DrainResult, error) {
	res.SpoolPending, res.OutboxPending = r.drainProgress(ctx)
	r.mu.Lock()
	r.drain.err = cause.Error()
	res.Phase = r.drainPhaseLocked()
	r.mu.Unlock()
	finish := r.finishDrainResult(res, started)
	return finish, &DrainIncompleteError{
		Account:       r.cfg.Account,
		Stage:         stage,
		SpoolPending:  res.SpoolPending,
		OutboxPending: res.OutboxPending,
		Err:           cause,
	}
}

// finishDrainResult 填充完成时间与耗时。
func (r *Runtime) finishDrainResult(res DrainResult, started time.Time) DrainResult {
	finished := r.cfg.Primitives.Now()
	res.FinishedAt = finished.UTC()
	res.DurationSeconds = finished.Sub(started).Seconds()
	return res
}
