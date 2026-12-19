package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// consistencyMode 是备份/恢复/迁移的一致性保护模式（#428）。
type consistencyMode string

const (
	consistencyAuto           consistencyMode = ""
	consistencyOffline        consistencyMode = "offline"
	consistencyLeaseProtected consistencyMode = "lease-protected"
)

func resolveConsistencyMode(offline, leaseProtected bool) (consistencyMode, error) {
	if offline && leaseProtected {
		return "", errors.New("--offline and --lease-protected are mutually exclusive")
	}
	if offline {
		return consistencyOffline, nil
	}
	if leaseProtected {
		return consistencyLeaseProtected, nil
	}
	return consistencyAuto, nil
}

// ErrLeaseLost 是备份/恢复/迁移期间租约丢失的类型化错误（#535）。
// 续约失败、租约被抢占或续约后端报错都会取消操作上下文并返回该错误。
var ErrLeaseLost = lease.ErrLeaseLost

const leaseReleaseTimeout = 5 * time.Second

// ownershipGuard 持有账号租约（lease-protected/auto）或在离线模式完成可观测的
// 所有权探测；Close 必须释放所有租约、等待续约协程退出并返回续约/释放错误。
//
// 续约失败或被抢占时，guard 会先记录 ErrLeaseLost，再取消 Context()，使正在
// 进行的备份/恢复/迁移尽快中止；Close 返回的错误也会包含 ErrLeaseLost 与
// Release/Close 失败，绝不被静默忽略（#535）。
type ownershipGuard struct {
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	mu       sync.Mutex
	lossErr  error
	held     []lease.Lease
	assigner lease.Assigner
	closer   func() error

	closeOnce sync.Once
	closeErr  error
}

// Context 返回 guard 管理的操作上下文；父 context 取消或租约丢失时取消。
func (g *ownershipGuard) Context() context.Context {
	if g == nil || g.ctx == nil {
		return context.Background()
	}
	return g.ctx
}

// Err 返回续约协程观察到的租约丢失错误；未丢失时返回 nil。
func (g *ownershipGuard) Err() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lossErr
}

func (g *ownershipGuard) failRenew(err error) {
	g.mu.Lock()
	if g.lossErr == nil {
		g.lossErr = err
	}
	g.mu.Unlock()
	if g.cancel != nil {
		g.cancel()
	}
}

// Close 停止续约、释放所有租约并关闭 assigner；错误可重复读取。
func (g *ownershipGuard) Close() error {
	if g == nil {
		return nil
	}
	g.closeOnce.Do(func() {
		if g.cancel != nil {
			g.cancel()
		}
		g.wg.Wait()
		var errs []error
		if g.assigner != nil && len(g.held) > 0 {
			relCtx, cancel := context.WithTimeout(context.Background(), leaseReleaseTimeout)
			for _, h := range slices.Backward(g.held) {
				if err := g.assigner.Release(relCtx, h); err != nil {
					errs = append(errs, fmt.Errorf("release lease %s: %w", h.Key, err))
				}
			}
			cancel()
		}
		if g.closer != nil {
			if err := g.closer(); err != nil {
				errs = append(errs, fmt.Errorf("close lease backend: %w", err))
			}
		}
		if lost := g.Err(); lost != nil {
			errs = append(errs, lost)
		}
		g.closeErr = errors.Join(errs...)
	})
	return g.closeErr
}

func noopOwnershipGuard(ctx context.Context) *ownershipGuard {
	if ctx == nil {
		ctx = context.Background()
	}
	return &ownershipGuard{ctx: ctx}
}

// ownershipGuardHooks 提供确定性测试注入点；生产路径使用默认实现。
type ownershipGuardHooks struct {
	buildAssigner func(context.Context, *app.Config) (lease.Assigner, func() error, error)
	now           func() time.Time
	newTicker     func(time.Duration) (<-chan time.Time, func())
	// afterAcquire 在续约协程启动后、guard 返回调用方前执行（测试屏障）。
	afterAcquire func(*ownershipGuard)
}

func (h ownershipGuardHooks) withDefaults() ownershipGuardHooks {
	if h.buildAssigner == nil {
		h.buildAssigner = buildLease
	}
	if h.now == nil {
		h.now = time.Now
	}
	if h.newTicker == nil {
		h.newTicker = func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		}
	}
	return h
}

func normalizeStateBackend(backend string) string {
	b := strings.ToLower(strings.TrimSpace(backend))
	if b == "" {
		return "memory"
	}
	return b
}

func normalizeLeaseBackend(backend string) string {
	b := strings.ToLower(strings.TrimSpace(backend))
	if b == "" {
		return "memory"
	}
	return b
}

func leaseTTLFromConfig(cfg *app.Config) time.Duration {
	ttl := 10 * time.Second
	if cfg != nil {
		if parsed, err := time.ParseDuration(strings.TrimSpace(cfg.HA.Lease.TTL)); err == nil && parsed > 0 {
			ttl = parsed
		}
	}
	return ttl
}

// acquireOwnershipGuardWith 在备份/恢复/迁移前验证账号所有权，避免对运行中的节点
// 做不安全拷贝：
//   - lease-protected/auto：抢占并持有所选账号租约（account/<key>），续约直至 Close；
//   - offline：不长期持有租约，但仍探测并拒绝被其它节点持有的账号；
//   - memory lease 是进程本地租约，offline 模式没有跨进程所有权可探测。
//
// 任何模式遇到被其它节点持有的租约都会失败，且不会触碰源/目标数据。
func acquireOwnershipGuardWith(ctx context.Context, cfg *app.Config, accounts []identity.AccountRef, offline, leaseProtected bool, hooks ownershipGuardHooks) (*ownershipGuard, error) {
	mode, err := resolveConsistencyMode(offline, leaseProtected)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(accounts) == 0 {
		return noopOwnershipGuard(ctx), nil
	}
	backend := normalizeLeaseBackend(cfg.HA.Lease.Backend)
	customAssigner := hooks.buildAssigner != nil
	if !customAssigner && backend == "memory" && mode == consistencyOffline {
		return noopOwnershipGuard(ctx), nil
	}
	hooks = hooks.withDefaults()
	cfgCopy := *cfg
	cfgCopy.HA.Lease.Backend = backend
	assigner, closeAssigner, err := hooks.buildAssigner(ctx, &cfgCopy)
	if err != nil {
		return nil, fmt.Errorf("lease backend %s: %w", backend, err)
	}
	probe := mode == consistencyOffline
	ttl := leaseTTLFromConfig(cfg)
	if probe {
		if ttl <= 0 {
			ttl = 10 * time.Second
		}
	} else if ttl < 30*time.Second {
		ttl = 30 * time.Second
	}
	releaseLeases := func(leases []lease.Lease) error {
		if len(leases) == 0 {
			return nil
		}
		relCtx, cancel := context.WithTimeout(context.Background(), leaseReleaseTimeout)
		defer cancel()
		var errs []error
		for _, h := range slices.Backward(leases) {
			if err := assigner.Release(relCtx, h); err != nil {
				errs = append(errs, fmt.Errorf("release lease %s: %w", h.Key, err))
			}
		}
		return errors.Join(errs...)
	}
	closeBackend := func() error {
		if closeAssigner == nil {
			return nil
		}
		return closeAssigner()
	}
	var held []lease.Lease
	for _, ref := range accounts {
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(err, releaseLeases(held), closeBackend())
		}
		key := "account/" + ref.Key()
		l, err := assigner.Acquire(ctx, key, ttl)
		if err != nil {
			if errors.Is(err, lease.ErrHeld) {
				err = fmt.Errorf("%w: account %s is actively owned; stop the owning node before running this operation", lease.ErrHeld, ref.Key())
			} else {
				err = fmt.Errorf("acquire lease for account %s: %w", ref.Key(), err)
			}
			return nil, errors.Join(err, releaseLeases(held), closeBackend())
		}
		if probe {
			if relErr := releaseLeases([]lease.Lease{l}); relErr != nil {
				return nil, errors.Join(fmt.Errorf("release lease probe for account %s: %w", ref.Key(), relErr), closeBackend())
			}
			continue
		}
		held = append(held, l)
	}
	if probe {
		if err := closeBackend(); err != nil {
			return nil, fmt.Errorf("close lease backend: %w", err)
		}
		return noopOwnershipGuard(ctx), nil
	}
	opCtx, cancel := context.WithCancel(ctx)
	guard := &ownershipGuard{
		ctx:      opCtx,
		cancel:   cancel,
		held:     held,
		assigner: assigner,
		closer:   closeAssigner,
	}
	interval := max(ttl/3, 100*time.Millisecond)
	tickCh, stopTicker := hooks.newTicker(interval)
	guard.wg.Go(func() {
		if stopTicker != nil {
			defer stopTicker()
		}
		for {
			select {
			case <-opCtx.Done():
				return
			case _, ok := <-tickCh:
				if !ok {
					return
				}
				for i := range guard.held {
					if opCtx.Err() != nil {
						return
					}
					l := guard.held[i]
					l.Expires = hooks.now().Add(ttl)
					if err := assigner.Renew(opCtx, l); err != nil {
						if opCtx.Err() != nil {
							return
						}
						guard.failRenew(fmt.Errorf("%w: renew lease for %s: %w", ErrLeaseLost, l.Key, err))
						return
					}
					guard.held[i].Expires = l.Expires
				}
			}
		}
	})
	if hooks.afterAcquire != nil {
		hooks.afterAcquire(guard)
	}
	return guard, nil
}

func selectConfigAccounts(cfg *app.Config, accountFilter string) ([]app.AccountConfig, error) {
	if cfg == nil {
		return nil, errors.New("config is nil")
	}
	accounts := append([]app.AccountConfig(nil), cfg.Accounts...)
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].AccountRef().Key() < accounts[j].AccountRef().Key()
	})
	if strings.TrimSpace(accountFilter) == "" {
		if len(accounts) == 0 {
			return nil, errors.New("config has no accounts")
		}
		return accounts, nil
	}
	ref, err := identity.ParseKey(strings.TrimSpace(accountFilter))
	if err != nil {
		return nil, fmt.Errorf("--account: %w", err)
	}
	for _, ac := range accounts {
		if ac.AccountRef().Key() == ref.Key() {
			return []app.AccountConfig{ac}, nil
		}
	}
	return nil, fmt.Errorf("account %s not found in config", ref.Key())
}

func accountRefs(accounts []app.AccountConfig) []identity.AccountRef {
	out := make([]identity.AccountRef, 0, len(accounts))
	for _, ac := range accounts {
		out = append(out, ac.AccountRef())
	}
	return out
}

func printRedactedError(stderr io.Writer, prefix string, err error, cfg *app.Config) {
	if err == nil {
		return
	}
	msg := err.Error()
	if cfg != nil {
		msg = secret.Redact(msg, cfg.SecretValues()...)
	}
	fmt.Fprintf(stderr, "%s: %s\n", prefix, msg)
}
