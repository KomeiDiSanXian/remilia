package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

type releaseProbeCall734 struct {
	ctxErr error
	lease  lease.Lease
}

// staleRenewProbeLease734 让 Renew 明确返回 ErrStale，从而立即触发 self-fence；
// Release 可注入错误并记录调用时的 ctx 状态。
type staleRenewProbeLease734 struct {
	lease.Assigner
	released   chan releaseProbeCall734
	releaseErr error
}

func (p *staleRenewProbeLease734) Renew(context.Context, lease.Lease) error {
	return lease.ErrStale
}

func (p *staleRenewProbeLease734) Release(ctx context.Context, l lease.Lease) error {
	err := p.releaseErr
	if err == nil {
		err = p.Assigner.Release(ctx, l)
	}
	p.released <- releaseProbeCall734{ctxErr: ctx.Err(), lease: l}
	return err
}

func newManager734Lease(base *controllableLease, owner string, releaseErr error) *staleRenewProbeLease734 {
	return &staleRenewProbeLease734{
		Assigner:   base.node(owner),
		released:   make(chan releaseProbeCall734, 1),
		releaseErr: releaseErr,
	}
}

// 回归 #734：Runtime.Stop 阻塞耗尽 5s 预算后，failAccount 的 Release 必须
// 使用独立的非过期 context，并让新 owner 立即接管。
func TestManagerFailAccountReleaseUsesFreshContextAfterBlockedStop734(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "failaccount-734"}
		base := newControllableLease(time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC))
		probe := newManager734Lease(base, "node-a", nil)
		ticker := newManagerManualTicker()
		lifecycle := &blockingStopLifecycle{
			stopStarted: make(chan struct{}),
			releaseStop: make(chan struct{}),
		}
		releaseStopOnce := releaseOnce(lifecycle.releaseStop)
		errCh := make(chan error, 4)
		mgrA, err := newAccountManagerWithHooks(ManagerConfig{
			Leases:         probe,
			LeaseTTL:       time.Minute,
			RenewInterval:  time.Second,
			SelfFenceGrace: 0,
			NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
				return New(Config{
					Account: ref, Sources: nil, Codec: testCodec{}, Spool: spool.NewMemory(),
					Lifecycle: lifecycle,
					Handler:   HandlerFunc(func(context.Context, event.Event) error { return nil }),
				})
			},
			OnError: func(err error) {
				select {
				case errCh <- err:
				default:
				}
			},
		}, managerHooks{
			now:       base.nowTime,
			newTicker: func(time.Duration) (<-chan time.Time, func()) { return ticker.source(time.Second) },
		})
		if err != nil {
			t.Fatalf("newAccountManagerWithHooks A: %v", err)
		}
		t.Cleanup(func() {
			releaseStopOnce()
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgrA.Stop(stopCtx)
		})
		if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start A: %v", err)
		}
		ticker.Tick()
		waitStopSignal(t, "failAccount lifecycle stop", lifecycle.stopStarted)
		var call releaseProbeCall734
		select {
		case call = <-probe.released:
		case <-time.After(10 * time.Second):
			t.Fatal("failAccount did not call Release")
		}
		if call.ctxErr != nil {
			t.Fatalf("Release context err = %v, want live context", call.ctxErr)
		}
		if call.lease.Owner != "node-a" || call.lease.Epoch == 0 {
			t.Fatalf("Release lease = %+v, want node-a with epoch", call.lease)
		}
		releaseStopOnce()

		// Release 已删除租约；新 owner 无需等待 TTL 即可立即接管并得到下一 epoch。
		base.mu.Lock()
		epochA := call.lease.Epoch
		base.mu.Unlock()
		probeB := newManager734Lease(base, "node-b", nil)
		mgrB, err := NewAccountManager(ManagerConfig{
			Leases:        probeB,
			LeaseTTL:      time.Minute,
			RenewInterval: 30 * time.Second,
			NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
				return New(Config{
					Account: ref, Codec: testCodec{}, Spool: spool.NewMemory(),
					Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
				})
			},
		})
		if err != nil {
			t.Fatalf("NewAccountManager B: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgrB.Stop(stopCtx)
		})
		if err := mgrB.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start B: %v", err)
		}
		status := mgrB.Status()
		if len(status) != 1 || !status[0].Owned || status[0].Epoch != epochA+1 {
			t.Fatalf("B status = %+v, want owned epoch %d", status, epochA+1)
		}
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("unexpected nil self-fence error")
			}
		default:
		}
	})
}

// 回归 #734：Release 的非 stale 错误必须通过 OnError 上报，不得静默吞掉。
func TestManagerFailAccountReportsNonStaleReleaseError734(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "failaccount-release-err-734"}
		base := newControllableLease(time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC))
		releaseBoom := errors.New("release backend boom")
		probe := newManager734Lease(base, "node-a", releaseBoom)
		ticker := newManagerManualTicker()
		errCh := make(chan error, 4)
		mgr, err := newAccountManagerWithHooks(ManagerConfig{
			Leases:         probe,
			LeaseTTL:       time.Minute,
			RenewInterval:  time.Second,
			SelfFenceGrace: 0,
			NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
				return New(Config{
					Account: ref, Codec: testCodec{}, Spool: spool.NewMemory(),
					Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
				})
			},
			OnError: func(err error) {
				select {
				case errCh <- err:
				default:
				}
			},
		}, managerHooks{
			now:       base.nowTime,
			newTicker: func(time.Duration) (<-chan time.Time, func()) { return ticker.source(time.Second) },
		})
		if err != nil {
			t.Fatalf("newAccountManagerWithHooks: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgr.Stop(stopCtx)
		})
		if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		ticker.Tick()
		select {
		case call := <-probe.released:
			if call.ctxErr != nil {
				t.Fatalf("Release context err = %v, want live context", call.ctxErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("failAccount did not call Release")
		}
		deadline := time.After(5 * time.Second)
		for {
			select {
			case err := <-errCh:
				if err != nil && strings.Contains(err.Error(), releaseBoom.Error()) {
					return
				}
			case <-deadline:
				t.Fatal("Release error was not reported through OnError")
			}
		}
	})
}
