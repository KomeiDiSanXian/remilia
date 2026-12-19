package main

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type shutdownTestCodec struct{}

func (shutdownTestCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{DedupKey: string(d.Receipt), Chat: event.Chat{ID: "chat-1"}}, nil
}

func (shutdownTestCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

type contextBlockStopper struct {
	calls int
}

func (s *contextBlockStopper) Stop(ctx context.Context) error {
	s.calls++
	<-ctx.Done()
	return ctx.Err()
}

type shutdownReleaseRecord struct {
	lease  lease.Lease
	ctxErr error
}

type shutdownRecordingLease struct {
	lease.Assigner
	mu       sync.Mutex
	releases []shutdownReleaseRecord
}

func (l *shutdownRecordingLease) Release(ctx context.Context, in lease.Lease) error {
	l.mu.Lock()
	l.releases = append(l.releases, shutdownReleaseRecord{lease: in, ctxErr: ctx.Err()})
	l.mu.Unlock()
	return l.Assigner.Release(ctx, in)
}

func (l *shutdownRecordingLease) snapshot() []shutdownReleaseRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]shutdownReleaseRecord(nil), l.releases...)
}

type manualShutdownContext struct {
	timeout time.Duration
	ctx     context.Context
	cancel  context.CancelFunc
}

type shutdownStopFunc func(context.Context) error

func (f shutdownStopFunc) Stop(ctx context.Context) error { return f(ctx) }

type shutdownStageObservation struct {
	mu      sync.Mutex
	entered chan string
	ctxErrs []error
}

func newShutdownStageObservation() *shutdownStageObservation {
	return &shutdownStageObservation{entered: make(chan string, 3)}
}

func (o *shutdownStageObservation) wrap(name string, inner contextStopper) contextStopper {
	return shutdownStopFunc(func(ctx context.Context) error {
		o.mu.Lock()
		o.ctxErrs = append(o.ctxErrs, ctx.Err())
		o.mu.Unlock()
		o.entered <- name
		return inner.Stop(ctx)
	})
}

func (o *shutdownStageObservation) waitEntered(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-o.entered:
		if got != want {
			t.Fatalf("shutdown stage entered = %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("shutdown stage %q did not start (deadlock guard)", want)
	}
}

func (o *shutdownStageObservation) snapshotErrs() []error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]error(nil), o.ctxErrs...)
}

// TestShutdownNodeIndependentBudgetsAndLeaseRelease565 回归 #565：慢 admin/pProf
// 各自耗尽并取消自己的宽限 context 后，manager 仍获得独立的完整预算并完成
// runtime 停止与租约释放；总关闭不阻塞在共享的过期 context 上。
func TestShutdownNodeIndependentBudgetsAndLeaseRelease565(t *testing.T) {
	adminStarted := make(chan struct{})
	adminDone := make(chan struct{})
	reqCtx, cancelReq := context.WithCancel(context.Background())
	t.Cleanup(cancelReq)
	admin, err := control.New(control.Config{
		Node: "node-a",
		Addr: "127.0.0.1:0",
		Doctor: func(ctx context.Context) doctor.Report {
			close(adminStarted)
			<-ctx.Done()
			close(adminDone)
			return doctor.Report{}
		},
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := admin.Start(); err != nil {
		t.Fatalf("admin.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = admin.Stop(ctx)
	})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+admin.Addr()+"/api/v1/doctor", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	clientDone := make(chan struct{})
	go func() {
		resp, _ := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		close(clientDone)
	}()
	select {
	case <-adminStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("admin handler did not start (deadlock guard)")
	}

	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "shutdown565"}
	base := lease.NewMemory()
	t.Cleanup(base.Close)
	leases := &shutdownRecordingLease{Assigner: base}
	factory := func(ref identity.AccountRef) (*runtime.Runtime, error) {
		return runtime.New(runtime.Config{
			Account: ref,
			Sources: []transport.Source{mock.NewSource(ref)},
			Codec:   shutdownTestCodec{},
			Spool:   spool.NewMemory(),
			Handler: runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime:    factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := mgr.Start(context.Background(), []identity.AccountRef{account}); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Stop(context.Background()) })

	pprof := &contextBlockStopper{}
	requests := make(chan manualShutdownContext)
	obs := newShutdownStageObservation()
	result := make(chan error, 1)
	go func() {
		result <- shutdownNode(shutdownOptions{
			admin:          obs.wrap("admin", admin),
			pprof:          obs.wrap("pprof", pprof),
			manager:        obs.wrap("manager", mgr),
			adminTimeout:   adminShutdownTimeout,
			pprofTimeout:   pprofShutdownTimeout,
			managerTimeout: managerShutdownTimeout,
			logf:           func(string, ...any) {},
			newContext: func(timeout time.Duration) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				requests <- manualShutdownContext{timeout: timeout, ctx: ctx, cancel: cancel}
				return ctx, cancel
			},
		})
	}()

	nextRequest := func(stage string, want time.Duration) manualShutdownContext {
		t.Helper()
		select {
		case req := <-requests:
			if req.timeout != want {
				t.Fatalf("%s timeout = %s, want %s", stage, req.timeout, want)
			}
			return req
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not receive an independent shutdown context (deadlock guard)", stage)
			return manualShutdownContext{}
		}
	}

	adminCtx := nextRequest("admin", adminShutdownTimeout)
	if err := adminCtx.ctx.Err(); err != nil {
		t.Fatalf("admin context expired before Stop: %v", err)
	}
	obs.waitEntered(t, "admin")
	adminCtx.cancel()
	select {
	case <-adminDone:
	case <-time.After(5 * time.Second):
		t.Fatal("admin handler not force-closed after its budget expired")
	}

	pprofCtx := nextRequest("pprof", pprofShutdownTimeout)
	obs.waitEntered(t, "pprof")
	pprofCtx.cancel()

	_ = nextRequest("manager", managerShutdownTimeout)
	obs.waitEntered(t, "manager")
	if pprof.calls != 1 {
		t.Fatalf("pprof Stop calls = %d, want 1", pprof.calls)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("shutdownNode error = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdownNode did not return after manager stop (deadlock guard)")
	}
	// 每个阶段进入 Stop 时其独立 context 都必须仍然有效（未共享、未被
	// 前一阶段耗尽/取消）。
	stageErrs := obs.snapshotErrs()
	if len(stageErrs) != 3 {
		t.Fatalf("shutdown stages entered = %d, want 3", len(stageErrs))
	}
	for i, ctxErr := range stageErrs {
		if ctxErr != nil {
			t.Fatalf("shutdown stage %d received expired context: %v", i, ctxErr)
		}
	}
	select {
	case <-clientDone:
	case <-time.After(5 * time.Second):
		t.Fatal("admin client request did not finish after shutdown")
	}
	recs := leases.snapshot()
	if len(recs) != 1 {
		t.Fatalf("lease releases = %d, want 1", len(recs))
	}
	if recs[0].ctxErr != nil {
		t.Fatalf("lease release ctx error = %v, want live bounded context", recs[0].ctxErr)
	}
	if _, err := base.Acquire(context.Background(), "account/"+account.Key(), time.Minute); err != nil {
		t.Fatalf("lease not released by shutdown: %v", err)
	}
}

type failingShutdownManager struct{ err error }

func (m failingShutdownManager) Stop(context.Context) error { return m.err }

// TestShutdownNodeReportsManagerError565 验证 manager/租约释放失败会返回给
// 调用方，进程退出码/错误能反映未完成的关闭结果（#565）。
func TestShutdownNodeReportsManagerError565(t *testing.T) {
	want := errors.New("lease release failed")
	err := shutdownNode(shutdownOptions{
		manager:        failingShutdownManager{err: want},
		managerTimeout: managerShutdownTimeout,
	})
	if !errors.Is(err, want) {
		t.Fatalf("shutdownNode error = %v, want %v", err, want)
	}
}
