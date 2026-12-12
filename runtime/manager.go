package runtime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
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
}

// AccountManager 负责账号租约与运行时启停。
type AccountManager struct {
	cfg ManagerConfig

	mu       sync.Mutex
	entries  map[string]*accountEntry
	desired  map[string]identity.AccountRef
	prepared map[string]*Runtime
	closed   bool
	renewWG  sync.WaitGroup
}

type accountEntry struct {
	account identity.AccountRef
	lease   lease.Lease
	rt      *Runtime
	cancel  context.CancelFunc
}

// NewAccountManager 创建账号管理器。
func NewAccountManager(cfg ManagerConfig) (*AccountManager, error) {
	if cfg.Leases == nil {
		return nil, errors.New("runtime: lease assigner is required")
	}
	if cfg.NewRuntime == nil {
		return nil, errors.New("runtime: runtime factory is required")
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = 30 * time.Second
	}
	if cfg.RenewInterval <= 0 {
		cfg.RenewInterval = cfg.LeaseTTL / 3
	}
	if cfg.RenewInterval <= 0 {
		cfg.RenewInterval = time.Second
	}
	if cfg.SelfFenceGrace < 0 {
		cfg.SelfFenceGrace = 0
	}
	if cfg.SelfFenceGrace >= cfg.LeaseTTL {
		cfg.SelfFenceGrace = cfg.LeaseTTL / 2
	}
	return &AccountManager{
		cfg:      cfg,
		entries:  make(map[string]*accountEntry),
		desired:  make(map[string]identity.AccountRef),
		prepared: make(map[string]*Runtime),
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
		if m.closed || m.entries[key] != nil {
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
func (m *AccountManager) Start(ctx context.Context, accounts []identity.AccountRef) error {
	m.mu.Lock()
	m.closed = false
	for _, account := range accounts {
		m.desired[account.Key()] = account
	}
	m.mu.Unlock()
	if m.cfg.StandbyPrepare {
		if err := m.Prepare(ctx, accounts); err != nil {
			return err
		}
	}
	for _, account := range accounts {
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
	if m.cfg.StandbyPrepare {
		_ = m.Prepare(ctx, desired)
	}
	for _, account := range desired {
		key := account.Key()
		m.mu.Lock()
		_, owned := m.entries[key]
		m.mu.Unlock()
		if owned {
			continue
		}
		if err := m.startOne(ctx, account); err != nil {
			return err
		}
	}
	return nil
}

func (m *AccountManager) startOne(ctx context.Context, account identity.AccountRef) error {
	if err := account.Validate(); err != nil {
		return err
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
		if err := rt.Prepare(ctx); err != nil {
			_ = rt.Stop(context.Background())
			_ = m.cfg.Leases.Release(ctx, l)
			return fmt.Errorf("runtime: prepare %s: %w", account.Key(), err)
		}
	}
	rt.SetEpoch(l.Epoch)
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
	entry := &accountEntry{account: account, lease: l, rt: rt, cancel: cancel}
	m.entries[account.Key()] = entry
	m.renewWG.Add(1)
	m.mu.Unlock()
	go m.renewLoop(renewCtx, entry)
	return nil
}

func (m *AccountManager) renewLoop(ctx context.Context, entry *accountEntry) {
	defer m.renewWG.Done()
	ticker := time.NewTicker(m.cfg.RenewInterval)
	defer ticker.Stop()
	key := entry.account.Key()
	var failingSince time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		m.mu.Lock()
		if m.entries[key] != entry {
			m.mu.Unlock()
			return
		}
		l := entry.lease
		m.mu.Unlock()
		l.Expires = time.Now().Add(m.cfg.LeaseTTL)
		if err := m.cfg.Leases.Renew(ctx, l); err != nil {
			if failingSince.IsZero() {
				failingSince = time.Now()
			}
			if time.Since(failingSince) >= m.cfg.SelfFenceGrace {
				m.failAccount(key, entry, err)
				return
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = entry.rt.Stop(ctx)
	_ = m.cfg.Leases.Release(ctx, entry.lease)
}

// Stop 停止所有运行时并释放租约。
func (m *AccountManager) Stop(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	entries := make(map[string]*accountEntry, len(m.entries))
	for key, e := range m.entries {
		entries[key] = e
	}
	m.mu.Unlock()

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
		if err := m.cfg.Leases.Release(ctx, e.lease); err != nil && !errors.Is(err, lease.ErrStale) {
			errs = append(errs, fmt.Errorf("runtime: release %s: %w", e.account.Key(), err))
		}
	}
	m.mu.Lock()
	prepared := make(map[string]*Runtime, len(m.prepared))
	for key, rt := range m.prepared {
		prepared[key] = rt
	}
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
	for key, rt := range m.prepared {
		prepared[key] = rt
	}
	m.mu.Unlock()

	out := make([]AccountStatus, 0, len(desired))
	for _, account := range desired {
		st := AccountStatus{Account: account}
		if e, ok := owned[account.Key()]; ok {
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
			}
		} else if rt := prepared[account.Key()]; rt != nil {
			st.Prepared = true
			st.Spool = rt.SpoolStats()
			st.Events = rt.Stats()
			st.ExpiredReplies = rt.ExpiredReplies()
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Account.Key() < out[j].Account.Key()
	})
	return out
}
