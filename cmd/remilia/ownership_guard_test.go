package main

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

type guardFakeAssigner struct {
	mu          sync.Mutex
	acquireErr  error
	renewErr    error
	releaseErr  error
	epoch       uint64
	acquired    []lease.Lease
	renewed     []lease.Lease
	released    []lease.Lease
	renewCalls  int
	releaseCall int
}

func (f *guardFakeAssigner) Acquire(ctx context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	if err := ctx.Err(); err != nil {
		return lease.Lease{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.acquireErr != nil {
		return lease.Lease{}, f.acquireErr
	}
	f.epoch++
	l := lease.Lease{Key: key, Owner: "test-owner", Epoch: f.epoch}
	f.acquired = append(f.acquired, l)
	return l, nil
}

func (f *guardFakeAssigner) Renew(ctx context.Context, l lease.Lease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewCalls++
	f.renewed = append(f.renewed, l)
	return f.renewErr
}

func (f *guardFakeAssigner) Release(ctx context.Context, l lease.Lease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCall++
	f.released = append(f.released, l)
	return f.releaseErr
}

func (f *guardFakeAssigner) Watch(context.Context) (<-chan lease.Assignment, error) {
	return nil, errors.New("watch not supported in fake")
}

func (f *guardFakeAssigner) renewCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renewCalls
}

func (f *guardFakeAssigner) releasedLeases() []lease.Lease {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]lease.Lease(nil), f.released...)
}

func (f *guardFakeAssigner) renewedLeases() []lease.Lease {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]lease.Lease(nil), f.renewed...)
}

type guardHarness struct {
	hooks       ownershipGuardHooks
	assigner    *guardFakeAssigner
	guardCh     chan *ownershipGuard
	tickCh      chan time.Time
	unblock     chan struct{}
	unblockOnce sync.Once
	mu          sync.Mutex
	now         time.Time
	closeErr    error
	tickerDur   time.Duration
	blocked     bool
}

func newGuardHarness(t *testing.T, assigner *guardFakeAssigner) *guardHarness {
	t.Helper()
	h := &guardHarness{
		assigner: assigner,
		guardCh:  make(chan *ownershipGuard, 1),
		tickCh:   make(chan time.Time, 1),
		unblock:  make(chan struct{}),
		now:      time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
	}
	h.hooks = ownershipGuardHooks{
		buildAssigner: func(context.Context, *app.Config) (lease.Assigner, func() error, error) {
			return assigner, func() error {
				h.mu.Lock()
				defer h.mu.Unlock()
				return h.closeErr
			}, nil
		},
		now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.now
		},
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			h.mu.Lock()
			h.tickerDur = d
			h.mu.Unlock()
			return h.tickCh, func() {}
		},
	}
	t.Cleanup(h.releaseBlock)
	return h
}

func (h *guardHarness) blockAfterAcquire() {
	h.mu.Lock()
	h.blocked = true
	h.mu.Unlock()
	h.hooks.afterAcquire = func(g *ownershipGuard) {
		h.guardCh <- g
		<-h.unblock
	}
}

func (h *guardHarness) releaseBlock() {
	h.unblockOnce.Do(func() { close(h.unblock) })
}

func (h *guardHarness) setNow(t time.Time) {
	h.mu.Lock()
	h.now = t
	h.mu.Unlock()
}

func (h *guardHarness) setCloseErr(err error) {
	h.mu.Lock()
	h.closeErr = err
	h.mu.Unlock()
}

func testGuardConfig() *app.Config {
	return &app.Config{
		Node: app.NodeConfig{ID: "guard-test-node"},
		HA: app.HAConfig{
			Lease: app.LeaseConfig{Backend: "file", TTL: "45s"},
		},
	}
}

func testGuardRefs() []identity.AccountRef {
	return []identity.AccountRef{{Tenant: "default", Platform: "onebot", Account: "10001"}}
}

func waitGuardCanceled(t *testing.T, g *ownershipGuard) {
	t.Helper()
	select {
	case <-g.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("ownership guard context was not canceled after renew failure")
	}
}

type guardAcquireResult struct {
	guard *ownershipGuard
	err   error
}

// TestOwnershipGuardAbortsOnLeaseLoss 证明续约返回存储错误或租约被抢占时：
// guard 记录 typed ErrLeaseLost、取消操作上下文、使用注入时钟计算新过期时间，
// Close 返回/保持 lease-lost 错误；忽略 Renew 错误的实现会失败。
func TestOwnershipGuardAbortsOnLeaseLoss(t *testing.T) {
	ttl := 45 * time.Second
	cases := []struct {
		name       string
		renewErr   error
		wantLease  error
		wantInText string
	}{
		{name: "renew_storage_error", renewErr: errors.New("redis disconnected"), wantInText: "redis disconnected"},
		{name: "stolen_lease_stale", renewErr: lease.ErrStale, wantLease: lease.ErrStale, wantInText: "stale"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// #729：续约失败/租约丢失路径使用注入时钟与手动 ticker，在 synctest 气泡内验证。
			synctest.Test(t, func(t *testing.T) {
				assigner := &guardFakeAssigner{renewErr: tc.renewErr}
				h := newGuardHarness(t, assigner)
				h.blockAfterAcquire()
				resultCh := make(chan guardAcquireResult, 1)
				var g *ownershipGuard
				t.Cleanup(func() {
					h.releaseBlock()
					synctest.Wait()
					if g == nil {
						select {
						case g = <-h.guardCh:
						default:
						}
					}
					if g == nil {
						select {
						case res := <-resultCh:
							g = res.guard
						default:
						}
					}
					if g != nil {
						_ = g.Close()
					}
				})
				go func() {
					g, err := acquireOwnershipGuardWith(context.Background(), testGuardConfig(), testGuardRefs(), false, true, h.hooks)
					resultCh <- guardAcquireResult{guard: g, err: err}
				}()

				select {
				case g = <-h.guardCh:
				case res := <-resultCh:
					g = res.guard
					t.Fatalf("acquire returned before test barrier: guard=%v err=%v", res.guard != nil, res.err)
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for ownership guard acquisition")
				}
				advanced := h.now.Add(7 * time.Second)
				h.setNow(advanced)
				h.tickCh <- h.now

				waitGuardCanceled(t, g)
				lost := g.Err()
				if !errors.Is(lost, ErrLeaseLost) {
					t.Fatalf("guard.Err() = %v, want ErrLeaseLost", lost)
				}
				if tc.wantLease != nil && !errors.Is(lost, tc.wantLease) {
					t.Fatalf("guard.Err() = %v, want wrapped %v", lost, tc.wantLease)
				}
				if !strings.Contains(lost.Error(), tc.wantInText) {
					t.Fatalf("guard.Err() = %q, want substring %q", lost, tc.wantInText)
				}
				if !errors.Is(g.Context().Err(), context.Canceled) {
					t.Fatalf("guard context err = %v, want context.Canceled", g.Context().Err())
				}
				renewed := assigner.renewedLeases()
				if len(renewed) != 1 {
					t.Fatalf("renew calls = %d, want 1", len(renewed))
				}
				wantExpiry := advanced.Add(ttl)
				if !renewed[0].Expires.Equal(wantExpiry) {
					t.Fatalf("renew lease expiry = %s, want injected now+ttl %s", renewed[0].Expires, wantExpiry)
				}

				h.releaseBlock()
				var res guardAcquireResult
				select {
				case res = <-resultCh:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for guard acquisition result")
				}
				if res.err != nil || res.guard != g {
					t.Fatalf("acquire result = guard:%p err:%v, want same guard and nil error", res.guard, res.err)
				}
				closeErr := g.Close()
				if !errors.Is(closeErr, ErrLeaseLost) {
					t.Fatalf("Close error = %v, want ErrLeaseLost", closeErr)
				}
				if tc.wantLease != nil && !errors.Is(closeErr, tc.wantLease) {
					t.Fatalf("Close error = %v, want wrapped %v", closeErr, tc.wantLease)
				}
				again := g.Close()
				if again == nil || again.Error() != closeErr.Error() {
					t.Fatalf("second Close = %v, want same error as first (%v)", again, closeErr)
				}
				released := assigner.releasedLeases()
				if len(released) != 1 || released[0].Key != "account/default/onebot/10001" {
					t.Fatalf("released leases = %+v, want account lease", released)
				}
				countAfterClose := assigner.renewCount()
				select {
				case h.tickCh <- advanced:
				default:
				}
				if got := assigner.renewCount(); got != countAfterClose {
					t.Fatalf("renew continued after Close: %d -> %d", countAfterClose, got)
				}
			})
		})
	}
}

// TestOwnershipGuardSurfacesReleaseAndCloseErrors 证明 Release/backend Close
// 失败不会被忽略，Close 可重复读取同一错误。
func TestOwnershipGuardSurfacesReleaseAndCloseErrors(t *testing.T) {
	releaseErr := errors.New("release backend unavailable")
	closeErr := errors.New("assigner close failed")
	assigner := &guardFakeAssigner{releaseErr: releaseErr}
	h := newGuardHarness(t, assigner)
	h.setCloseErr(closeErr)
	refs := []identity.AccountRef{
		{Tenant: "default", Platform: "onebot", Account: "10001"},
		{Tenant: "default", Platform: "onebot", Account: "10002"},
	}
	guard, err := acquireOwnershipGuardWith(context.Background(), testGuardConfig(), refs, false, true, h.hooks)
	if err != nil {
		t.Fatalf("acquireOwnershipGuardWith: %v", err)
	}
	closeErrGot := guard.Close()
	if !errors.Is(closeErrGot, releaseErr) {
		t.Fatalf("Close error = %v, want release error", closeErrGot)
	}
	if !errors.Is(closeErrGot, closeErr) {
		t.Fatalf("Close error = %v, want backend close error", closeErrGot)
	}
	if guard.Err() != nil {
		t.Fatalf("guard.Err() = %v, want nil without renew failure", guard.Err())
	}
	if errors.Is(closeErrGot, ErrLeaseLost) {
		t.Fatalf("Close error = %v, unexpectedly marked lease lost", closeErrGot)
	}
	released := assigner.releasedLeases()
	if len(released) != 2 {
		t.Fatalf("released leases = %d, want 2", len(released))
	}
	// 逆序释放。
	wantFirst := "account/" + refs[1].Key()
	if released[0].Key != wantFirst {
		t.Fatalf("first released = %s, want reverse order %s", released[0].Key, wantFirst)
	}
	if again := guard.Close(); again == nil || again.Error() != closeErrGot.Error() {
		t.Fatalf("second Close = %v, want same joined error", again)
	}
}

// TestOwnershipGuardCancelsBackupCreateRestoreMigrateOnLeaseLoss 证明三个 CLI
// 操作都使用 guard.Context() 并在续约失败后取消：在写目标前失败并返回 typed
// ErrLeaseLost；若调用方继续使用原始 ctx，目标会被创建/写入，测试失败。
func TestOwnershipGuardCancelsBackupCreateRestoreMigrateOnLeaseLoss(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"

	runWithBlockedLoss := func(t *testing.T, op func(context.Context, ownershipGuardHooks) error) error {
		t.Helper()
		assigner := &guardFakeAssigner{renewErr: errors.New("lease partition")}
		h := newGuardHarness(t, assigner)
		h.blockAfterAcquire()
		resultCh := make(chan error, 1)
		go func() { resultCh <- op(ctx, h.hooks) }()

		var g *ownershipGuard
		select {
		case g = <-h.guardCh:
		case err := <-resultCh:
			t.Fatalf("operation returned before guard barrier: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ownership guard")
		}
		h.tickCh <- h.now
		waitGuardCanceled(t, g)
		if !errors.Is(g.Err(), ErrLeaseLost) {
			t.Fatalf("guard.Err() = %v, want ErrLeaseLost", g.Err())
		}
		h.releaseBlock()
		select {
		case err := <-resultCh:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for operation result")
			return nil
		}
	}

	t.Run("backup_create", func(t *testing.T) {
		cfgPath := writeCLIBackupConfig(t, filepath.Join(root, "create-src"), cliTestConfigOptions{
			Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
			StateBackend: "file",
		})
		seedCLIAccountEntries(t, cfgPath, acct, []cliSeedEntry{{Namespace: "fsm", Key: "k", Value: []byte(`{"schema_version":1,"value":"v"}`)}})
		cfg := loadCLITestConfig(t, cfgPath)
		archive := filepath.Join(root, "lease-lost-create.rbk")
		err := runWithBlockedLoss(t, func(ctx context.Context, hooks ownershipGuardHooks) error {
			return executeBackupCreate(ctx, cfg, backupCreateOptions{
				ConfigPath:     cfgPath,
				Out:            archive,
				LeaseProtected: true,
				guardHooks:     hooks,
			}, io.Discard)
		})
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("backup create error = %v, want ErrLeaseLost", err)
		}
		assertFileAbsent(t, archive)
	})

	t.Run("backup_restore", func(t *testing.T) {
		srcCfg := writeCLIBackupConfig(t, filepath.Join(root, "restore-src"), cliTestConfigOptions{
			Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
			StateBackend: "file",
		})
		seedCLIAccountEntries(t, srcCfg, acct, []cliSeedEntry{{Namespace: "fsm", Key: "k", Value: []byte(`{"schema_version":1,"value":"v"}`)}})
		archive := filepath.Join(root, "lease-lost-restore.rbk")
		code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", archive, "--offline")
		assertCode(t, code, 0, out, errOut)

		dstRoot := filepath.Join(root, "restore-dst")
		dstCfgPath := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
			Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
			StateBackend: "file",
		})
		dstCfg := loadCLITestConfig(t, dstCfgPath)
		err := runWithBlockedLoss(t, func(ctx context.Context, hooks ownershipGuardHooks) error {
			return executeBackupRestore(ctx, dstCfg, backupRestoreOptions{
				Archive:        archive,
				LeaseProtected: true,
				guardHooks:     hooks,
			}, io.Discard)
		})
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("backup restore error = %v, want ErrLeaseLost", err)
		}
		assertFileAbsent(t, filepath.Join(dstRoot, "account-0-state"))
	})

	t.Run("state_migrate", func(t *testing.T) {
		srcCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "migrate-src"), cliTestConfigOptions{
			Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
			StateBackend: "file",
		})
		seedCLIAccountEntries(t, srcCfgPath, acct, []cliSeedEntry{{Namespace: "fsm", Key: "k", Value: []byte(`{"schema_version":1,"value":"v"}`)}})
		cfg := loadCLITestConfig(t, srcCfgPath)
		dstRoot := filepath.Join(root, "migrate-dst")
		err := runWithBlockedLoss(t, func(ctx context.Context, hooks ownershipGuardHooks) error {
			return executeStateMigrate(ctx, cfg, stateMigrateOptions{
				ConfigPath:     srcCfgPath,
				ToBackend:      "sqlite",
				ToDir:          dstRoot,
				LeaseProtected: true,
				guardHooks:     hooks,
			}, io.Discard)
		})
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("state migrate error = %v, want ErrLeaseLost", err)
		}
		assertFileAbsent(t, filepath.Join(dstRoot, "default", "onebot", "10001", "state.db"))
	})
}

// TestBackupCreateSurfacesReleaseFailure 证明操作结束时的 Release 失败会通过
// 返回值暴露，而不是被 defer 静默丢弃。
func TestBackupCreateSurfacesReleaseFailure(t *testing.T) {
	root := t.TempDir()
	acct := "default/onebot/10001"
	cfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, cfgPath, acct, []cliSeedEntry{{Namespace: "fsm", Key: "k", Value: []byte(`{"schema_version":1,"value":"v"}`)}})
	releaseErr := errors.New("release failed in test")
	assigner := &guardFakeAssigner{releaseErr: releaseErr}
	h := newGuardHarness(t, assigner)
	// afterAcquire 保留为 nil：guard 直接返回，操作完成写入后在 defer Close 中失败。
	h.hooks.afterAcquire = nil
	archive := filepath.Join(root, "release-error.rbk")
	err := executeBackupCreate(context.Background(), loadCLITestConfig(t, cfgPath), backupCreateOptions{
		ConfigPath:     cfgPath,
		Out:            archive,
		LeaseProtected: true,
		guardHooks:     h.hooks,
	}, io.Discard)
	if !errors.Is(err, releaseErr) {
		t.Fatalf("backup create error = %v, want release failure", err)
	}
	if !strings.Contains(err.Error(), "release failed in test") {
		t.Fatalf("backup create error = %q, want release failure detail", err)
	}
}
