package runtime

import (
	"context"
	"errors"
	"sync"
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

type renewOrderLease struct {
	lease.Assigner
	mu           sync.Mutex
	order        []string
	entered      chan struct{}
	ctxCanceled  chan struct{}
	releaseRenew chan struct{}
	enteredOnce  sync.Once
	canceledOnce sync.Once
}

func (l *renewOrderLease) record(op string) {
	l.mu.Lock()
	l.order = append(l.order, op)
	l.mu.Unlock()
}
func (l *renewOrderLease) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.order...)
}
func (l *renewOrderLease) Renew(ctx context.Context, in lease.Lease) error {
	l.record("renew-start")
	l.enteredOnce.Do(func() { close(l.entered) })
	<-ctx.Done()
	l.canceledOnce.Do(func() { close(l.ctxCanceled) })
	<-l.releaseRenew
	l.record("renew-exit")
	return ctx.Err()
}
func (l *renewOrderLease) Release(ctx context.Context, in lease.Lease) error {
	l.record("release")
	return l.Assigner.Release(ctx, in)
}

// TestManagerDrainWaitsRenewLoopBeforeRelease635 回归 #635：Drain 必须等续租
// 协程退出后再 Release，避免 Release 与在途 Renew 竞争。
func TestManagerDrainWaitsRenewLoopBeforeRelease635(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-renew-order"}
	base := lease.NewMemory()
	t.Cleanup(base.Close)
	leases := &renewOrderLease{
		Assigner: base, entered: make(chan struct{}), ctxCanceled: make(chan struct{}),
		releaseRenew: make(chan struct{}),
	}
	ticker := newManagerManualTicker()
	stageOutbox := make(chan struct{})
	var stageOnce sync.Once
	var rtRef *Runtime
	mgr, err := NewAccountManager(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: time.Second,
		NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
			rt, err := New(Config{
				Account: ref, Sources: []transport.Source{mock.NewSource(ref)},
				Codec: drainCodec{}, Spool: spool.NewMemory(),
				Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
			})
			if err == nil {
				rtRef = rt
				rt.drainStageHook = func(stage string) {
					if stage == DrainStageOutbox {
						stageOnce.Do(func() { close(stageOutbox) })
					}
				}
			}
			return rt, err
		},
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	// 使用 manual ticker hook 需要重建；这里直接替换 newTicker 不现实，
	// 改用 newAccountManagerWithHooks。
	_ = mgr
	mgr, err = newAccountManagerWithHooks(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: time.Second,
		NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
			rt, err := New(Config{
				Account: ref, Sources: []transport.Source{mock.NewSource(ref)},
				Codec: drainCodec{}, Spool: spool.NewMemory(),
				Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
			})
			if err == nil {
				rtRef = rt
				rt.drainStageHook = func(stage string) {
					if stage == DrainStageOutbox {
						stageOnce.Do(func() { close(stageOutbox) })
					}
				}
			}
			return rt, err
		},
	}, managerHooks{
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
	if rtRef == nil {
		t.Fatal("runtime not built")
	}
	ticker.Tick()
	select {
	case <-leases.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("renew loop did not enter Renew")
	}
	type outcome struct {
		res DrainResult
		err error
	}
	drainDone := make(chan outcome, 1)
	go func() {
		res, err := mgr.Drain(ctx, account)
		drainDone <- outcome{res, err}
	}()
	select {
	case <-stageOutbox:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not complete runtime drain")
	}
	select {
	case <-leases.ctxCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not cancel renew context")
	}
	for _, op := range leases.snapshot() {
		if op == "release" {
			t.Fatalf("Release called before renew loop exit: %v", leases.snapshot())
		}
	}
	close(leases.releaseRenew)
	select {
	case got := <-drainDone:
		if got.err != nil || got.res.Phase != DrainPhaseStopped {
			t.Fatalf("Drain = %+v, %v; want stopped/nil", got.res, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not return after renew exit")
	}
	order := leases.snapshot()
	if len(order) < 3 || order[0] != "renew-start" || order[1] != "renew-exit" || order[2] != "release" {
		t.Fatalf("release/renew order = %v, want renew-exit before release", order)
	}
}

type transientRenew635Lease struct {
	base  time.Time
	ttl   time.Duration
	calls atomic.Int32
	mu    sync.Mutex
}

func (l *transientRenew635Lease) Acquire(_ context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	l.mu.Lock()
	base := l.base
	l.mu.Unlock()
	return lease.Lease{Key: key, Owner: "o", Epoch: 1, Expires: base.Add(ttl)}, nil
}
func (l *transientRenew635Lease) Renew(context.Context, lease.Lease) error {
	l.calls.Add(1)
	return errors.New("transient storage unreachable")
}
func (l *transientRenew635Lease) Release(context.Context, lease.Lease) error { return nil }
func (l *transientRenew635Lease) Watch(context.Context) (<-chan lease.Assignment, error) {
	ch := make(chan lease.Assignment)
	close(ch)
	return ch, nil
}

// TestManagerTransientRenewErrorRetriesUntilLeaseExpiry635 回归 #635：grace=0
// 时瞬态 Renew 错误不得让健康 owner 在 lease TTL 到期前 self-fence。
func TestManagerTransientRenewErrorRetriesUntilLeaseExpiry635(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "transient-renew"}
	baseTime := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	leases := &transientRenew635Lease{base: baseTime, ttl: 10 * time.Second}
	ticker := newManagerManualTicker()
	processed := make(chan struct{}, 8)
	errCh := make(chan error, 2)
	var nowNS atomic.Int64
	nowNS.Store(baseTime.UnixNano())
	now := func() time.Time { return time.Unix(0, nowNS.Load()).UTC() }
	mgr, err := newAccountManagerWithHooks(ManagerConfig{
		Leases:         leases,
		LeaseTTL:       10 * time.Second,
		RenewInterval:  time.Second,
		SelfFenceGrace: 0,
		NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
			return New(Config{
				Account: ref, Sources: []transport.Source{mock.NewSource(ref)},
				Codec: drainCodec{}, Spool: spool.NewMemory(),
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
		now: now,
		newTicker: func(time.Duration) (<-chan time.Time, func()) {
			return ticker.source(time.Second)
		},
		afterRenewFailure: func() { processed <- struct{}{} },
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
	waitManagerSignal(t, "first transient failure", processed)
	if got := len(mgr.Accounts()); got != 1 {
		t.Fatalf("account fenced before lease expiry: %d", got)
	}
	// 推进到 5s（仍早于 10s TTL）：再次瞬态错误仍不得 fence。
	nowNS.Store(baseTime.Add(5 * time.Second).UnixNano())
	ticker.Tick()
	waitManagerSignal(t, "second transient failure", processed)
	if got := len(mgr.Accounts()); got != 1 {
		t.Fatalf("account fenced before lease expiry despite grace=0: %d", got)
	}
	// 越过 TTL（11s）：本地已知租约可能已失效，必须 self-fence。
	nowNS.Store(baseTime.Add(11 * time.Second).UnixNano())
	ticker.Tick()
	select {
	case <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not self-fence after lease expiry")
	}
	if got := len(mgr.Accounts()); got != 0 {
		t.Fatalf("account still owned after lease TTL expiry: %d", got)
	}
	if got := leases.calls.Load(); got < 3 {
		t.Fatalf("renew attempts = %d, want >= 3", got)
	}
}
