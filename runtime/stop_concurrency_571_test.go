package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type closeRecordingOutbox struct {
	*effect.MemoryOutbox
	closes atomic.Int32
}

func (o *closeRecordingOutbox) Close(ctx context.Context) error {
	o.closes.Add(1)
	return o.MemoryOutbox.Close(ctx)
}

func waitStopStage(t *testing.T, stages <-chan string, want string) {
	t.Helper()
	for {
		select {
		case got := <-stages:
			if got == want {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("Stop did not reach stage %q (deadlock guard)", want)
		}
	}
}

func waitStopSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

type blockingStopLifecycle struct {
	fakeLifecycle
	stopStarted chan struct{}
	releaseStop chan struct{}
	stopErr     error
}

func (l *blockingStopLifecycle) Stop(ctx context.Context) error {
	close(l.stopStarted)
	<-l.releaseStop
	l.stops.Add(1)
	return l.stopErr
}

func releaseOnce(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// TestRuntimeConcurrentStopWaitsForDrain571 回归 #571：首个 Stop 阻塞在排空
// chat handler 时，并发 Stop 不得提前返回 nil；两者必须等待 cleanup 完成后
// 观察一致结果，且重复 Stop 不重复执行关闭钩子。
func TestRuntimeConcurrentStopWaitsForDrain571(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "stop571"}
		src := mock.NewSource(account)
		sp := spool.NewMemory()
		sent := make(chan effect.Effect, 2)
		memOutbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
			Workers: 1,
			Send: func(_ context.Context, e effect.Effect) error {
				sent <- e
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		outbox := &closeRecordingOutbox{MemoryOutbox: memOutbox}
		lc := &fakeLifecycle{}
		handlerStarted := make(chan struct{})
		releaseHandler := make(chan struct{})
		release := releaseOnce(releaseHandler)
		stages := make(chan string, 16)
		var rt *Runtime
		rt, err = New(Config{
			Account:     account,
			Sources:     []transport.Source{src},
			Codec:       testCodec{},
			Spool:       sp,
			Outbox:      outbox,
			CloseOutbox: true,
			Lifecycle:   lc,
			Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
				close(handlerStarted)
				<-releaseHandler
				return rt.Emit(ctx, effect.Effect{
					ID:       "eff-" + e.DedupKey,
					DedupKey: "eff-" + e.DedupKey,
					ShardKey: "s",
					Action:   effect.ActionSend,
				})
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() {
			release()
			_ = rt.Stop(context.Background())
		}()
		rt.stopStageHook = func(stage string) { stages <- stage }
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
			t.Fatal("Push failed")
		}
		waitStopSignal(t, "handler start", handlerStarted)

		firstDone := make(chan error, 1)
		go func() { firstDone <- rt.Stop(ctx) }()
		waitStopStage(t, stages, "chats")

		secondDone := make(chan error, 1)
		go func() { secondDone <- rt.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-secondDone:
			t.Fatalf("concurrent Stop returned before cleanup completed: %v", err)
		default:
		}
		if got := sp.Stats().Pending; got != 1 {
			t.Fatalf("spool pending while handler blocked = %d, want 1", got)
		}
		if got := outbox.closes.Load(); got != 0 {
			t.Fatalf("outbox closed while handler blocked: %d", got)
		}
		if got := lc.stops.Load(); got != 0 {
			t.Fatalf("lifecycle stopped while handler blocked: %d", got)
		}

		release()
		for name, ch := range map[string]chan error{"first": firstDone, "second": secondDone} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("%s Stop = %v, want nil", name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s Stop did not return after cleanup (deadlock guard)", name)
			}
		}
		if stats := sp.Stats(); stats.Committed != 1 || stats.Pending != 0 {
			t.Fatalf("spool stats = %+v, want committed=1 pending=0", stats)
		}
		select {
		case e := <-sent:
			if e.DedupKey != "eff-r1" {
				t.Fatalf("outbox effect = %+v, want eff-r1", e)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("effect was not sent before Stop completed")
		}
		if got := outbox.closes.Load(); got != 1 {
			t.Fatalf("outbox closes = %d, want 1", got)
		}
		if got := lc.stops.Load(); got != 1 {
			t.Fatalf("lifecycle stops = %d, want 1", got)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("repeated Stop after completion = %v, want nil", err)
		}
		if outbox.closes.Load() != 1 || lc.stops.Load() != 1 {
			t.Fatal("repeated Stop re-ran close hooks")
		}
	})
}

// TestRuntimeStopCallerCancellationDoesNotAbortCleanup571 回归 #571：
// 调用者 ctx 取消/超时只结束该调用者的等待并返回 ctx 错误，不中止共享清理；
// 后续调用者继续等待并观察清理结果（不返回虚假成功）。
func TestRuntimeStopCallerCancellationDoesNotAbortCleanup571(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "stop571-cancel"}
		src := mock.NewSource(account)
		sp := spool.NewMemory()
		lc := &fakeLifecycle{}
		handlerStarted := make(chan struct{})
		releaseHandler := make(chan struct{})
		release := releaseOnce(releaseHandler)
		stages := make(chan string, 16)
		var rt *Runtime
		rt, err := New(Config{
			Account:   account,
			Sources:   []transport.Source{src},
			Codec:     testCodec{},
			Spool:     sp,
			Lifecycle: lc,
			Handler: HandlerFunc(func(context.Context, event.Event) error {
				close(handlerStarted)
				<-releaseHandler
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() {
			release()
			_ = rt.Stop(context.Background())
		}()
		rt.stopStageHook = func(stage string) { stages <- stage }
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
			t.Fatal("Push failed")
		}
		waitStopSignal(t, "handler start", handlerStarted)

		firstCtx, cancelFirst := context.WithCancel(context.Background())
		firstDone := make(chan error, 1)
		go func() { firstDone <- rt.Stop(firstCtx) }()
		waitStopStage(t, stages, "chats")
		cancelFirst()
		synctest.Wait()
		select {
		case err := <-firstDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled initiator Stop = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("canceled initiator Stop did not return")
		}

		waiterCtx, cancelWaiter := context.WithCancel(context.Background())
		waiterDone := make(chan error, 1)
		go func() { waiterDone <- rt.Stop(waiterCtx) }()
		synctest.Wait()
		select {
		case err := <-waiterDone:
			t.Fatalf("waiter returned before cancellation: %v", err)
		default:
		}
		cancelWaiter()
		synctest.Wait()
		select {
		case err := <-waiterDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled waiter Stop = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("canceled waiter Stop did not return")
		}

		liveDone := make(chan error, 1)
		go func() { liveDone <- rt.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-liveDone:
			t.Fatalf("live waiter returned while cleanup blocked: %v", err)
		default:
		}

		release()
		select {
		case err := <-liveDone:
			if err != nil {
				t.Fatalf("live waiter Stop = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("live waiter did not return after cleanup (deadlock guard)")
		}
		if got := lc.stops.Load(); got != 1 {
			t.Fatalf("lifecycle stops = %d, want exactly 1 cleanup", got)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("repeated Stop after completion = %v, want nil", err)
		}
		if lc.stops.Load() != 1 {
			t.Fatal("repeated Stop re-ran cleanup")
		}
	})
}

// TestRuntimeConcurrentStopSharesErrorAndPrepared571 覆盖 #571 的错误传播与
// prepared-only 边界：首个 Stop 的清理错误被所有并发/后续调用者观察，
// prepared-only 的并发 Stop 也等待同一清理完成。
func TestRuntimeConcurrentStopSharesErrorAndPrepared571(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "stop571-error"}
		stopErr := errors.New("onstop failed")
		stopEntered := make(chan struct{})
		releaseStop := make(chan struct{})
		release := releaseOnce(releaseStop)
		var onStopCalls atomic.Int32
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{mock.NewSource(account)},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
			OnStop: func(context.Context) error {
				if onStopCalls.Add(1) == 1 {
					close(stopEntered)
				}
				<-releaseStop
				return stopErr
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() {
			release()
			_ = rt.Stop(context.Background())
		}()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		firstDone := make(chan error, 1)
		go func() { firstDone <- rt.Stop(ctx) }()
		waitStopSignal(t, "OnStop enter", stopEntered)
		secondDone := make(chan error, 1)
		go func() { secondDone <- rt.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-secondDone:
			t.Fatalf("concurrent Stop returned before error cleanup completed: %v", err)
		default:
		}
		release()
		for name, ch := range map[string]chan error{"first": firstDone, "second": secondDone} {
			select {
			case err := <-ch:
				if !errors.Is(err, stopErr) {
					t.Fatalf("%s Stop error = %v, want %v", name, err, stopErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s Stop did not return (deadlock guard)", name)
			}
		}
		if err := rt.Stop(ctx); !errors.Is(err, stopErr) {
			t.Fatalf("repeated Stop error = %v, want %v", err, stopErr)
		}
		if got := onStopCalls.Load(); got != 1 {
			t.Fatalf("OnStop calls = %d, want 1", got)
		}

		preparedAccount := identity.AccountRef{Tenant: "t", Platform: "p", Account: "stop571-prepared"}
		lc := &blockingStopLifecycle{
			stopStarted: make(chan struct{}),
			releaseStop: make(chan struct{}),
		}
		releasePrepared := releaseOnce(lc.releaseStop)
		prepared, err := New(Config{
			Account:   preparedAccount,
			Sources:   []transport.Source{mock.NewSource(preparedAccount)},
			Codec:     testCodec{},
			Spool:     spool.NewMemory(),
			Lifecycle: lc,
			Handler:   HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			t.Fatalf("New prepared: %v", err)
		}
		defer func() {
			releasePrepared()
			_ = prepared.Stop(context.Background())
		}()
		if err := prepared.Prepare(ctx); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		prepFirst := make(chan error, 1)
		go func() { prepFirst <- prepared.Stop(ctx) }()
		waitStopSignal(t, "prepared lifecycle stop", lc.stopStarted)
		prepSecond := make(chan error, 1)
		go func() { prepSecond <- prepared.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-prepSecond:
			t.Fatalf("concurrent prepared Stop returned before cleanup completed: %v", err)
		default:
		}
		releasePrepared()
		for name, ch := range map[string]chan error{"prepared first": prepFirst, "prepared second": prepSecond} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("%s Stop = %v, want nil", name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s Stop did not return (deadlock guard)", name)
			}
		}
		if got := lc.stops.Load(); got != 1 {
			t.Fatalf("prepared lifecycle stops = %d, want 1", got)
		}
	})
}

type leaseReleaseRecord struct {
	lease  lease.Lease
	ctxErr error
}

type recordingReleaseLease struct {
	lease.Assigner
	mu            sync.Mutex
	releases      []leaseReleaseRecord
	released      chan leaseReleaseRecord
	releaseErrFor map[string]error
}

func newRecordingReleaseLease(base lease.Assigner) *recordingReleaseLease {
	return &recordingReleaseLease{
		Assigner:      base,
		released:      make(chan leaseReleaseRecord, 16),
		releaseErrFor: make(map[string]error),
	}
}

func (l *recordingReleaseLease) Release(ctx context.Context, in lease.Lease) error {
	rec := leaseReleaseRecord{lease: in, ctxErr: ctx.Err()}
	l.mu.Lock()
	l.releases = append(l.releases, rec)
	injected := l.releaseErrFor[in.Key]
	l.mu.Unlock()
	select {
	case l.released <- rec:
	default:
	}
	if injected != nil {
		return injected
	}
	return l.Assigner.Release(ctx, in)
}

func (l *recordingReleaseLease) snapshot() []leaseReleaseRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]leaseReleaseRecord(nil), l.releases...)
}

// TestAccountManagerConcurrentStopWaitsForRelease571 回归 #571：Runtime 清理
// 阻塞时并发 AccountManager.Stop 不得返回 nil，必须等待 runtime 停止与租约
// 释放完成后才报告成功。
func TestAccountManagerConcurrentStopWaitsForRelease571(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "mgr571"}
		base := lease.NewMemory()
		leases := newRecordingReleaseLease(base)
		handlerStarted := make(chan struct{})
		releaseHandler := make(chan struct{})
		release := releaseOnce(releaseHandler)
		stages := make(chan string, 16)
		var accountSource *mock.Source
		factory := func(ref identity.AccountRef) (*Runtime, error) {
			src := mock.NewSource(ref)
			accountSource = src
			var rt *Runtime
			var err error
			rt, err = New(Config{
				Account: ref,
				Sources: []transport.Source{src},
				Codec:   testCodec{},
				Spool:   spool.NewMemory(),
				Handler: HandlerFunc(func(context.Context, event.Event) error {
					close(handlerStarted)
					<-releaseHandler
					return nil
				}),
			})
			if err == nil {
				rt.stopStageHook = func(stage string) { stages <- stage }
			}
			return rt, err
		}
		mgr, err := NewAccountManager(ManagerConfig{
			Leases:        leases,
			LeaseTTL:      time.Minute,
			RenewInterval: 30 * time.Second,
			NewRuntime:    factory,
		})
		if err != nil {
			t.Fatalf("NewAccountManager: %v", err)
		}
		t.Cleanup(base.Close)
		if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			release()
			_ = mgr.Stop(context.Background())
		}()
		// 推送事件触发阻塞 handler。
		if accountSource == nil || !accountSource.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
			t.Fatal("Push failed")
		}
		waitStopSignal(t, "handler start", handlerStarted)

		firstDone := make(chan error, 1)
		go func() { firstDone <- mgr.Stop(ctx) }()
		waitStopStage(t, stages, "chats")
		secondDone := make(chan error, 1)
		go func() { secondDone <- mgr.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-secondDone:
			t.Fatalf("concurrent AccountManager.Stop returned before cleanup: %v", err)
		default:
		}
		if got := len(leases.snapshot()); got != 0 {
			t.Fatalf("lease released before runtime cleanup completed: %d", got)
		}

		release()
		for name, ch := range map[string]chan error{"first": firstDone, "second": secondDone} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("%s AccountManager.Stop = %v, want nil", name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s AccountManager.Stop did not return (deadlock guard)", name)
			}
		}
		recs := leases.snapshot()
		if len(recs) != 1 {
			t.Fatalf("lease releases = %d, want 1", len(recs))
		}
		if recs[0].ctxErr != nil {
			t.Fatalf("lease Release ctx error = %v, want live context", recs[0].ctxErr)
		}
		if _, err := base.Acquire(ctx, "account/"+account.Key(), time.Minute); err != nil {
			t.Fatalf("lease still held after AccountManager.Stop: %v", err)
		}
		if err := mgr.Stop(ctx); err != nil {
			t.Fatalf("repeated AccountManager.Stop = %v, want nil", err)
		}
		if got := len(leases.snapshot()); got != 1 {
			t.Fatalf("repeated AccountManager.Stop released again: %d", got)
		}
	})
}

// TestAccountManagerStopReleasesAllLeasesDespiteRuntimeAndReleaseErrors565 回归
// #565：一个账号 runtime 停止报错、另一个租约释放报错时，其余账号的租约仍
// 必须使用非过期 context 逐一释放；所有错误合并返回且可重复观察。
func TestAccountManagerStopReleasesAllLeasesDespiteRuntimeAndReleaseErrors565(t *testing.T) {
	ctx := context.Background()
	accounts := []identity.AccountRef{
		{Tenant: "t", Platform: "p", Account: "badstop"},
		{Tenant: "t", Platform: "p", Account: "badrelease"},
		{Tenant: "t", Platform: "p", Account: "good"},
	}
	base := lease.NewMemory()
	defer base.Close()
	leases := newRecordingReleaseLease(base)
	stopErr := errors.New("runtime stop failed")
	releaseErr := errors.New("lease backend release failed")
	leases.releaseErrFor["account/"+accounts[1].Key()] = releaseErr
	var releaseFailedLease lease.Lease
	factory := func(ref identity.AccountRef) (*Runtime, error) {
		cfg := Config{
			Account: ref,
			Sources: []transport.Source{mock.NewSource(ref)},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		}
		if ref.Account == "badstop" {
			cfg.OnStop = func(context.Context) error { return stopErr }
		}
		return New(cfg)
	}
	mgr, err := NewAccountManager(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime:    factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := mgr.Start(ctx, accounts); err != nil {
		t.Fatalf("Start: %v", err)
	}
	err = mgr.Stop(ctx)
	if !errors.Is(err, stopErr) || !errors.Is(err, releaseErr) {
		t.Fatalf("Stop error = %v, want joined stopErr and releaseErr", err)
	}
	recs := leases.snapshot()
	if len(recs) != len(accounts) {
		t.Fatalf("release attempts = %d, want %d (all held accounts)", len(recs), len(accounts))
	}
	for _, rec := range recs {
		if rec.ctxErr != nil {
			t.Fatalf("release %s ctx error = %v, want live context", rec.lease.Key, rec.ctxErr)
		}
		if rec.lease.Key == "account/"+accounts[1].Key() {
			releaseFailedLease = rec.lease
		}
	}
	// badrelease 之后的 good 仍被实际释放，可立即被新 owner 获取。
	if _, err := base.Acquire(ctx, "account/"+accounts[2].Key(), time.Minute); err != nil {
		t.Fatalf("good lease not released after another release error: %v", err)
	}
	if _, err := base.Acquire(ctx, "account/"+accounts[0].Key(), time.Minute); err != nil {
		t.Fatalf("badstop lease not released after runtime stop error: %v", err)
	}
	if err := mgr.Stop(ctx); !errors.Is(err, stopErr) || !errors.Is(err, releaseErr) {
		t.Fatalf("repeated Stop error = %v, want same joined result", err)
	}
	if got := len(leases.snapshot()); got != len(accounts) {
		t.Fatalf("repeated Stop re-released leases: %d", got)
	}
	if releaseFailedLease.Key != "" {
		_ = base.Release(ctx, releaseFailedLease)
	}
}

// TestAccountManagerStopCanceledCallerReleasesLeasesWithLiveContext565 回归
// #565/#571：调用者 ctx 在 runtime 停止期间取消时，调用者得到 ctx 错误，
// 但共享清理继续并以非过期 context 释放租约，后续调用者等待清理完成。
func TestAccountManagerStopCanceledCallerReleasesLeasesWithLiveContext565(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "mgr565"}
		base := lease.NewMemory()
		leases := newRecordingReleaseLease(base)
		handlerStarted := make(chan struct{})
		releaseHandler := make(chan struct{})
		release := releaseOnce(releaseHandler)
		stages := make(chan string, 16)
		var accountSource *mock.Source
		factory := func(ref identity.AccountRef) (*Runtime, error) {
			src := mock.NewSource(ref)
			accountSource = src
			var rt *Runtime
			var err error
			rt, err = New(Config{
				Account: ref,
				Sources: []transport.Source{src},
				Codec:   testCodec{},
				Spool:   spool.NewMemory(),
				Handler: HandlerFunc(func(context.Context, event.Event) error {
					close(handlerStarted)
					<-releaseHandler
					return nil
				}),
			})
			if err == nil {
				rt.stopStageHook = func(stage string) { stages <- stage }
			}
			return rt, err
		}
		mgr, err := NewAccountManager(ManagerConfig{
			Leases:        leases,
			LeaseTTL:      time.Minute,
			RenewInterval: 30 * time.Second,
			NewRuntime:    factory,
		})
		if err != nil {
			t.Fatalf("NewAccountManager: %v", err)
		}
		t.Cleanup(base.Close)
		if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			release()
			_ = mgr.Stop(context.Background())
		}()
		if accountSource == nil || !accountSource.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
			t.Fatal("Push failed")
		}
		waitStopSignal(t, "handler start", handlerStarted)

		callerCtx, cancelCaller := context.WithCancel(context.Background())
		firstDone := make(chan error, 1)
		go func() { firstDone <- mgr.Stop(callerCtx) }()
		waitStopStage(t, stages, "chats")
		cancelCaller()
		synctest.Wait()
		select {
		case err := <-firstDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled AccountManager.Stop = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("canceled AccountManager.Stop did not return")
		}
		if got := len(leases.snapshot()); got != 0 {
			t.Fatalf("lease released while runtime cleanup still blocked: %d", got)
		}

		secondDone := make(chan error, 1)
		go func() { secondDone <- mgr.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-secondDone:
			t.Fatalf("second AccountManager.Stop returned while cleanup blocked: %v", err)
		default:
		}
		release()
		select {
		case err := <-secondDone:
			if err != nil {
				t.Fatalf("second AccountManager.Stop = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("second AccountManager.Stop did not return (deadlock guard)")
		}
		recs := leases.snapshot()
		if len(recs) != 1 || recs[0].ctxErr != nil {
			t.Fatalf("lease releases = %+v, want 1 with live context", recs)
		}
		if _, err := base.Acquire(ctx, "account/"+account.Key(), time.Minute); err != nil {
			t.Fatalf("lease still held after AccountManager.Stop cleanup: %v", err)
		}
	})
}
