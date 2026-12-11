package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// ManagerConfig 是 AccountManager 的配置。
type ManagerConfig struct {
	Leases        lease.Assigner
	LeaseTTL      time.Duration
	RenewInterval time.Duration
	// NewRuntime 为每个账号创建运行时；必须返回已配置但未 Start 的实例。
	NewRuntime func(identity.AccountRef) (*Runtime, error)
	OnError    func(error)
}

// AccountManager 负责账号租约与运行时启停。
type AccountManager struct {
	cfg ManagerConfig

	mu      sync.Mutex
	entries map[string]*accountEntry
	closed  bool
	renewWG sync.WaitGroup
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
	return &AccountManager{cfg: cfg, entries: make(map[string]*accountEntry)}, nil
}

// Start 为每个账号抢租约并启动运行时；已被其他 owner 持有的账号会跳过。
func (m *AccountManager) Start(ctx context.Context, accounts []identity.AccountRef) error {
	for _, account := range accounts {
		if err := m.startOne(ctx, account); err != nil {
			_ = m.Stop(context.Background())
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
	rt, err := m.cfg.NewRuntime(account)
	if err != nil {
		_ = m.cfg.Leases.Release(ctx, l)
		return fmt.Errorf("runtime: create %s: %w", account.Key(), err)
	}
	if err := rt.Start(ctx); err != nil {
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
			m.failAccount(key, entry, err)
			return
		}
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
	m.closed = true
	entries := m.entries
	m.entries = make(map[string]*accountEntry)
	for _, e := range entries {
		if e.cancel != nil {
			e.cancel()
		}
	}
	m.mu.Unlock()
	m.renewWG.Wait()

	var errs []error
	for _, e := range entries {
		if err := e.rt.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("runtime: stop %s: %w", e.account.Key(), err))
		}
		if err := m.cfg.Leases.Release(ctx, e.lease); err != nil {
			errs = append(errs, fmt.Errorf("runtime: release %s: %w", e.account.Key(), err))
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
