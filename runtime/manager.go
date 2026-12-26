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
	starting map[string]*startAttempt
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
	// renewDone 在续租协程退出后关闭，Drain 释放租约前必须等待它（#635）。
	renewDone chan struct{}
}

// startAttempt 跟踪正在 Acquire/Prepare/Start 的账号（#637），使 Drain/Stop
// 能取消启动意图并等待清理完成，而不是把并发启动误报为 ErrNotOwned。
type startAttempt struct {
	account  identity.AccountRef
	cancel   context.CancelFunc
	done     chan struct{}
	lease    lease.Lease
	acquired bool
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
		starting:           make(map[string]*startAttempt),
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
		_, starting := m.starting[key]
		_, prepared := m.prepared[key]
		m.mu.Unlock()
		if owned || starting || prepared {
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
		_, starting := m.starting[key]
		skip := m.drained[key] || m.closed
		m.mu.Unlock()
		if owned || starting || skip {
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

// startAbortLocked 返回启动是否已被 Drain/Stop 中止；调用方持 m.mu。
func (m *AccountManager) startAbortLocked(key string) (bool, error) {
	if m.closed {
		return true, ErrClosed
	}
	if m.drained[key] {
		return true, nil
	}
	return false, nil
}

// releaseLeaseSafe 使用独立有界上下文释放启动失败的租约，避免启动 ctx 取消泄漏租约。
func (m *AccountManager) releaseLeaseSafe(l lease.Lease) {
	ctx, cancel := context.WithTimeout(context.Background(), managerLeaseReleaseTimeout)
	defer cancel()
	_ = m.cfg.Leases.Release(ctx, l)
}

func (m *AccountManager) startOne(ctx context.Context, account identity.AccountRef) error {
	if err := account.Validate(); err != nil {
		return err
	}
	key := account.Key()
	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	attempt := &startAttempt{account: account, cancel: cancelAttempt, done: make(chan struct{})}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancelAttempt()
		return ErrClosed
	}
	if m.drained[key] {
		m.mu.Unlock()
		cancelAttempt()
		return nil
	}
	if m.starting[key] != nil {
		m.mu.Unlock()
		cancelAttempt()
		return nil
	}
	m.starting[key] = attempt
	m.mu.Unlock()

	defer func() {
		cancelAttempt()
		m.mu.Lock()
		if m.starting[key] == attempt {
			delete(m.starting, key)
		}
		m.mu.Unlock()
		close(attempt.done)
	}()

	abort := func() (bool, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.startAbortLocked(key)
	}

	leaseKey := "account/" + key
	l, err := m.cfg.Leases.Acquire(attemptCtx, leaseKey, m.cfg.LeaseTTL)
	if err != nil {
		if stopped, abortErr := abort(); stopped {
			return abortErr
		}
		if errors.Is(err, lease.ErrHeld) {
			return nil
		}
		return fmt.Errorf("runtime: acquire %s: %w", leaseKey, err)
	}
	m.mu.Lock()
	attempt.lease = l
	attempt.acquired = true
	stopped, abortErr := m.startAbortLocked(key)
	m.mu.Unlock()
	if stopped {
		m.releaseLeaseSafe(l)
		return abortErr
	}
	if err := attemptCtx.Err(); err != nil {
		m.releaseLeaseSafe(l)
		if stopped, abortErr := abort(); stopped {
			return abortErr
		}
		return err
	}

	m.mu.Lock()
	rt := m.prepared[key]
	delete(m.prepared, key)
	m.mu.Unlock()
	if rt == nil {
		rt, err = m.cfg.NewRuntime(account)
		if err != nil {
			m.releaseLeaseSafe(l)
			if stopped, abortErr := abort(); stopped {
				return abortErr
			}
			return fmt.Errorf("runtime: create %s: %w", key, err)
		}
		// 新建 runtime 在 Prepare（插件 Setup 注册调度/作业）前就设置租约，
		// 使注册与后续执行共享同一 owner/epoch fencing 视图（#431）。
		rt.SetLease(l.Owner, l.Epoch)
		if err := rt.Prepare(attemptCtx); err != nil {
			_ = rt.Stop(context.Background())
			m.releaseLeaseSafe(l)
			if stopped, abortErr := abort(); stopped {
				return abortErr
			}
			return fmt.Errorf("runtime: prepare %s: %w", key, err)
		}
	} else {
		rt.SetLease(l.Owner, l.Epoch)
	}
	if err := rt.Start(attemptCtx); err != nil {
		_ = rt.Stop(context.Background())
		m.releaseLeaseSafe(l)
		if stopped, abortErr := abort(); stopped {
			return abortErr
		}
		return fmt.Errorf("runtime: start %s: %w", key, err)
	}

	renewCtx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	// #637：Start 完成后必须在同一临界区复查 Drain/Stop 意图，防止启动竞态
	// 把已请求 drain/已关闭的账号插入 active entries。
	if stopped, abortErr := m.startAbortLocked(key); stopped {
		m.mu.Unlock()
		cancel()
		_ = rt.Stop(context.Background())
		m.releaseLeaseSafe(l)
		return abortErr
	}
	if err := attemptCtx.Err(); err != nil {
		m.mu.Unlock()
		cancel()
		_ = rt.Stop(context.Background())
		m.releaseLeaseSafe(l)
		return err
	}
	if m.starting[key] != attempt {
		m.mu.Unlock()
		cancel()
		_ = rt.Stop(context.Background())
		m.releaseLeaseSafe(l)
		return nil
	}
	entry := &accountEntry{
		account:   account,
		lease:     l,
		rt:        rt,
		cancel:    cancel,
		renewDone: make(chan struct{}),
	}
	m.entries[key] = entry
	m.renewWG.Add(1)
	m.mu.Unlock()
	go func() {
		defer close(entry.renewDone)
		m.renewLoop(renewCtx, entry)
	}()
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
		if err := ctx.Err(); err != nil {
			return
		}
		l.Expires = m.now().Add(m.cfg.LeaseTTL)
		if err := m.cfg.Leases.Renew(ctx, l); err != nil {
			if ctx.Err() != nil {
				return
			}
			if failingSince.IsZero() {
				failingSince = m.now()
			}
			elapsed := m.now().Sub(failingSince)
			// #635：只有 Lease 明确报告所有权丢失（ErrStale/ErrNotFound）时
			// 才按 grace 自围栏；瞬态存储/PUT/KeepAlive 错误在 grace=0 时重试
			// 到本节点已知租约过期为止，不因一次网络抖动提前 self-fence。
			if errors.Is(err, lease.ErrStale) || errors.Is(err, lease.ErrNotFound) {
				if elapsed >= m.cfg.SelfFenceGrace {
					m.failAccount(key, entry, err)
					return
				}
			} else if !m.now().Before(entry.lease.Expires) || (m.cfg.SelfFenceGrace > 0 && elapsed >= m.cfg.SelfFenceGrace) {
				// 显式 grace>0 时遵守 grace；grace=0 时等待已知租约过期。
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
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = entry.rt.Stop(stopCtx)
	stopCancel()
	// #734：Release 使用与 Stop 独立的预算，避免 Stop 耗尽 5s 后 Release 立即
	// 收到已取消 context 而把旧租约留到 TTL；ErrStale/ErrNotFound 视为已达成目标。
	releaseCtx, releaseCancel := context.WithTimeout(context.Background(), managerLeaseReleaseTimeout)
	releaseErr := m.cfg.Leases.Release(releaseCtx, entry.lease)
	releaseCancel()
	if releaseErr != nil && !errors.Is(releaseErr, lease.ErrStale) && !errors.Is(releaseErr, lease.ErrNotFound) {
		if m.cfg.OnError != nil {
			m.cfg.OnError(fmt.Errorf("runtime: release lease for %s after self-fence: %w", key, releaseErr))
		}
	}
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
	attempts := make([]*startAttempt, 0, len(m.starting))
	for _, attempt := range m.starting {
		attempts = append(attempts, attempt)
	}
	m.mu.Unlock()

	// 清理使用去取消上下文运行：单个调用者超时/取消只影响其等待结果，
	// 共享清理继续完成，所有等待者观察同一最终结果。
	go func() {
		err := m.stopAll(context.WithoutCancel(ctx), entries, attempts)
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

func (m *AccountManager) stopAll(ctx context.Context, entries map[string]*accountEntry, attempts []*startAttempt) error {
	var errs []error
	// 取消并等待并发 startOne 清理（释放租约、停止尚未注册的 runtime），
	// 确保 Stop 返回后不会留下后台 active 账号（#637）。
	for _, attempt := range attempts {
		if attempt.cancel != nil {
			attempt.cancel()
		}
	}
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
	for _, attempt := range attempts {
		select {
		case <-attempt.done:
		case <-ctx.Done():
			errs = append(errs, fmt.Errorf("runtime: stop starting %s: %w", attempt.account.Key(), ctx.Err()))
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
		if attempt := m.starting[key]; attempt != nil {
			// #637：启动中的账号不能误报 ErrNotOwned。标记 drain 意图并取消
			// 启动上下文，等待 startOne 完成清理/释放租约后再返回。
			m.drained[key] = true
			cancel := attempt.cancel
			done := attempt.done
			m.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			select {
			case <-done:
			case <-ctx.Done():
				m.mu.Lock()
				acquired := attempt.acquired
				attemptLease := attempt.lease
				m.mu.Unlock()
				res := DrainResult{
					Account:         account,
					Phase:           DrainPhaseDraining,
					Reason:          lease.ReasonDrained,
					StartedAt:       started.UTC(),
					FinishedAt:      m.now().UTC(),
					DurationSeconds: m.now().Sub(started).Seconds(),
					Error:           ctx.Err().Error(),
				}
				if acquired {
					res.Epoch = attemptLease.Epoch
					res.NextEpoch = attemptLease.Epoch + 1
				}
				m.mu.Lock()
				m.drainResults[key] = res
				m.mu.Unlock()
				m.recordDrain(res, "incomplete")
				return res, &DrainIncompleteError{
					Account: account,
					Stage:   DrainStageStart,
					Err:     ctx.Err(),
				}
			}
			m.mu.Lock()
			entry = m.entries[key]
			attemptLease := attempt.lease
			acquired := attempt.acquired
			if entry != nil {
				m.mu.Unlock()
				res := DrainResult{
					Account: account, Phase: DrainPhaseRunning, Reason: lease.ReasonDrained,
					StartedAt: started.UTC(), FinishedAt: m.now().UTC(),
					DurationSeconds: m.now().Sub(started).Seconds(),
					Error:           "account started despite drain intent",
				}
				m.recordDrain(res, "error")
				return res, errors.New("runtime: account started despite drain intent")
			}
			m.mu.Unlock()
			res := DrainResult{
				Account:         account,
				Phase:           DrainPhaseStopped,
				Reason:          lease.ReasonDrained,
				StartedAt:       started.UTC(),
				FinishedAt:      m.now().UTC(),
				DurationSeconds: m.now().Sub(started).Seconds(),
			}
			if acquired {
				res.Epoch = attemptLease.Epoch
				res.NextEpoch = attemptLease.Epoch + 1
			}
			m.mu.Lock()
			m.drainResults[key] = res
			m.mu.Unlock()
			m.recordDrain(res, "success")
			return res, nil
		}
		drained, hasRecord := m.drained[key]
		prior, hasPrior := m.drainResults[key]
		m.mu.Unlock()
		if drained {
			// #739：start 阶段超时后 startOne 已完成清理并释放租约；重试 Drain
			// 幂等返回 stopped 成功，而不是把已放弃的启动误报为 ErrNotOwned。
			finished := m.now().UTC()
			res := DrainResult{
				Account:    account,
				Phase:      DrainPhaseStopped,
				Reason:     lease.ReasonDrained,
				StartedAt:  started.UTC(),
				FinishedAt: finished,
			}
			if hasRecord && hasPrior {
				if !prior.StartedAt.IsZero() {
					res.StartedAt = prior.StartedAt
				}
				res.Epoch = prior.Epoch
				res.NextEpoch = prior.NextEpoch
				res.SpoolPending = prior.SpoolPending
				res.OutboxPending = prior.OutboxPending
			}
			if !res.StartedAt.IsZero() && finished.After(res.StartedAt) {
				res.DurationSeconds = finished.Sub(res.StartedAt).Seconds()
			}
			m.mu.Lock()
			m.drainResults[key] = res
			m.mu.Unlock()
			m.recordDrain(res, "success")
			return res, nil
		}
		res := DrainResult{
			Account:         account,
			Phase:           DrainPhaseStopped,
			Reason:          lease.ReasonDrained,
			StartedAt:       started.UTC(),
			FinishedAt:      m.now().UTC(),
			DurationSeconds: m.now().Sub(started).Seconds(),
		}
		m.recordDrain(res, "not_owned")
		return res, fmt.Errorf("%w: %s", ErrNotOwned, key)
	}
	rt := entry.rt
	useRuntimeDrain := rt
	l := entry.lease
	// 先标记 drained，避免 drain 期间 Reconcile 重新抢同一账号。
	m.drained[key] = true
	m.mu.Unlock()

	res, drainErr := rt.Drain(ctx)
	snap := useRuntimeDrain.DrainSnapshot()
	res.Account = account
	res.Reason = lease.ReasonDrained
	res.Epoch = l.Epoch
	res.NextEpoch = l.Epoch + 1
	res.Phase = snap.Phase
	res.StartedAt = snap.StartedAt
	res.FinishedAt = snap.FinishedAt
	res.DurationSeconds = snap.DurationSeconds
	res.SpoolPending = snap.SpoolPending
	res.OutboxPending = snap.OutboxPending
	res.Error = snap.Error
	if drainErr != nil {
		res.Error = drainErr.Error()
		m.mu.Lock()
		m.drainResults[key] = res
		m.mu.Unlock()
		result := "incomplete"
		if !errors.Is(drainErr, ErrDrainIncomplete) {
			result = "error"
		}
		m.recordDrain(res, result)
		return res, drainErr
	}

	// 排空成功：先停止续租并等待 renew 协程退出，再释放租约（#635）；
	// 避免 Release 与在途 Renew 竞争造成错误状态或延长 handover。
	m.mu.Lock()
	if m.entries[key] == entry {
		delete(m.entries, key)
	}
	cancel := entry.cancel
	renewDone := entry.renewDone
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if renewDone != nil {
		select {
		case <-renewDone:
		case <-ctx.Done():
			res.Error = ctx.Err().Error()
			m.mu.Lock()
			m.entries[key] = entry
			m.drainResults[key] = res
			m.mu.Unlock()
			m.recordDrain(res, "incomplete")
			return res, fmt.Errorf("runtime: drain wait renew: %w", ctx.Err())
		}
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
	// #759：先撤销本地所有权/fence 再 Release，避免 release 后到 Stop 前的窗口
	// 旧 owner 仍能 Emit 或写入共享状态。
	useRuntimeDrain.RevokeOwnership()
	releaseErr := m.cfg.Leases.Release(releaseCtx, releaseLease)
	if releaseErr != nil && (errors.Is(releaseErr, lease.ErrStale) || errors.Is(releaseErr, lease.ErrNotFound)) {
		// 租约已经过期或被接任者接管：handover 目标已达成。
		releaseErr = nil
	}
	if releaseErr != nil {
		res.Error = releaseErr.Error()
	}

	stopErr := useRuntimeDrain.Stop(releaseCtx)
	snap = useRuntimeDrain.DrainSnapshot()
	phase := snap.Phase
	if phase != DrainPhaseStopped && phase != DrainPhaseDrained {
		phase = DrainPhaseStopped
	}
	finished := snap.FinishedAt
	if finished.IsZero() {
		finished = m.now().UTC()
	}
	duration := snap.DurationSeconds
	if duration <= 0 && finished.After(started) {
		duration = finished.Sub(started).Seconds()
	}
	m.mu.Lock()
	res.Phase = phase
	res.StartedAt = snap.StartedAt
	if res.StartedAt.IsZero() {
		res.StartedAt = started.UTC()
	}
	res.FinishedAt = finished
	res.DurationSeconds = duration
	res.SpoolPending = snap.SpoolPending
	res.OutboxPending = snap.OutboxPending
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
	seen := make(map[string]identity.AccountRef, len(m.entries)+len(m.starting))
	for key, entry := range m.entries {
		seen[key] = entry.account
	}
	for key, attempt := range m.starting {
		if _, ok := seen[key]; !ok {
			seen[key] = attempt.account
		}
	}
	accounts := make([]identity.AccountRef, 0, len(seen))
	for _, account := range seen {
		accounts = append(accounts, account)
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
	runtimes := make([]*Runtime, 0, len(m.entries))
	for _, entry := range m.entries {
		if entry.rt != nil {
			runtimes = append(runtimes, entry.rt)
		}
	}
	m.mu.Unlock()
	for _, rt := range runtimes {
		if rt.DrainPhase() == DrainPhaseDraining {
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
		rt := entry.rt
		m.mu.Unlock()
		phase := DrainPhaseRunning
		if rt != nil {
			phase = rt.DrainPhase()
		}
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
		res.Owned = true
		res.Epoch = entry.lease.Epoch
		if entry.rt != nil {
			res.Phase = entry.rt.DrainPhase()
		}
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
	Account        identity.AccountRef `json:"account"`
	Owned          bool                `json:"owned"`
	Owner          string              `json:"owner"`
	Epoch          uint64              `json:"epoch"`
	LeaseExpires   time.Time           `json:"lease_expires"`
	Ready          bool                `json:"ready"`
	Prepared       bool                `json:"prepared"`
	Spool          spool.Stats         `json:"spool"`
	Events         Stats               `json:"events"`
	ExpiredReplies uint64              `json:"expired_replies"`
	Shard          ShardStatus         `json:"shard"`
	Dependencies   []DependencyStatus  `json:"dependencies,omitempty"`
	Stale          bool                `json:"stale"`
	ReplyPolicy    effect.ReplyPolicy  `json:"reply_policy"`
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
		lease lease.Lease
		rt    *Runtime
	}
	owned := make(map[string]ownedSnapshot, len(m.entries))
	for key, e := range m.entries {
		owned[key] = ownedSnapshot{lease: e.lease, rt: e.rt}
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
			snap := DrainSnapshot{Phase: DrainPhaseRunning}
			if e.rt != nil {
				snap = e.rt.DrainSnapshot()
			}
			st.Drain = DrainStatus{
				Phase:           snap.Phase,
				Reason:          snap.Reason,
				StartedAt:       snap.StartedAt,
				FinishedAt:      snap.FinishedAt,
				DurationSeconds: snap.DurationSeconds,
				Epoch:           e.lease.Epoch,
				NextEpoch:       e.lease.Epoch + 1,
				SpoolPending:    snap.SpoolPending,
				OutboxPending:   snap.OutboxPending,
				Error:           snap.Error,
			}
		} else if rt := prepared[key]; rt != nil {
			st.Prepared = true
			st.Spool = rt.SpoolStats()
			st.Events = rt.Stats()
			st.ExpiredReplies = rt.ExpiredReplies()
			st.QoS = rt.QoSStatus()
			st.Connectors = rt.ConnectorStatuses()
		}
		if res, ok := results[key]; ok && !st.Owned {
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
			if st.Drain.Phase == "" {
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
