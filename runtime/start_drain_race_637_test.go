package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type blockingConnectSource struct {
	ref        identity.AccountRef
	entered    chan struct{}
	canceled   chan struct{}
	release    chan struct{}
	ignoreCtx  bool
	enteredOne sync.Once
	cancelOne  sync.Once
}

func newBlockingConnectSource(ref identity.AccountRef, ignoreCtx bool) *blockingConnectSource {
	return &blockingConnectSource{
		ref: ref, entered: make(chan struct{}), canceled: make(chan struct{}),
		release: make(chan struct{}), ignoreCtx: ignoreCtx,
	}
}

func (s *blockingConnectSource) Identity() identity.AccountRef { return s.ref }
func (s *blockingConnectSource) Connect(ctx context.Context) error {
	s.enteredOne.Do(func() { close(s.entered) })
	go func() {
		<-ctx.Done()
		s.cancelOne.Do(func() { close(s.canceled) })
	}()
	if s.ignoreCtx {
		<-s.release
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.release:
		return nil
	}
}
func (s *blockingConnectSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (s *blockingConnectSource) Ack(context.Context, transport.Receipt) error { return nil }
func (s *blockingConnectSource) Nack(context.Context, transport.Receipt, error) error {
	return nil
}
func (s *blockingConnectSource) Shard() (int, int, bool)     { return 0, 1, false }
func (s *blockingConnectSource) Close(context.Context) error { return nil }

func waitSourceSignal637(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func newRaceManager637(t *testing.T, leases lease.Assigner, accounts []identity.AccountRef, src **blockingConnectSource, factoryCalls *atomic.Int32) *AccountManager {
	t.Helper()
	mgr, err := NewAccountManager(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
			factoryCalls.Add(1)
			var s *blockingConnectSource
			if src != nil && *src != nil {
				s = *src
			} else {
				s = newBlockingConnectSource(ref, true)
			}
			replay := false
			return New(Config{
				Account: ref,
				Sources: []transport.Source{s},
				Codec:   drainCodec{},
				Spool:   spool.NewMemory(),
				// 允许 Start 在 Connect 忽略取消时完成，以验证 post-Start 复查。
				ReplayOnStart: &replay,
				Handler:       HandlerFunc(func(context.Context, event.Event) error { return nil }),
			})
		},
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	return mgr
}

// #729：本文件启动/drain 竞态测试迁移到 synctest，阻塞 Connect 的释放门控
// 在 bubble 内通过 sync.Once + defer 保证失败路径也会关闭。
// TestManagerDrainDuringBlockedStart637 回归 #637：startOne 在 Connect 阻塞时
// 并发 Drain 不得返回 ErrNotOwned；必须标记 drain 意图、取消启动并等待
// runtime/lease 清理完成后返回 stopped，且 Reconcile 不复活 drained 账号。
func TestManagerDrainDuringBlockedStart637(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "race-drain"}
		leases := lease.NewMemory()
		t.Cleanup(leases.Close)
		src := newBlockingConnectSource(account, true)
		var calls atomic.Int32
		mgr := newRaceManager637(t, leases, []identity.AccountRef{account}, &src, &calls)
		var releaseOnce sync.Once
		releaseSource := func() { releaseOnce.Do(func() { close(src.release) }) }
		defer func() {
			releaseSource()
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgr.Stop(stopCtx)
		}()

		startErr := make(chan error, 1)
		go func() { startErr <- mgr.Start(ctx, []identity.AccountRef{account}) }()
		waitSourceSignal637(t, "Connect entered", src.entered)

		drainDone := make(chan struct {
			res DrainResult
			err error
		}, 1)
		go func() {
			res, err := mgr.Drain(ctx, account)
			drainDone <- struct {
				res DrainResult
				err error
			}{res, err}
		}()
		waitSourceSignal637(t, "start context canceled", src.canceled)
		select {
		case got := <-drainDone:
			t.Fatalf("Drain returned before blocked start released: %+v", got)
		default:
		}
		releaseSource()
		select {
		case err := <-startErr:
			if err != nil {
				t.Fatalf("Start error = %v, want nil (drain-aborted startup)", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return")
		}
		var got struct {
			res DrainResult
			err error
		}
		select {
		case got = <-drainDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Drain did not return")
		}
		if got.err != nil || got.res.Phase != DrainPhaseStopped {
			t.Fatalf("Drain = %+v, %v; want nil error + stopped", got.res, got.err)
		}
		if len(mgr.Accounts()) != 0 {
			t.Fatalf("account still active after Drain race: %v", mgr.Accounts())
		}
		if _, err := leases.Acquire(ctx, "account/"+account.Key(), time.Minute); err != nil {
			t.Fatalf("lease not released after drain-aborted start: %v", err)
		}
		if err := mgr.Reconcile(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Reconcile after drain: %v", err)
		}
		if len(mgr.Accounts()) != 0 {
			t.Fatalf("Reconcile resurrected drained account during startup race")
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mgr.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// TestManagerDrainAllCoversStartingAccount637 回归 #637：DrainAll 快照必须包含
// 正在启动的账号，不能漏掉后让其变成 active。
func TestManagerDrainAllCoversStartingAccount637(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "race-drain-all"}
		leases := lease.NewMemory()
		t.Cleanup(leases.Close)
		src := newBlockingConnectSource(account, true)
		var calls atomic.Int32
		mgr := newRaceManager637(t, leases, []identity.AccountRef{account}, &src, &calls)
		var releaseOnce sync.Once
		releaseSource := func() { releaseOnce.Do(func() { close(src.release) }) }
		defer func() {
			releaseSource()
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgr.Stop(stopCtx)
		}()

		startErr := make(chan error, 1)
		go func() { startErr <- mgr.Start(ctx, []identity.AccountRef{account}) }()
		waitSourceSignal637(t, "Connect entered", src.entered)
		type allOutcome struct {
			results []DrainResult
			err     error
		}
		done := make(chan allOutcome, 1)
		go func() {
			results, err := mgr.DrainAll(ctx)
			done <- allOutcome{results, err}
		}()
		waitSourceSignal637(t, "start context canceled", src.canceled)
		releaseSource()
		var got allOutcome
		select {
		case got = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("DrainAll did not return")
		}
		if got.err != nil || len(got.results) != 1 || got.results[0].Phase != DrainPhaseStopped {
			t.Fatalf("DrainAll = %+v, %v; want 1 stopped result", got.results, got.err)
		}
		select {
		case err := <-startErr:
			if err != nil {
				t.Fatalf("Start error = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return")
		}
		if len(mgr.Accounts()) != 0 {
			t.Fatalf("account active after DrainAll race: %v", mgr.Accounts())
		}
	})
}

// TestManagerStopCancelsBlockedStart637 回归 #637：Stop 必须取消并等待正在
// Connect 的 startOne 完成清理、释放租约后才返回。
func TestManagerStopCancelsBlockedStart637(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "race-stop"}
		leases := lease.NewMemory()
		t.Cleanup(leases.Close)
		src := newBlockingConnectSource(account, true)
		var calls atomic.Int32
		mgr := newRaceManager637(t, leases, []identity.AccountRef{account}, &src, &calls)
		var releaseOnce sync.Once
		releaseSource := func() { releaseOnce.Do(func() { close(src.release) }) }
		defer func() {
			releaseSource()
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgr.Stop(stopCtx)
		}()

		startErr := make(chan error, 1)
		go func() { startErr <- mgr.Start(ctx, []identity.AccountRef{account}) }()
		waitSourceSignal637(t, "Connect entered", src.entered)

		stopErr := make(chan error, 1)
		go func() { stopErr <- mgr.Stop(ctx) }()
		waitSourceSignal637(t, "start context canceled by Stop", src.canceled)
		select {
		case err := <-stopErr:
			t.Fatalf("Stop returned before blocked start finished cleanup: %v", err)
		default:
		}
		releaseSource()
		select {
		case err := <-stopErr:
			if err != nil {
				t.Fatalf("Stop error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not return")
		}
		select {
		case err := <-startErr:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("Start error after Stop = %v, want ErrClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return")
		}
		if len(mgr.Accounts()) != 0 {
			t.Fatalf("account active after Stop race: %v", mgr.Accounts())
		}
		if _, err := leases.Acquire(ctx, "account/"+account.Key(), time.Minute); err != nil {
			t.Fatalf("lease not released after Stop during start: %v", err)
		}
	})
}

// TestManagerReconcileSkipsInFlightStart637 回归 #637：Reconcile 不得对正在
// 启动的账号重复创建 runtime/抢租约。
func TestManagerReconcileSkipsInFlightStart637(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "race-reconcile"}
		leases := lease.NewMemory()
		t.Cleanup(leases.Close)
		src := newBlockingConnectSource(account, true)
		var calls atomic.Int32
		mgr := newRaceManager637(t, leases, []identity.AccountRef{account}, &src, &calls)
		var releaseOnce sync.Once
		releaseSource := func() { releaseOnce.Do(func() { close(src.release) }) }
		defer func() {
			releaseSource()
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgr.Stop(stopCtx)
		}()

		startErr := make(chan error, 1)
		go func() { startErr <- mgr.Start(ctx, []identity.AccountRef{account}) }()
		waitSourceSignal637(t, "Connect entered", src.entered)
		if err := mgr.Reconcile(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("factory calls = %d, want 1 (Reconcile must skip in-flight start)", got)
		}
		releaseSource()
		select {
		case err := <-startErr:
			if err != nil {
				t.Fatalf("Start error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return")
		}
		if len(mgr.Accounts()) != 1 {
			t.Fatalf("accounts after start = %v, want 1", mgr.Accounts())
		}
		// 阻塞源 Connect 返回后 Recv 立即等待 ctx；正常 Stop 清理。
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mgr.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}
