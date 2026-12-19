package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type authoritativePendingSpool struct {
	*spool.Memory
	pending atomic.Uint64
	fail    atomic.Bool
}

func (s *authoritativePendingSpool) Stats() spool.Stats {
	st := s.Memory.Stats()
	// 故意隐藏本实例本地计数，证明 Drain/Status 使用 PendingCounter（#636）。
	st.Pending = 0
	return st
}

func (s *authoritativePendingSpool) PendingCount(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.fail.Load() {
		return 0, errors.New("redis stream unavailable")
	}
	return s.pending.Load(), nil
}

// TestManagerDrainUsesAuthoritativeSpoolPendingAndRetainsLease636 回归 #636：
// 本地 Stats.Pending=0 但权威 PendingCount>0（预置/重启 backlog）时，Drain 必须
// 在 spool 阶段返回 ErrDrainIncomplete 并保留租约；归零后重试才释放租约。
func TestManagerDrainUsesAuthoritativeSpoolPendingAndRetainsLease636(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "pending-auth"}
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	sp := &authoritativePendingSpool{Memory: spool.NewMemory()}
	sp.pending.Store(1)
	spoolStage := make(chan struct{})
	var stageOnce syncOnce
	var rtRef *Runtime
	mgr, err := NewAccountManager(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
			rt, err := New(Config{
				Account: ref,
				Sources: []transport.Source{mock.NewSource(ref)},
				Codec:   drainCodec{},
				Spool:   sp,
				Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
			})
			if err == nil {
				rtRef = rt
				rt.drainStageHook = func(stage string) {
					if stage == DrainStageSpool {
						stageOnce.Do(func() { close(spoolStage) })
					}
				}
			}
			return rt, err
		},
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Stop(stopCtx)
	})
	if st := mgr.Status(); len(st) != 1 || st[0].Spool.Pending != 1 {
		t.Fatalf("Status spool pending = %+v, want authoritative 1", st)
	}

	drainCtx, cancelDrain := context.WithCancel(context.Background())
	type outcome struct {
		res DrainResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := mgr.Drain(drainCtx, account)
		done <- outcome{res, err}
	}()
	select {
	case <-spoolStage:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not reach spool stage")
	}
	cancelDrain()
	var got outcome
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not return after cancel")
	}
	if !errors.Is(got.err, ErrDrainIncomplete) || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("Drain error = %v, want incomplete+canceled", got.err)
	}
	var incomplete *DrainIncompleteError
	if !errors.As(got.err, &incomplete) || incomplete.Stage != DrainStageSpool || incomplete.SpoolPending != 1 {
		t.Fatalf("incomplete = %+v, want spool stage pending 1", incomplete)
	}
	if got.res.Phase != DrainPhaseDraining || got.res.SpoolPending != 1 {
		t.Fatalf("Drain result = %+v, want draining pending 1", got.res)
	}
	if len(mgr.Accounts()) != 1 {
		t.Fatalf("Drain released account despite pending backlog: %v", mgr.Accounts())
	}
	other, err := NewAccountManager(ManagerConfig{
		Leases: leases, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second,
		NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
			return New(Config{
				Account: ref, Sources: []transport.Source{mock.NewSource(ref)},
				Codec: drainCodec{}, Spool: spool.NewMemory(),
				Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
			})
		},
	})
	if err != nil {
		t.Fatalf("other manager: %v", err)
	}
	if err := other.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("other Start: %v", err)
	}
	if got := len(other.Accounts()); got != 0 {
		t.Fatalf("second node acquired lease while pending drain retained it: %d", got)
	}
	_ = other.Stop(ctx)

	// backlog 清零后重试 Drain 成功释放租约。
	sp.pending.Store(0)
	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRetry()
	res, err := mgr.Drain(retryCtx, account)
	if err != nil {
		t.Fatalf("Drain retry: %v", err)
	}
	if res.Phase != DrainPhaseStopped || res.SpoolPending != 0 {
		t.Fatalf("retry result = %+v, want stopped pending 0", res)
	}
	if rtRef != nil {
		_ = rtRef
	}
	if _, err := leases.Acquire(ctx, "account/"+account.Key(), time.Minute); err != nil {
		t.Fatalf("lease not released after authoritative pending reached 0: %v", err)
	}
}

// syncOnce 是测试内最小屏障，避免依赖外部计时。
type syncOnce struct{ done atomic.Bool }

func (o *syncOnce) Do(f func()) {
	if o.done.CompareAndSwap(false, true) {
		f()
	}
}
