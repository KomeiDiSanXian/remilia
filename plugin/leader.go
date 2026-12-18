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
	// TTL 是租约时长。
	TTL time.Duration
	// RenewInterval 默认 TTL/3。
	RenewInterval time.Duration
	// RetryInterval 是未抢到/失去租约后的重试间隔，默认 2s。
	RetryInterval time.Duration
	// NewHost 每次成为 leader 时创建全新的 Cluster Host。
	NewHost func() (*Host, error)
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
	if cfg.NewHost == nil {
		return nil, errors.New("plugin: leader host factory is required")
	}
	if cfg.Key == "" {
		cfg.Key = "cluster/leader"
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 30 * time.Second
	}
	if cfg.RenewInterval <= 0 {
		cfg.RenewInterval = cfg.TTL / 3
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = 2 * time.Second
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

// Run 阻塞运行 leader 循环，直到 ctx 取消。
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
		host, err := l.cfg.NewHost()
		if err == nil {
			err = host.Start(ctx)
		}
		if err != nil {
			l.report(fmt.Errorf("plugin: leader host: %w", err))
			_ = l.cfg.Leases.Release(ctx, held)
			if !l.sleepFn(ctx, l.cfg.RetryInterval) {
				return nil
			}
			continue
		}
		l.setActive(true)
		if l.cfg.OnActive != nil {
			l.cfg.OnActive(host)
		}

		lost := l.renewLoop(ctx, &held)
		l.setActive(false)
		if l.cfg.OnInactive != nil {
			l.cfg.OnInactive(host)
		}
		l.stopHost(host)
		_ = l.cfg.Leases.Release(context.Background(), held)
		if !lost {
			return nil
		}
	}
	return nil
}

func (l *Leader) renewLoop(ctx context.Context, held *lease.Lease) bool {
	ticks, stop := l.newTicker(l.cfg.RenewInterval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticks:
			next := *held
			next.Expires = l.now().Add(l.cfg.TTL)
			if err := l.cfg.Leases.Renew(ctx, next); err != nil {
				l.report(fmt.Errorf("plugin: leader lease lost: %w", err))
				return true
			}
			*held = next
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
