package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

// ManagerConfig 是 AccountManager 的配置。
type ManagerConfig struct {
	Leases         lease.Assigner
	LeaseTTL       time.Duration
	RenewInterval  time.Duration
	SelfFenceGrace time.Duration
	// NewRuntime 为每个账号创建运行时；必须返回已配置但未 Start 的实例。
	NewRuntime func(identity.AccountRef) (*Runtime, error)
	OnError    func(error)
	// StandbyPrepare 为 true 时在抢租约前预建并 Prepare 期望账号。
	StandbyPrepare bool
	// Placement 过滤本节点参与租约竞争的账号（#236）；零值允许所有账号。
	Placement PlacementPolicy
	// PlacementWatch 是可选的放置观察/再平衡配置（#430）；默认关闭，
	// 保持 Reconcile 的既有行为。
	PlacementWatch PlacementWatchConfig
	// OnPlacementSkip 在账号被放置策略跳过时调用；Reconcile 每轮都可能重复触发。
	OnPlacementSkip func(identity.AccountRef, string)
	// Primitives 是可注入的时间/随机/ID 原语（#441）；零值使用真实实现。
	Primitives clock.Source
}

// AccountManager 负责账号租约与运行时启停。
type AccountManager struct {
	cfg       ManagerConfig
	now       func() time.Time
	newTicker func(time.Duration) (<-chan time.Time, func())

	mu       sync.Mutex
	entries  map[string]*accountEntry
	desired  map[string]identity.AccountRef
	prepared map[string]*Runtime
	closed   bool
	// stopDone/stopErr 是一次 Stop 清理的完成信号与共享结果（#571），由 mu 保护。
	stopDone chan struct{}
	stopErr  error
	renewWG  sync.WaitGroup

	// drained 记录本节点主动 handover 过的账号：Reconcile 不再重新竞争，
	// 直到显式 Resume（#236）。
	drained map[string]bool
	// placement 保存最近一次放置判定，供 Status/admin 观测。
	placement map[string]PlacementStatus
	// drainResults 保存最近一次 drain 结果；账号释放后仍可观测。
	drainResults map[string]DrainResult
	// drainStats 是进程生命周期内的 drain/handover 累计指标。
	drainStats map[string]DrainAccountStats

	// placement watch/rebalance 状态（#430），均由 m.mu 保护。
	placementWatchRunning  bool
	placementTrackers      map[string]placementTracker
	placementPreview       map[string]placementTracker
	placementLastMove      map[string]time.Time
	placementMoving        map[string]bool
	placementLastEval      time.Time
	placementLastActions   []PlacementAction
	placementWatchCounters placementWatchCounters

	// afterRenewFailure 仅测试使用：一次续租失败完成 grace 判定后通知（未触发自围栏时）。
	afterRenewFailure func()
	// afterPlacementEval 仅测试使用：RunPlacementWatch 每次评估结束后通知。
	afterPlacementEval func()
}

type accountEntry struct {
	account identity.AccountRef
	lease   lease.Lease
	rt      *Runtime
	cancel  context.CancelFunc

	// drain 状态由 m.mu 保护（#236）。
	phase         DrainPhase
	drainStarted  time.Time
	drainFinished time.Time
	drainErr      string
}

type managerHooks struct {
	now                func() time.Time
	newTicker          func(time.Duration) (<-chan time.Time, func())
	afterRenewFailure  func()
	afterPlacementEval func()
}

func defaultManagerTicker(d time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(d)
	return ticker.C, ticker.Stop
}

// NewAccountManager 创建账号管理器。
func NewAccountManager(cfg ManagerConfig) (*AccountManager, error) {
	return newAccountManagerWithHooks(cfg, managerHooks{})
}

func newAccountManagerWithHooks(cfg ManagerConfig, hooks managerHooks) (*AccountManager, error) {
	if cfg.Leases == nil {
		return nil, errors.New("runtime: lease assigner is required")
	}
	if cfg.NewRuntime == nil {
		return nil, errors.New("runtime: runtime factory is required")
	}
	// #536：租约时序必须显式合法，不能静默替换 TTL/grace 或接受
	// renew >= ttl（否则租约可能在两次续约之间过期，产生 split-brain 窗口）。
	if cfg.LeaseTTL <= 0 {
		return nil, fmt.Errorf("runtime: lease ttl must be > 0, got %s", cfg.LeaseTTL)
	}
	if cfg.RenewInterval <= 0 {
		return nil, fmt.Errorf("runtime: lease renew interval must be > 0, got %s", cfg.RenewInterval)
	}
	if cfg.RenewInterval >= cfg.LeaseTTL {
		return nil, fmt.Errorf("runtime: lease renew interval %s must be less than lease ttl %s", cfg.RenewInterval, cfg.LeaseTTL)
	}
	if cfg.SelfFenceGrace < 0 {
		return nil, fmt.Errorf("runtime: self-fence grace must be >= 0, got %s", cfg.SelfFenceGrace)
	}
	if cfg.SelfFenceGrace >= cfg.LeaseTTL {
		return nil, fmt.Errorf("runtime: self-fence grace %s must be less than lease ttl %s", cfg.SelfFenceGrace, cfg.LeaseTTL)
	}
	if cfg.Placement.Capacity < 0 {
		return nil, errors.New("runtime: placement capacity must be >= 0")
	}
	if cfg.PlacementWatch.Enabled {
		if err := cfg.PlacementWatch.Normalize().Validate(); err != nil {
			return nil, err
		}
	}
	now := hooks.now
	if now == nil {
		if cfg.Primitives.Clock != nil {
			now = cfg.Primitives.Clock.Now
		} else {
			now = time.Now
		}
	}
	newTicker := hooks.newTicker
	if newTicker == nil {
		newTicker = defaultManagerTicker
	}
	return &AccountManager{
		cfg:                cfg,
		now:                now,
		newTicker:          newTicker,
		entries:            make(map[string]*accountEntry),
		desired:            make(map[string]identity.AccountRef),
		prepared:           make(map[string]*Runtime),
		drained:            make(map[string]bool),
		placement:          make(map[string]PlacementStatus),
		drainResults:       make(map[string]DrainResult),
		drainStats:         make(map[string]DrainAccountStats),
		placementTrackers:  make(map[string]placementTracker),
		placementPreview:   make(map[string]placementTracker),
		placementLastMove:  make(map[string]time.Time),
		placementMoving:    make(map[string]bool),
		afterRenewFailure:  hooks.afterRenewFailure,
		afterPlacementEval: hooks.afterPlacementEval,
	}, nil
}

// Prepare 为期望账号预建 runtime 并执行插件 Prepare，不抢租约、不连接 source。
func (m *AccountManager) Prepare(ctx context.Context, accounts []identity.AccountRef) error {
	var errs []error
	for _, account := range accounts {
		if err := account.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		key := account.Key()
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return ErrClosed
		}
		m.desired[key] = account
		if m.drained[key] {
			m.mu.Unlock()
			continue
		}
		_, owned := m.entries[key]
		_, prepared := m.prepared[key]
		m.mu.Unlock()
		if owned || prepared {
			continue
		}
		rt, err := m.cfg.NewRuntime(account)
		if err != nil {
			errs = append(errs, fmt.Errorf("runtime: prepare %s: %w", key, err))
			if m.cfg.OnError != nil {
				m.cfg.OnError(err)
			}
			continue
		}
		if err := rt.Prepare(ctx); err != nil {
			_ = rt.Stop(context.Background())
			errs = append(errs, fmt.Errorf("runtime: prepare %s: %w", key, err))
			if m.cfg.OnError != nil {
				m.cfg.OnError(err)
			}
			continue
		}
		m.mu.Lock()
		if m.closed || m.entries[key] != nil || m.drained[key] {
			m.mu.Unlock()
			_ = rt.Stop(context.Background())
			continue
		}
		m.prepared[key] = rt
		m.mu.Unlock()
	}
	return errors.Join(errs...)
}

// Start 为每个账号抢租约并启动运行时；已被其他 owner 持有的账号会跳过。
//
// Placement 会先过滤本节点不参与的账号；被跳过的账号不会抢租约，
// 只记录日志并在 Status 中标记原因（#236）。
func (m *AccountManager) Start(ctx context.Context, accounts []identity.AccountRef) error {
	m.mu.Lock()
	m.closed = false
	m.stopDone = nil
	m.stopErr = nil
	for _, account := range accounts {
		m.desired[account.Key()] = account
	}
	m.mu.Unlock()
	selected, _ := m.Placement(accounts)
	if m.cfg.StandbyPrepare {
		if err := m.Prepare(ctx, selected); err != nil {
			return err
		}
	}
	for _, account := range selected {
		key := account.Key()
		m.mu.Lock()
		skip := m.drained[key]
		m.mu.Unlock()
		if skip {
			continue
		}
		if err := m.startOne(ctx, account); err != nil {
			_ = m.Stop(context.Background())
			return err
		}
	}
	return nil
}

// Reconcile 尝试启动 desired 中尚未持有的账号；已被其他 owner 持有的会跳过。
// 调用方应周期性调用它，以便在 lease 过期/owner 崩溃后接管。
func (m *AccountManager) Reconcile(ctx context.Context, desired []identity.AccountRef) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	for _, account := range desired {
		m.desired[account.Key()] = account
	}
	m.mu.Unlock()
	selected, _ := m.Placement(desired)
	if m.cfg.StandbyPrepare {
		_ = m.Prepare(ctx, selected)
	}
	for _, account := range selected {
		key := account.Key()
		m.mu.Lock()
		_, owned := m.entries[key]
		skip := m.drained[key]
		m.mu.Unlock()
		if owned || skip {
			continue
		}
		if err := m.startOne(ctx, account); err != nil {
			return err
		}
	}
	return nil
}

// Placement 对候选账号应用放置策略，返回本节点应参与的账号和被跳过的原因。
//
// 已持有的账号始终保留（放置策略不驱逐），并占用 Capacity。被跳过的账号
// 会通过 OnPlacementSkip 记录日志，但不会报错；没有候选账号时节点保持空转。
func (m *AccountManager) Placement(accounts []identity.AccountRef) ([]identity.AccountRef, []PlacementSkip) {
	m.mu.Lock()
	owned := make(map[string]bool, len(m.entries))
	for key := range m.entries {
		owned[key] = true
	}
	policy := m.cfg.Placement
	m.mu.Unlock()

	selected, skipped := policy.Select(accounts, owned)

	m.mu.Lock()
	for _, account := range selected {
		m.placement[account.Key()] = PlacementStatus{
			Allowed: true,
			Labels:  policy.Labels(account),
		}
	}
	for _, skip := range skipped {
		m.placement[skip.Account.Key()] = PlacementStatus{
			Allowed: false,
			Reason:  skip.Reason,
			Labels:  policy.Labels(skip.Account),
		}
	}
	m.mu.Unlock()

	if m.cfg.OnPlacementSkip != nil {
		for _, skip := range skipped {
			m.cfg.OnPlacementSkip(skip.Account, skip.Reason)
		}
	}
	return selected, skipped
}

func (m *AccountManager) startOne(ctx context.Context, account identity.AccountRef) error {
	if err := account.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	skip := m.drained[account.Key()]
	m.mu.Unlock()
	if skip {
		return nil
	}
	key := "account/" + account.Key()
	l, err := m.cfg.Leases.Acquire(ctx, key, m.cfg.LeaseTTL)
	if errors.Is(err, lease.ErrHeld) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("runtime: acquire %s: %w", key, err)
	}
	m.mu.Lock()
	rt := m.prepared[account.Key()]
	delete(m.prepared, account.Key())
	m.mu.Unlock()
	if rt == nil {
		rt, err = m.cfg.NewRuntime(account)
		if err != nil {
			_ = m.cfg.Leases.Release(ctx, l)
			return fmt.Errorf("runtime: create %s: %w", account.Key(), err)
		}
		// 新建 runtime 在 Prepare（插件 Setup 注册调度/作业）前就设置租约，
		// 使注册与后续执行共享同一 owner/epoch fencing 视图（#431）。
		rt.SetLease(l.Owner, l.Epoch)
		if err := rt.Prepare(ctx); err != nil {
			_ = rt.Stop(context.Background())
			_ = m.cfg.Leases.Release(ctx, l)
			return fmt.Errorf("runtime: prepare %s: %w", account.Key(), err)
		}
	} else {
		rt.SetLease(l.Owner, l.Epoch)
	}
	if err := rt.Start(ctx); err != nil {
		_ = rt.Stop(context.Background())
		_ = m.cfg.Leases.Release(ctx, l)
		return fmt.Errorf("runtime: start %s: %w", account.Key(), err)
	}
	renewCtx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		_ = rt.Stop(context.Background())
		_ = m.cfg.Leases.Release(context.Background(), l)
		return ErrClosed
	}
	entry := &accountEntry{account: account, lease: l, rt: rt, cancel: cancel, phase: DrainPhaseRunning}
	m.entries[account.Key()] = entry
	m.renewWG.Add(1)
	m.mu.Unlock()
	go m.renewLoop(renewCtx, entry)
	return nil
}

func (m *AccountManager) renewLoop(ctx context.Context, entry *accountEntry) {
	defer m.renewWG.Done()
	ticks, stop := m.newTicker(m.cfg.RenewInterval)
	defer stop()
	key := entry.account.Key()
	var failingSince time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		m.mu.Lock()
		if m.entries[key] != entry {
			m.mu.Unlock()
			return
		}
		l := entry.lease
		m.mu.Unlock()
		l.Expires = m.now().Add(m.cfg.LeaseTTL)
		if err := m.cfg.Leases.Renew(ctx, l); err != nil {
			if failingSince.IsZero() {
				failingSince = m.now()
			}
			if m.now().Sub(failingSince) >= m.cfg.SelfFenceGrace {
				m.failAccount(key, entry, err)
				return
			}
			if m.afterRenewFailure != nil {
				m.afterRenewFailure()
			}
			continue
		}
		failingSince = time.Time{}
		m.mu.Lock()
		if m.entries[key] == entry {
			entry.lease = l
		}
		m.mu.Unlock()
	}
}

func (m *AccountManager) failAccount(key string, entry *accountEntry, cause error) {
	m.mu.Lock()
	if m.entries[key] != entry {
		m.mu.Unlock()
		return
	}
	delete(m.entries, key)
	entry.cancel()
	m.mu.Unlock()

	if m.cfg.OnError != nil {
		m.cfg.OnError(fmt.Errorf("runtime: lease lost for %s: %w", key, cause))
	}
	entry.rt.RevokeOwnership()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = entry.rt.Stop(ctx)
	_ = m.cfg.Leases.Release(ctx, entry.lease)
}

// managerLeaseReleaseTimeout 是 Stop 释放单个租约时的独立有界预算（#565）。
// 即使 runtime 停止已耗尽其调用者上下文，租约释放仍获得非过期预算，
// 避免租约拖到 TTL 后才被其他节点接管。
const managerLeaseReleaseTimeout = 5 * time.Second

// Stop 停止所有运行时并释放租约。
//
// #571：Stop 是一次共享清理（singleflight）。并发调用者在首个 Stop 完成前
// 等待同一完成信号并共享结果/错误；每个调用者的 ctx 只限制其等待时间，
// 取消/超时返回 ctx 错误但不会中止正在进行的共享清理。
// #565：每个账号的 runtime 停止失败不会阻止其余账号停止与租约释放；
// 租约释放使用独立非过期有界上下文并汇总全部错误。
func (m *AccountManager) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		done := m.stopDone
		if done == nil {
			m.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
		return m.waitStop(ctx, done)
	}
	m.closed = true
	done := make(chan struct{})
	m.stopDone = done
	entries := make(map[string]*accountEntry, len(m.entries))
	maps.Copy(entries, m.entries)
	m.mu.Unlock()

	// 清理使用去取消上下文运行：单个调用者超时/取消只影响其等待结果，
	// 共享清理继续完成，所有等待者观察同一最终结果。
	go func() {
		err := m.stopAll(context.WithoutCancel(ctx), entries)
		m.finishStop(done, err)
	}()
	return m.waitStop(ctx, done)
}

func (m *AccountManager) waitStop(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return m.stopResult()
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
		return m.stopResult()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *AccountManager) stopResult() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopErr
}

func (m *AccountManager) finishStop(done chan struct{}, err error) {
	m.mu.Lock()
	m.stopErr = err
	close(done)
	m.mu.Unlock()
}

func (m *AccountManager) stopAll(ctx context.Context, entries map[string]*accountEntry) error {
	var errs []error
	// 先停 intake/drain，期间继续续租；最后才释放租约。
	for _, e := range entries {
		if err := e.rt.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("runtime: stop %s: %w", e.account.Key(), err))
		}
	}
	m.mu.Lock()
	for key, e := range entries {
		if e.cancel != nil {
			e.cancel()
		}
		if m.entries[key] == e {
			delete(m.entries, key)
		}
	}
	m.mu.Unlock()
	m.renewWG.Wait()
	for _, e := range entries {
		// 每个租约独立非过期有界上下文：前面的停止/释放失败或超时不会阻止
		// 其余账号的租约释放（#565）。
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), managerLeaseReleaseTimeout)
		err := m.cfg.Leases.Release(releaseCtx, e.lease)
		releaseCancel()
		if err != nil && !errors.Is(err, lease.ErrStale) && !errors.Is(err, lease.ErrNotFound) {
			errs = append(errs, fmt.Errorf("runtime: release %s: %w", e.account.Key(), err))
		}
	}
	m.mu.Lock()
	prepared := make(map[string]*Runtime, len(m.prepared))
	maps.Copy(prepared, m.prepared)
	m.prepared = make(map[string]*Runtime)
	m.mu.Unlock()
	for key, rt := range prepared {
		if err := rt.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("runtime: stop prepared %s: %w", key, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// Drain 对一个账号执行计划内 handover（#236）。
//
// 顺序：running -> draining（停止 intake）-> 排空 chat/spool/outbox ->
// drained（立即 Release 租约）-> stopped（关闭运行时资源）。
// 续租在排空期间保持有效，接任者只能在 Release 之后 Acquire，因此不会出现
// 双 owner；Release 后 epoch 由接任者的 Acquire 递增，本结果记录预期值。
//
// ctx 到期返回 *DrainIncompleteError（errors.Is(err, ErrDrainIncomplete)）：
// intake 已停止、租约仍由本节点持有，可重试 Drain 或调用 Stop 放弃。
func (m *AccountManager) Drain(ctx context.Context, account identity.AccountRef) (DrainResult, error) {
	if err := account.Validate(); err != nil {
		return DrainResult{Account: account}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := account.Key()
	started := m.now()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return DrainResult{Account: account}, ErrClosed
	}
	entry := m.entries[key]
	if entry == nil {
		m.mu.Unlock()
		res := DrainResult{
			Account:    account,
			Phase:      DrainPhaseStopped,
			Reason:     lease.ReasonDrained,
			StartedAt:  started.UTC(),
			FinishedAt: m.now().UTC(),
		}
		res.DurationSeconds = time.Since(started).Seconds()
		m.recordDrain(res, "not_owned")
		return res, fmt.Errorf("%w: %s", ErrNotOwned, key)
	}
	entry.phase = DrainPhaseDraining
	if entry.drainStarted.IsZero() {
		entry.drainStarted = started
	}
	entry.drainErr = ""
	rt := entry.rt
	l := entry.lease
	// 先标记 drained，避免 drain 期间 Reconcile 重新抢同一账号。
	m.drained[key] = true
	m.mu.Unlock()

	res, drainErr := rt.Drain(ctx)
	res.Account = account
	res.Reason = lease.ReasonDrained
	res.Epoch = l.Epoch
	res.NextEpoch = l.Epoch + 1
	if drainErr != nil {
		res.Error = drainErr.Error()
		m.mu.Lock()
		if m.entries[key] == entry {
			entry.phase = DrainPhaseDraining
			entry.drainErr = drainErr.Error()
		}
		m.drainResults[key] = res
		m.mu.Unlock()
		result := "incomplete"
		if !errors.Is(drainErr, ErrDrainIncomplete) {
			result = "error"
		}
		m.recordDrain(res, result)
		return res, drainErr
	}

	// 排空成功：停止续租、移出 active set，并立即释放租约（不等待 TTL）。
	m.mu.Lock()
	if m.entries[key] == entry {
		delete(m.entries, key)
	}
	entry.phase = DrainPhaseDrained
	entry.drainFinished = m.now()
	cancel := entry.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	releaseLease := l
	releaseLease.Reason = lease.ReasonDrained
	releaseCtx := ctx
	var releaseCancel context.CancelFunc
	if ctx.Err() != nil {
		// drain 刚好在 deadline 前完成：Release/Stop 不能因为同一个 ctx 而失败，
		// 否则租约要等 TTL 才能被接管。
		releaseCtx, releaseCancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer releaseCancel()
	}
	releaseErr := m.cfg.Leases.Release(releaseCtx, releaseLease)
	if releaseErr != nil && (errors.Is(releaseErr, lease.ErrStale) || errors.Is(releaseErr, lease.ErrNotFound)) {
		// 租约已经过期或被接任者接管：handover 目标已达成。
		releaseErr = nil
	}
	if releaseErr != nil {
		res.Error = releaseErr.Error()
	}

	rt.RevokeOwnership()
	stopErr := rt.Stop(releaseCtx)
	m.mu.Lock()
	entry.phase = DrainPhaseStopped
	res.Phase = DrainPhaseStopped
	res.FinishedAt = m.now().UTC()
	res.DurationSeconds = time.Since(started).Seconds()
	m.drainResults[key] = res
	m.mu.Unlock()

	result := "success"
	if releaseErr != nil {
		result = "error"
	}
	m.recordDrain(res, result)
	if releaseErr != nil || stopErr != nil {
		return res, errors.Join(releaseErr, stopErr)
	}
	return res, nil
}

// DrainAll 依次 drain 本节点当前持有的所有账号；同一 ctx 应用于全部账号。
// 返回每个账号的结果与合并错误；ctx 到期后停止处理剩余账号。
func (m *AccountManager) DrainAll(ctx context.Context) ([]DrainResult, error) {
	m.mu.Lock()
	accounts := make([]identity.AccountRef, 0, len(m.entries))
	for _, entry := range m.entries {
		accounts = append(accounts, entry.account)
	}
	m.mu.Unlock()
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].Key() < accounts[j].Key() })

	results := make([]DrainResult, 0, len(accounts))
	var errs []error
	for _, account := range accounts {
		res, err := m.Drain(ctx, account)
		results = append(results, res)
		if err != nil {
			errs = append(errs, fmt.Errorf("runtime: drain %s: %w", account.Key(), err))
		}
		if ctx.Err() != nil {
			break
		}
	}
	return results, errors.Join(errs...)
}

// Draining 报告是否有账号正在 drain；供插件服务 draining 与运维检查使用。
func (m *AccountManager) Draining() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.entries {
		if entry.phase == DrainPhaseDraining {
			return true
		}
	}
	return false
}

// Resume 允许本节点重新参与一个已 drain 账号的租约竞争。
// 已经停止的运行时不会复用；下一次 Reconcile 会重新创建。
func (m *AccountManager) Resume(account identity.AccountRef) {
	m.mu.Lock()
	key := account.Key()
	delete(m.drained, key)
	delete(m.drainResults, key)
	delete(m.placementTrackers, key)
	delete(m.placementLastMove, key)
	m.mu.Unlock()
}

// Resume 相关哨兵错误（#430）。
var (
	// ErrUnknownAccount 表示账号不属于本节点期望配置/状态。
	ErrUnknownAccount = errors.New("runtime: unknown account")
	// ErrInvalidTransition 表示当前状态不允许该状态转换（例如对未 drain 的账号 resume）。
	ErrInvalidTransition = errors.New("runtime: invalid state transition")
	// ErrPlacementDenied 表示放置策略拒绝账号在本节点恢复。
	ErrPlacementDenied = errors.New("runtime: placement denied")
)

// ResumeResult 是一次账号 resume 的结果（#430）。
type ResumeResult struct {
	Account identity.AccountRef `json:"account"`
	Phase   DrainPhase          `json:"phase"`
	Owned   bool                `json:"owned"`
	Epoch   uint64              `json:"epoch,omitempty"`
	Allowed bool                `json:"allowed"`
	Reason  string              `json:"reason,omitempty"`
	Resumed bool                `json:"resumed"`
}

// ResumeAccount 执行受校验的 per-account resume 状态转换（#430）。
//
// 仅允许对“本节点期望配置中、当前处于 drained 状态（无活动租约/运行时）”的账号
// 恢复：校验放置策略与容量后清除 drained 标记并立即尝试重新获取租约；执行
// 过程中其他账号不受影响。错误分类：
//   - ErrInvalidAccountRef：账号 key 非法；
//   - ErrUnknownAccount：账号不在本节点期望列表中；
//   - ErrInvalidTransition：账号未被 drain（仍在运行/正在 draining）；
//   - ErrPlacementDenied：放置策略或容量拒绝；
//   - ErrClosed：管理器已关闭。
func (m *AccountManager) ResumeAccount(ctx context.Context, account identity.AccountRef) (ResumeResult, error) {
	if err := account.Validate(); err != nil {
		return ResumeResult{Account: account}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := account.Key()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ResumeResult{Account: account}, ErrClosed
	}
	if _, desired := m.desired[key]; !desired {
		m.mu.Unlock()
		return ResumeResult{Account: account}, fmt.Errorf("%w: %s", ErrUnknownAccount, key)
	}
	if entry := m.entries[key]; entry != nil {
		phase := entry.phase
		if phase == "" {
			phase = DrainPhaseRunning
		}
		m.mu.Unlock()
		return ResumeResult{Account: account, Phase: phase}, fmt.Errorf("%w: account %s is %s (not drained)", ErrInvalidTransition, key, phase)
	}
	if !m.drained[key] {
		m.mu.Unlock()
		return ResumeResult{Account: account}, fmt.Errorf("%w: account %s is not drained", ErrInvalidTransition, key)
	}
	decision := m.cfg.Placement.Decide(account)
	if !decision.Allowed {
		m.mu.Unlock()
		return ResumeResult{Account: account, Allowed: false, Reason: decision.Reason},
			fmt.Errorf("%w: %s: %s", ErrPlacementDenied, key, decision.Reason)
	}
	if m.cfg.Placement.Capacity > 0 && len(m.entries) >= m.cfg.Placement.Capacity {
		m.mu.Unlock()
		return ResumeResult{Account: account, Allowed: false, Reason: PlacementReasonCapacity},
			fmt.Errorf("%w: %s: %s", ErrPlacementDenied, key, PlacementReasonCapacity)
	}
	delete(m.drained, key)
	delete(m.drainResults, key)
	delete(m.placementTrackers, key)
	delete(m.placementLastMove, key)
	m.mu.Unlock()

	if err := m.startOne(ctx, account); err != nil {
		// 重新占位 drained，允许调用方修复后重试，避免静默重新参与竞争。
		m.mu.Lock()
		m.drained[key] = true
		m.mu.Unlock()
		return ResumeResult{Account: account, Allowed: true}, err
	}

	res := ResumeResult{Account: account, Allowed: true, Resumed: true, Phase: DrainPhaseRunning}
	m.mu.Lock()
	if entry := m.entries[key]; entry != nil {
		phase := entry.phase
		if phase == "" {
			phase = DrainPhaseRunning
		}
		res.Owned = true
		res.Phase = phase
		res.Epoch = entry.lease.Epoch
	}
	m.mu.Unlock()
	return res, nil
}

// DrainAccountStats 是单个账号的 drain/handover 累计指标（#236）。
type DrainAccountStats struct {
	Account identity.AccountRef `json:"account"`
	// Handover 是 result -> 次数；result 取值 success/incomplete/error/not_owned。
	Handover map[string]uint64 `json:"handover"`
	// DurationCount/DurationSumSeconds 是 drain 耗时 summary。
	DurationCount      uint64  `json:"duration_count"`
	DurationSumSeconds float64 `json:"duration_sum_seconds"`
	// DurationBuckets 是与 DrainDurationBuckets 对齐的累计直方图计数。
	DurationBuckets []uint64 `json:"duration_buckets"`
}

// DrainMetrics 是 drain/handover 的进程内累计快照。
type DrainMetrics struct {
	// Accounts 按账号 key 索引；账号释放后仍保留。
	Accounts map[string]DrainAccountStats `json:"accounts"`
}

// DrainDurationBuckets 是 drain_duration_seconds 的直方图边界（秒）。
var DrainDurationBuckets = []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60}

// DrainMetrics 返回 drain/handover 累计指标快照。
func (m *AccountManager) DrainMetrics() DrainMetrics {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := DrainMetrics{Accounts: make(map[string]DrainAccountStats, len(m.drainStats))}
	for key, stats := range m.drainStats {
		copied := stats
		copied.Handover = make(map[string]uint64, len(stats.Handover))
		maps.Copy(copied.Handover, stats.Handover)
		copied.DurationBuckets = append([]uint64(nil), stats.DurationBuckets...)
		out.Accounts[key] = copied
	}
	return out
}

// recordDrain 累计一次 drain 结果；调用方不得持有 m.mu。
func (m *AccountManager) recordDrain(res DrainResult, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stats := m.drainStats[res.Account.Key()]
	stats.Account = res.Account
	if stats.Handover == nil {
		stats.Handover = make(map[string]uint64)
	}
	stats.Handover[result]++
	if len(stats.DurationBuckets) != len(DrainDurationBuckets) {
		stats.DurationBuckets = make([]uint64, len(DrainDurationBuckets))
	}
	for i, bound := range DrainDurationBuckets {
		if res.DurationSeconds <= bound {
			stats.DurationBuckets[i]++
		}
	}
	stats.DurationCount++
	stats.DurationSumSeconds += res.DurationSeconds
	m.drainStats[res.Account.Key()] = stats
}

// Accounts 返回当前持有的账号。
func (m *AccountManager) Accounts() []identity.AccountRef {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]identity.AccountRef, 0, len(m.entries))
	for _, e := range m.entries {
		out = append(out, e.account)
	}
	return out
}

// ReloadPluginConfig 将新配置应用到所有已持有或待命账号的运行时（#440）。
//
// 各账号 Host 独立校验/原子重载；任一账号失败时返回聚合错误。
func (m *AccountManager) ReloadPluginConfig(ctx context.Context, name string, raw map[string]any) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runtimes := m.runtimesSnapshot()
	var errs []error
	for _, rt := range runtimes {
		if err := rt.ReloadPluginConfig(ctx, name, raw); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ReloadSchedulerJobs 将新的 declarative scheduler.jobs 应用到所有账号运行时（#554）。
//
// 各账号的 jobs 插件独立原子替换作业集合；任一账号失败时返回聚合错误。
func (m *AccountManager) ReloadSchedulerJobs(ctx context.Context, cfg scheduler.ServiceConfig) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runtimes := m.runtimesSnapshot()
	var errs []error
	for _, rt := range runtimes {
		if err := rt.ReloadSchedulerJobs(ctx, cfg); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *AccountManager) runtimesSnapshot() []*Runtime {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[*Runtime]struct{})
	runtimes := make([]*Runtime, 0, len(m.entries)+len(m.prepared))
	for _, entry := range m.entries {
		if entry.rt != nil {
			if _, ok := seen[entry.rt]; !ok {
				seen[entry.rt] = struct{}{}
				runtimes = append(runtimes, entry.rt)
			}
		}
	}
	for _, rt := range m.prepared {
		if rt != nil {
			if _, ok := seen[rt]; !ok {
				seen[rt] = struct{}{}
				runtimes = append(runtimes, rt)
			}
		}
	}
	return runtimes
}

// AccountStatus 是 admin/metrics 可见的账号状态。
type AccountStatus struct {
	Account        identity.AccountRef       `json:"account"`
	Owned          bool                      `json:"owned"`
	Owner          string                    `json:"owner"`
	Epoch          uint64                    `json:"epoch"`
	LeaseExpires   time.Time                 `json:"lease_expires"`
	Ready          bool                      `json:"ready"`
	Prepared       bool                      `json:"prepared"`
	Spool          spool.Stats               `json:"spool"`
	Events         Stats                     `json:"events"`
	ExpiredReplies uint64                    `json:"expired_replies"`
	Shard          ShardStatus               `json:"shard"`
	Dependencies   []plugin.DependencyStatus `json:"dependencies,omitempty"`
	Stale          bool                      `json:"stale"`
	ReplyPolicy    effect.ReplyPolicy        `json:"reply_policy"`
	// Health 是 source/启动上下文健康快照（#267）。
	Health Health `json:"health"`
	// Drain 是 handover 状态快照（#236）。
	Drain DrainStatus `json:"drain"`
	// Placement 是放置策略判定（#236）。
	Placement PlacementStatus `json:"placement"`
	// QoS 是配额/公平调度快照（#241）。
	QoS QoSStatus `json:"qos"`
	// Connectors 是账号附加连接器的状态/计数快照（#439）；未配置时为 nil。
	Connectors []connector.Stats `json:"connectors,omitempty"`
}

// Status 返回所有期望账号的租约/运行时快照，按账号 key 排序。
// 未被本节点持有的账号也会返回（Owned=false, Ready=false），用于 readiness 观测。
func (m *AccountManager) Status() []AccountStatus {
	m.mu.Lock()
	desired := make([]identity.AccountRef, 0, len(m.desired))
	for _, account := range m.desired {
		desired = append(desired, account)
	}
	type ownedSnapshot struct {
		lease         lease.Lease
		rt            *Runtime
		phase         DrainPhase
		drainStarted  time.Time
		drainFinished time.Time
		drainErr      string
	}
	owned := make(map[string]ownedSnapshot, len(m.entries))
	for key, e := range m.entries {
		owned[key] = ownedSnapshot{
			lease:         e.lease,
			rt:            e.rt,
			phase:         e.phase,
			drainStarted:  e.drainStarted,
			drainFinished: e.drainFinished,
			drainErr:      e.drainErr,
		}
	}
	prepared := make(map[string]*Runtime, len(m.prepared))
	maps.Copy(prepared, m.prepared)
	placement := make(map[string]PlacementStatus, len(m.placement))
	maps.Copy(placement, m.placement)
	results := make(map[string]DrainResult, len(m.drainResults))
	maps.Copy(results, m.drainResults)
	policy := m.cfg.Placement
	m.mu.Unlock()

	out := make([]AccountStatus, 0, len(desired))
	for _, account := range desired {
		st := AccountStatus{Account: account}
		key := account.Key()
		if status, ok := placement[key]; ok {
			st.Placement = status
		} else {
			st.Placement = policy.Status(account)
		}
		if e, ok := owned[key]; ok {
			st.Owned = true
			st.Owner = e.lease.Owner
			st.Epoch = e.lease.Epoch
			st.LeaseExpires = e.lease.Expires
			if e.rt != nil {
				st.Spool = e.rt.SpoolStats()
				st.Events = e.rt.Stats()
				st.ExpiredReplies = e.rt.ExpiredReplies()
				st.Shard = e.rt.Shard()
				st.Dependencies = e.rt.Dependencies()
				st.Stale = e.rt.Stale()
				st.ReplyPolicy = e.rt.ReplyPolicy()
				st.Prepared = e.rt.Prepared()
				st.Ready = e.rt.Ready()
				st.Health = e.rt.Health()
				st.QoS = e.rt.QoSStatus()
				st.Connectors = e.rt.ConnectorStatuses()
			}
			phase := e.phase
			if phase == "" {
				phase = DrainPhaseRunning
			}
			reason := ""
			if phase != DrainPhaseRunning {
				reason = lease.ReasonDrained
			}
			st.Drain = DrainStatus{
				Phase:         phase,
				Reason:        reason,
				StartedAt:     e.drainStarted.UTC(),
				FinishedAt:    e.drainFinished.UTC(),
				Epoch:         e.lease.Epoch,
				NextEpoch:     e.lease.Epoch + 1,
				SpoolPending:  st.Spool.Pending,
				OutboxPending: 0,
				Error:         e.drainErr,
			}
			if e.rt != nil {
				st.Drain.OutboxPending = e.rt.OutboxPending()
			}
		} else if rt := prepared[key]; rt != nil {
			st.Prepared = true
			st.Spool = rt.SpoolStats()
			st.Events = rt.Stats()
			st.ExpiredReplies = rt.ExpiredReplies()
			st.QoS = rt.QoSStatus()
			st.Connectors = rt.ConnectorStatuses()
		}
		if res, ok := results[key]; ok {
			st.Drain = DrainStatus{
				Phase:           res.Phase,
				Reason:          res.Reason,
				StartedAt:       res.StartedAt,
				FinishedAt:      res.FinishedAt,
				DurationSeconds: res.DurationSeconds,
				Epoch:           res.Epoch,
				NextEpoch:       res.NextEpoch,
				SpoolPending:    res.SpoolPending,
				OutboxPending:   res.OutboxPending,
				Error:           res.Error,
			}
			if !st.Owned && st.Drain.Phase == "" {
				st.Drain.Phase = DrainPhaseStopped
			}
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Account.Key() < out[j].Account.Key()
	})
	return out
}
