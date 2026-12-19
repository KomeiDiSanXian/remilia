package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// TestRuntimeAndManagerDrainSnapshotsAgree626 覆盖 #626：直接 Runtime.Drain
// 与 AccountManager.Status/Draining 在并发观察、abort 与最终完成时读取同一
// 份 drain 状态；AccountManager.Drain 不再维护第二份 phase/时间/错误。
func TestRuntimeAndManagerDrainSnapshotsAgree626(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-single-owner"}
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)

	handlerStarted := make(chan struct{})
	handlerRelease := make(chan struct{})
	handlerDone := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(handlerRelease) }) }
	t.Cleanup(releaseHandler)
	var mu sync.Mutex
	var source *mock.Source
	var runtimeRef *Runtime
	factory := func(ref identity.AccountRef) (*Runtime, error) {
		src := mock.NewSource(ref)
		mu.Lock()
		source = src
		mu.Unlock()
		rt, err := New(Config{
			Account: ref,
			Sources: []transport.Source{src},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error {
				once.Do(func() { close(handlerStarted) })
				<-handlerRelease
				close(handlerDone)
				return nil
			}),
		})
		if err != nil {
			return nil, err
		}
		mu.Lock()
		runtimeRef = rt
		mu.Unlock()
		return rt, nil
	}
	mgr, err := NewAccountManager(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 50 * time.Millisecond,
		NewRuntime:    factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer stopCancel()
		_ = mgr.Stop(stopCtx)
	})
	mu.Lock()
	src, rt := source, runtimeRef
	mu.Unlock()
	if src == nil || rt == nil {
		t.Fatal("runtime not captured")
	}
	if !src.Push(transport.Delivery{Receipt: "r626", Raw: transport.RawEvent{Payload: []byte("x")}}) {
		t.Fatal("Push failed")
	}
	select {
	case <-handlerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start (deadlock guard)")
	}

	chatsEntered := make(chan struct{})
	var chatsOnce sync.Once
	rt.drainStageHook = func(stage string) {
		if stage == DrainStageChats {
			chatsOnce.Do(func() { close(chatsEntered) })
		}
	}
	drainCtx, cancelDrain := context.WithCancel(ctx)
	drainDone := make(chan error, 1)
	go func() {
		_, err := rt.Drain(drainCtx)
		drainDone <- err
	}()
	select {
	case <-chatsEntered:
	case <-time.After(5 * time.Second):
		cancelDrain()
		t.Fatal("direct Runtime.Drain did not reach chats stage (deadlock guard)")
	}

	// 观察阶段：直接 Runtime.Drain 启动后 manager 立即看到相同 draining 状态。
	snap := rt.DrainSnapshot()
	if snap.Phase != DrainPhaseDraining || snap.StartedAt.IsZero() {
		t.Fatalf("runtime snapshot while draining = %+v", snap)
	}
	if !mgr.Draining() {
		t.Fatal("manager Draining() = false while direct Runtime.Drain is draining")
	}
	statuses := mgr.Status()
	if len(statuses) != 1 || statuses[0].Drain.Phase != snap.Phase ||
		!statuses[0].Drain.StartedAt.Equal(snap.StartedAt) {
		t.Fatalf("manager status while draining = %+v, runtime snapshot = %+v", statuses, snap)
	}

	// abort：Runtime.Drain 返回 ErrDrainIncomplete，manager 观察同一错误与 phase。
	cancelDrain()
	select {
	case err := <-drainDone:
		if !errors.Is(err, ErrDrainIncomplete) || !errors.Is(err, context.Canceled) {
			t.Fatalf("aborted Drain error = %v, want ErrDrainIncomplete + Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("direct Runtime.Drain did not abort (deadlock guard)")
	}
	snap = rt.DrainSnapshot()
	if snap.Phase != DrainPhaseDraining || !strings.Contains(snap.Error, context.Canceled.Error()) {
		t.Fatalf("runtime snapshot after abort = %+v", snap)
	}
	statuses = mgr.Status()
	if len(statuses) != 1 || statuses[0].Drain.Phase != snap.Phase ||
		statuses[0].Drain.Error != snap.Error || !mgr.Draining() {
		t.Fatalf("manager status after abort = %+v, snapshot = %+v", statuses, snap)
	}

	// 释放 handler 后由 AccountManager.Drain 完成剩余阶段并 Release/Stop。
	releaseHandler()
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not finish (deadlock guard)")
	}
	res, err := mgr.Drain(ctx, account)
	if err != nil {
		t.Fatalf("AccountManager.Drain: %v", err)
	}
	if res.Phase != DrainPhaseStopped {
		t.Fatalf("manager Drain result phase = %s, want stopped", res.Phase)
	}
	if mgr.Draining() {
		t.Fatal("manager still draining after completion")
	}
	if rt.DrainPhase() != DrainPhaseStopped {
		t.Fatalf("runtime DrainPhase = %s, want stopped", rt.DrainPhase())
	}
	statuses = mgr.Status()
	if len(statuses) != 1 || statuses[0].Owned || statuses[0].Drain.Phase != DrainPhaseStopped {
		t.Fatalf("manager status after completion = %+v", statuses)
	}
}

// TestDirectRuntimeDrainVisibleToManagerBeforeRelease626 验证直接 Runtime.Drain
// 成功完成后 manager Status 立即显示 Drained，随后 Manager.Drain 完成 Release。
func TestDirectRuntimeDrainVisibleToManagerBeforeRelease626(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-direct-ok"}
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	var mu sync.Mutex
	var runtimeRef *Runtime
	factory := func(ref identity.AccountRef) (*Runtime, error) {
		rt, err := New(Config{
			Account: ref,
			Sources: []transport.Source{mock.NewSource(ref)},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			return nil, err
		}
		mu.Lock()
		runtimeRef = rt
		mu.Unlock()
		return rt, nil
	}
	mgr, err := NewAccountManager(ManagerConfig{
		Leases: leases, LeaseTTL: time.Minute, RenewInterval: 50 * time.Millisecond, NewRuntime: factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer stopCancel()
		_ = mgr.Stop(stopCtx)
	})
	mu.Lock()
	rt := runtimeRef
	mu.Unlock()
	if _, err := rt.Drain(ctx); err != nil {
		t.Fatalf("direct Runtime.Drain: %v", err)
	}
	if rt.DrainPhase() != DrainPhaseDrained {
		t.Fatalf("runtime phase = %s, want drained", rt.DrainPhase())
	}
	statuses := mgr.Status()
	if len(statuses) != 1 || statuses[0].Drain.Phase != DrainPhaseDrained {
		t.Fatalf("manager status after direct drain = %+v, want drained", statuses)
	}
	res, err := mgr.Drain(ctx, account)
	if err != nil {
		t.Fatalf("AccountManager.Drain after direct drain: %v", err)
	}
	if res.Phase != DrainPhaseStopped {
		t.Fatalf("manager drain phase = %s, want stopped", res.Phase)
	}
}
