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

// ownershipGuard 持有账号租约（lease-protected/auto）或在离线模式完成可观测的
// 所有权探测；Close 必须释放所有租约并等待续约协程退出。
type ownershipGuard struct {
	once    sync.Once
	release func()
}

func (g *ownershipGuard) Close() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		if g.release != nil {
			g.release()
		}
	})
}

func noopOwnershipGuard() *ownershipGuard {
	return &ownershipGuard{release: func() {}}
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

// acquireOwnershipGuard 在备份/恢复/迁移前验证账号所有权，避免对运行中的节点
// 做不安全拷贝：
//   - lease-protected/auto：抢占并持有所选账号租约（account/<key>），续约直至 Close；
//   - offline：不长期持有租约，但仍探测并拒绝被其它节点持有的账号；
//   - memory lease 是进程本地租约，offline 模式没有跨进程所有权可探测。
//
// 任何模式遇到被其它节点持有的租约都会失败，且不会触碰源/目标数据。
func acquireOwnershipGuard(ctx context.Context, cfg *app.Config, accounts []identity.AccountRef, offline, leaseProtected bool) (*ownershipGuard, error) {
	mode, err := resolveConsistencyMode(offline, leaseProtected)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return noopOwnershipGuard(), nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	backend := normalizeLeaseBackend(cfg.HA.Lease.Backend)
	if backend == "memory" && mode == consistencyOffline {
		return noopOwnershipGuard(), nil
	}
	cfgCopy := *cfg
	cfgCopy.HA.Lease.Backend = backend
	assigner, closeAssigner, err := buildLease(ctx, &cfgCopy)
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
	var held []lease.Lease
	releaseHeld := func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, h := range slices.Backward(held) {
			_ = assigner.Release(relCtx, h)
		}
		_ = closeAssigner()
	}
	for _, ref := range accounts {
		if err := ctx.Err(); err != nil {
			releaseHeld()
			return nil, err
		}
		key := "account/" + ref.Key()
		l, err := assigner.Acquire(ctx, key, ttl)
		if err != nil {
			releaseHeld()
			if errors.Is(err, lease.ErrHeld) {
				return nil, fmt.Errorf("%w: account %s is actively owned; stop the owning node before running this operation", lease.ErrHeld, ref.Key())
			}
			return nil, fmt.Errorf("acquire lease for account %s: %w", ref.Key(), err)
		}
		held = append(held, l)
		if probe {
			relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			relErr := assigner.Release(relCtx, l)
			cancel()
			held = held[:len(held)-1]
			if relErr != nil {
				_ = closeAssigner()
				return nil, fmt.Errorf("release lease probe for account %s: %w", ref.Key(), relErr)
			}
		}
	}
	if probe {
		_ = closeAssigner()
		return noopOwnershipGuard(), nil
	}
	guardCtx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		interval := max(ttl/3, 100*time.Millisecond)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-guardCtx.Done():
				return
			case <-ticker.C:
				for i := range held {
					l := held[i]
					l.Expires = time.Now().Add(ttl)
					if err := assigner.Renew(guardCtx, l); err == nil {
						held[i].Expires = l.Expires
					}
				}
			}
		}
	})
	guard := &ownershipGuard{release: func() {
		cancel()
		wg.Wait()
		releaseHeld()
	}}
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
