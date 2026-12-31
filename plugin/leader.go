package plugin

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// LeaderConfig 是 Cluster leader 生命周期配置。
type LeaderConfig struct {
	// Leases 用于抢 cluster leader 租约；通常与账号 lease 同一后端。
	Leases lease.Assigner
	// Key 是 leader 租约 key，默认 cluster/leader。
	Key string
	// Owner 是当前节点标识。
	Owner string
	// TTL 是租约时长；0 使用默认 30s，负值被 NewLeader 拒绝，生效值必须 > 0。
	TTL time.Duration
	// RenewInterval 是租约续约 ticker 间隔；0 使用默认 TTL/3（极小 TTL 截断
	// 为 0 时取 1ns 下限），负值被 NewLeader 拒绝，生效值必须满足
	// 0 < RenewInterval < TTL；RenewInterval >= TTL 会在租约到期前来不及续约，
	// 导致 split leadership。
	RenewInterval time.Duration
	// RetryInterval 是未抢到/失去租约后的重试间隔；0 使用默认 2s，负值被
	// NewLeader 拒绝，生效值必须 > 0。
	RetryInterval time.Duration
	// NewHost 每次成为 leader 时创建全新的 Cluster Host。
	NewHost func() (*Host, error)
	// NewHostWithFence 与 NewHost 相同，但把当前 leader term 的 lease
	// epoch fencing 视图注入 Host/scheduler（#629）。设置后优先使用。
	NewHostWithFence func(*LeaderFence) (*Host, error)
	// OnActive 在 Cluster Host 启动后调用。
	OnActive func(*Host)
	// OnInactive 在 Cluster Host 停止前调用。
	OnInactive func(*Host)
	// OnError 报告启停/续租错误。
	OnError func(error)
}

// Leader 在持有 cluster 租约期间启动 Cluster Host，失租即停止。
type Leader struct {
	cfg LeaderConfig

	now       func() time.Time
	newTicker func(time.Duration) (<-chan time.Time, func())
	sleepFn   func(context.Context, time.Duration) bool

	mu     sync.Mutex
	active bool
	fence  *LeaderFence
}

// LeaderFence 是当前 cluster leader term 的 lease 所有权与 epoch 视图（#629）。
//
// 它实现 scheduler.Ownership（Owner/Epoch/Owned）；lease 续约失败或 term
// 结束时 Owned 立刻变为 false，旧 leader 的 scheduler 持久化提交被 fencing
// 拒绝，新 leader 以更高 epoch 接管。
type LeaderFence struct {
	mu    sync.RWMutex
	owner string
	epoch uint64
	owned bool
}

func newLeaderFence(owner string, epoch uint64, owned bool) *LeaderFence {
	return &LeaderFence{owner: owner, epoch: epoch, owned: owned}
}

// Owner 返回 leader 节点标识。
func (f *LeaderFence) Owner() string {
	if f == nil {
		return ""
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.owner
}

// Epoch 返回当前 leader lease epoch。
func (f *LeaderFence) Epoch() uint64 {
	if f == nil {
		return 0
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.epoch
}

// Owned 返回当前 term 是否仍持有 leader lease。
func (f *LeaderFence) Owned() bool {
	if f == nil {
		return false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.owned
}

func (f *LeaderFence) setOwned(owned bool) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.owned = owned
	f.mu.Unlock()
}

// renew 仅在 term 仍持有所有权时更新 epoch，避免续约竞态把已 fencing 的
// term 重新标成 owned（#914）。
func (f *LeaderFence) renew(epoch uint64) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.owned {
		return false
	}
	if epoch != 0 {
		f.epoch = epoch
	}
	return true
}

type leaderHooks struct {
	now       func() time.Time
	newTicker func(time.Duration) (<-chan time.Time, func())
	sleepFn   func(context.Context, time.Duration) bool
}

// NewLeader 校验配置。
func NewLeader(cfg LeaderConfig) (*Leader, error) {
	return newLeaderWithHooks(cfg, leaderHooks{})
}

func newLeaderWithHooks(cfg LeaderConfig, hooks leaderHooks) (*Leader, error) {
	if cfg.Leases == nil {
		return nil, errors.New("plugin: leader lease assigner is required")
	}
	if cfg.Owner == "" {
		return nil, errors.New("plugin: leader owner is required")
	}
	if cfg.NewHost == nil && cfg.NewHostWithFence == nil {
		return nil, errors.New("plugin: leader host factory is required")
	}
	if cfg.Key == "" {
		cfg.Key = "cluster/leader"
	}
	// #680：与 runtime.NewAccountManager 一致，拒绝会让租约在续约前过期的
	// 时间配置；零值仍按文档取默认值，负值是显式非法值直接拒绝。
	if cfg.TTL < 0 {
		return nil, fmt.Errorf("plugin: leader ttl must not be negative (0 uses default 30s), got %s", cfg.TTL)
	}
	if cfg.TTL == 0 {
		cfg.TTL = 30 * time.Second
	}
	if cfg.RenewInterval < 0 {
		return nil, fmt.Errorf("plugin: leader renew interval must not be negative (0 uses default ttl/3), got %s", cfg.RenewInterval)
	}
	if cfg.RenewInterval == 0 {
		cfg.RenewInterval = cfg.TTL / 3
		if cfg.RenewInterval <= 0 {
			// TTL 极小（如 2ns）时 TTL/3 截断为 0；取 1ns 下限后再由
			// RenewInterval < TTL 校验决定是否可接受（TTL=1ns 会被拒绝）。
			cfg.RenewInterval = time.Nanosecond
		}
	}
	if cfg.RenewInterval <= 0 {
		return nil, fmt.Errorf("plugin: leader renew interval must be > 0, got %s", cfg.RenewInterval)
	}
	if cfg.RenewInterval >= cfg.TTL {
		return nil, fmt.Errorf("plugin: leader renew interval %s must be less than leader ttl %s", cfg.RenewInterval, cfg.TTL)
	}
	if cfg.RetryInterval < 0 {
		return nil, fmt.Errorf("plugin: leader retry interval must not be negative (0 uses default 2s), got %s", cfg.RetryInterval)
	}
	if cfg.RetryInterval == 0 {
		cfg.RetryInterval = 2 * time.Second
	}
	if cfg.RetryInterval <= 0 {
		return nil, fmt.Errorf("plugin: leader retry interval must be > 0, got %s", cfg.RetryInterval)
	}
	now := hooks.now
	if now == nil {
		now = time.Now
	}
	newTicker := hooks.newTicker
	if newTicker == nil {
		newTicker = func(d time.Duration) (<-chan time.Time, func()) {
			ticker := time.NewTicker(d)
			return ticker.C, ticker.Stop
		}
	}
	sleepFn := hooks.sleepFn
	if sleepFn == nil {
		sleepFn = sleep
	}
	return &Leader{cfg: cfg, now: now, newTicker: newTicker, sleepFn: sleepFn}, nil
}

// Active 报告当前是否为 leader 且 Cluster Host 已启动。
func (l *Leader) Active() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active
}

// Fence 返回当前 leader term 的 fencing 视图；未持有 leader lease 时为 nil。
func (l *Leader) Fence() *LeaderFence {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fence
}

type leaderRenewOutcome struct {
	lost bool
	err  error
}

// Run 阻塞运行 leader 循环，直到 ctx 取消。
//
// #914：续约 goroutine 必须在 NewHost/Start/OnActive 之前启动，避免慢启动
// 期间租约到期；续约失败立即 fencing、取消 term context 并阻止 OnActive 或
// 旧实例继续执行集群任务。
func (l *Leader) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		held, err := l.cfg.Leases.Acquire(ctx, l.cfg.Key, l.cfg.TTL)
		if errors.Is(err, lease.ErrHeld) {
			if !l.sleepFn(ctx, l.cfg.RetryInterval) {
				return nil
			}
			continue
		}
		if err != nil {
			l.report(err)
			if !l.sleepFn(ctx, l.cfg.RetryInterval) {
				return nil
			}
			continue
		}
		termFence := newLeaderFence(l.cfg.Owner, held.Epoch, true)
		l.mu.Lock()
		l.fence = termFence
		l.mu.Unlock()
		termCtx, termCancel := context.WithCancel(ctx)
		ticks, stopTicks := l.newTicker(l.cfg.RenewInterval)

		var leaseMu sync.Mutex
		currentLease := held
		getLease := func() lease.Lease {
			leaseMu.Lock()
			defer leaseMu.Unlock()
			return currentLease
		}
		setLease := func(next lease.Lease) {
			leaseMu.Lock()
			currentLease = next
			leaseMu.Unlock()
		}
		clearFence := func() {
			l.mu.Lock()
			if l.fence == termFence {
				l.fence = nil
			}
			l.mu.Unlock()
		}

		renewEnd := make(chan leaderRenewOutcome, 1)
		go func() {
			outcome := l.runRenewLoop(termCtx, ticks, getLease, setLease, termFence)
			if outcome.lost {
				termFence.setOwned(false)
				// 先取消 term context 再调用可能阻塞的 OnError，确保失租后
				// host/任务立即收到取消信号（#914 复审附注）。
				termCancel()
				l.report(fmt.Errorf("plugin: leader lease lost: %w", outcome.err))
			}
			stopTicks()
			renewEnd <- outcome
		}()

		var host *Host
		if l.cfg.NewHostWithFence != nil {
			host, err = l.cfg.NewHostWithFence(termFence)
		} else {
			host, err = l.cfg.NewHost()
		}
		if err != nil {
			termFence.setOwned(false)
			termCancel()
			<-renewEnd
			_ = l.cfg.Leases.Release(ctx, getLease())
			clearFence()
			l.report(fmt.Errorf("plugin: leader host: %w", err))
			if !l.sleepFn(ctx, l.cfg.RetryInterval) {
				return nil
			}
			continue
		}

		// 若续约在 NewHost 期间已经失败，跳过 Start 并直接释放重试。
		if !termFence.Owned() {
			termCancel()
			<-renewEnd
			_ = l.cfg.Leases.Release(ctx, getLease())
			clearFence()
			if ctx.Err() != nil {
				return nil
			}
			continue
		}

		startCh := make(chan error, 1)
		go func() { startCh <- host.Start(termCtx) }()
		var startErr error
		lostDuringStart := false
		select {
		case startErr = <-startCh:
		case <-termCtx.Done():
			if !termFence.Owned() && ctx.Err() == nil {
				lostDuringStart = true
			} else {
				startErr = <-startCh
			}
		}
		if lostDuringStart {
			<-renewEnd
			termFence.setOwned(false)
			termCancel()
			l.setActive(false)
			// Start 仍可能忽略取消而继续运行；异步等待其返回后停止可能已启动
			// 的 host，同时立即释放租约与 fence 让其他节点接管（#914）。
			go func() {
				if err := <-startCh; err == nil {
					l.stopHost(host)
				}
			}()
			_ = l.cfg.Leases.Release(context.Background(), getLease())
			clearFence()
			if ctx.Err() != nil {
				return nil
			}
			continue
		}
		if startErr != nil {
			termFence.setOwned(false)
			termCancel()
			outcome := <-renewEnd
			_ = l.cfg.Leases.Release(ctx, getLease())
			clearFence()
			if !outcome.lost {
				l.report(fmt.Errorf("plugin: leader host: %w", startErr))
			}
			if !l.sleepFn(ctx, l.cfg.RetryInterval) {
				return nil
			}
			continue
		}

		// Start 返回成功但续约失败可能与完成信号竞争；OnActive 前再次检查所有权。
		if !termFence.Owned() {
			<-renewEnd
			termFence.setOwned(false)
			termCancel()
			l.stopHost(host)
			_ = l.cfg.Leases.Release(context.Background(), getLease())
			clearFence()
			if ctx.Err() != nil {
				return nil
			}
			continue
		}

		l.setActive(true)
		if l.cfg.OnActive != nil {
			l.cfg.OnActive(host)
		}

		outcome := <-renewEnd
		// 立即撤销所有权并取消 term 上下文，确保迟到/in-flight 集群任务被
		// fencing 拒绝且收到取消信号，再进入 OnInactive/Stop。
		termFence.setOwned(false)
		termCancel()
		l.setActive(false)
		if l.cfg.OnInactive != nil {
			l.cfg.OnInactive(host)
		}
		l.stopHost(host)
		_ = l.cfg.Leases.Release(context.Background(), getLease())
		clearFence()
		if !outcome.lost {
			return nil
		}
	}
	return nil
}

func (l *Leader) runRenewLoop(
	ctx context.Context,
	ticks <-chan time.Time,
	getLease func() lease.Lease,
	setLease func(lease.Lease),
	fence *LeaderFence,
) leaderRenewOutcome {
	for {
		select {
		case <-ctx.Done():
			return leaderRenewOutcome{}
		case <-ticks:
			if ctx.Err() != nil {
				return leaderRenewOutcome{}
			}
			next := getLease()
			next.Expires = l.now().Add(l.cfg.TTL)
			if err := l.cfg.Leases.Renew(ctx, next); err != nil {
				if ctx.Err() != nil {
					return leaderRenewOutcome{}
				}
				return leaderRenewOutcome{lost: true, err: err}
			}
			if ctx.Err() != nil {
				return leaderRenewOutcome{}
			}
			setLease(next)
			if !fence.renew(next.Epoch) {
				return leaderRenewOutcome{lost: true, err: errors.New("leader fence already revoked")}
			}
		}
	}
}

func (l *Leader) stopHost(host *Host) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := host.Stop(ctx); err != nil {
		l.report(err)
	}
}

func (l *Leader) setActive(v bool) {
	l.mu.Lock()
	l.active = v
	l.mu.Unlock()
}

func (l *Leader) report(err error) {
	if err != nil && l.cfg.OnError != nil {
		l.cfg.OnError(err)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
