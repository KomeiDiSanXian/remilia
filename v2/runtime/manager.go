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
	Leases   lease.Assigner
	LeaseTTL time.Duration
	// NewRuntime 为每个账号创建运行时；必须返回已配置但未 Start 的实例。
	NewRuntime func(identity.AccountRef) (*Runtime, error)
}

// AccountManager 负责账号租约与运行时启停。
type AccountManager struct {
	cfg ManagerConfig

	mu      sync.Mutex
	entries map[string]*accountEntry
	closed  bool
}

type accountEntry struct {
	account identity.AccountRef
	lease   lease.Lease
	rt      *Runtime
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
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = rt.Stop(context.Background())
		_ = m.cfg.Leases.Release(context.Background(), l)
		return ErrClosed
	}
	m.entries[account.Key()] = &accountEntry{account: account, lease: l, rt: rt}
	m.mu.Unlock()
	return nil
}

// Stop 停止所有运行时并释放租约。
func (m *AccountManager) Stop(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	entries := m.entries
	m.entries = make(map[string]*accountEntry)
	m.mu.Unlock()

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
