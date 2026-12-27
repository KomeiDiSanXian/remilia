package plugin

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

type resourcesCloserFunc func() error

func (f resourcesCloserFunc) Close() error { return f() }

func resourcesTestClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func resourcesTestStackCount(needle string) (int, string) {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			stacks := string(buf[:n])
			count := 0
			for block := range strings.SplitSeq(stacks, "\n\n") {
				if strings.Contains(block, needle) {
					count++
				}
			}
			return count, stacks
		}
		buf = make([]byte, len(buf)*2)
	}
}

func TestResourcesNilAndDefaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		r.Go(nil)
		r.AddCloser(nil)
		r.AddCleanup("nil", nil)
		r.AddCancel(nil)
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() = %d, want 0", got)
		}
		if err := r.Start(nil); err != nil { //nolint:staticcheck // nil context is explicitly supported by Resources
			t.Fatalf("Start(nil) = %v, want nil", err)
		}
		if err := r.Stop(nil); err != nil { //nolint:staticcheck // nil context is explicitly supported by Resources
			t.Fatalf("Stop(nil) = %v, want nil", err)
		}
		if err := r.Close(nil); err != nil { //nolint:staticcheck // nil context is explicitly supported by Resources
			t.Fatalf("Close(nil) = %v, want nil", err)
		}
		if err := r.Close(nil); err != nil { //nolint:staticcheck // nil context is explicitly supported by Resources
			t.Fatalf("second Close(nil) = %v, want nil", err)
		}

		r2 := NewResources(&Context{})
		if err := r2.Start(context.Background()); err != nil {
			t.Fatalf("Start with empty Context: %v", err)
		}
		if err := r2.Close(context.Background()); err != nil {
			t.Fatalf("Close with empty Context: %v", err)
		}
	})
}

func TestResourcesWorkersDeferredUntilStartAndCanceledOnStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type ctxKey struct{}
		base := context.WithValue(context.Background(), ctxKey{}, "lifecycle-value")
		r := NewResources(&Context{Ctx: base})
		runCtxCh := make(chan context.Context, 1)
		finished := make(chan struct{})
		r.Go(func(ctx context.Context) {
			runCtxCh <- ctx
			<-ctx.Done()
			close(finished)
		})

		select {
		case <-runCtxCh:
			t.Fatal("worker ran before Start (Setup/standby must not start workers)")
		default:
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() before Start = %d, want 0", got)
		}

		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		runCtx := <-runCtxCh
		if runCtx == base {
			t.Fatal("worker received lifecycle base context directly, want derived context")
		}
		if got := runCtx.Value(ctxKey{}); got != "lifecycle-value" {
			t.Fatalf("derived context value = %v, want lifecycle-value", got)
		}
		if runCtx.Err() != nil {
			t.Fatalf("derived context canceled before Stop: %v", runCtx.Err())
		}
		if got := r.Running(); got != 1 {
			t.Fatalf("Running() after Start = %d, want 1", got)
		}

		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if !resourcesTestClosed(finished) {
			t.Fatal("Stop returned before worker exited")
		}
		if runCtx.Err() != context.Canceled {
			t.Fatalf("worker context error after Stop = %v, want context.Canceled", runCtx.Err())
		}
		if base.Err() != nil {
			t.Fatalf("Stop canceled lifecycle base context: %v", base.Err())
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() after Stop = %d, want 0", got)
		}
		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("second Stop = %v, want nil", err)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close after Stop: %v", err)
		}
	})
}

func TestResourcesDetachesFromOperationContextCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type ctxKey struct{}
		parent, cancelParent := context.WithCancel(
			context.WithValue(context.Background(), ctxKey{}, "op-value"),
		)
		defer cancelParent()
		r := NewResources(&Context{Ctx: parent})
		runCtxCh := make(chan context.Context, 1)
		exited := make(chan struct{})
		r.Go(func(ctx context.Context) {
			runCtxCh <- ctx
			<-ctx.Done()
			close(exited)
		})
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		runCtx := <-runCtxCh

		// Host 在 Setup/Activate 返回后会取消操作 context；该取消不得终止 worker。
		cancelParent()
		synctest.Wait()
		if runCtx.Err() != nil {
			t.Fatalf("worker context canceled by operation context: %v", runCtx.Err())
		}
		if got := runCtx.Value(ctxKey{}); got != "op-value" {
			t.Fatalf("worker context value = %v, want op-value", got)
		}
		if resourcesTestClosed(exited) {
			t.Fatal("worker exited when operation context was canceled")
		}
		if got := r.Running(); got != 1 {
			t.Fatalf("Running() after operation context cancel = %d, want 1", got)
		}

		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if !resourcesTestClosed(exited) {
			t.Fatal("Stop did not cancel worker after operation context cancel")
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestResourcesStartIdempotentAndRelaunchesRegistrations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		entered := make(chan string, 8)
		var launches, finishes atomic.Int32
		worker := func(tag string) func(context.Context) {
			return func(ctx context.Context) {
				launches.Add(1)
				entered <- tag
				<-ctx.Done()
				finishes.Add(1)
			}
		}

		r.Go(worker("a"))
		select {
		case tag := <-entered:
			t.Fatalf("worker %q ran before Start", tag)
		default:
		}
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if tag := <-entered; tag != "a" {
			t.Fatalf("first worker tag = %q, want a", tag)
		}
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("idempotent Start: %v", err)
		}
		select {
		case tag := <-entered:
			t.Fatalf("idempotent Start launched duplicate worker %q", tag)
		default:
		}
		if got := launches.Load(); got != 1 {
			t.Fatalf("launches after idempotent Start = %d, want 1", got)
		}
		if got := r.Running(); got != 1 {
			t.Fatalf("Running() = %d, want 1", got)
		}

		// 运行期间新增的 worker 立即启动。
		r.Go(worker("b"))
		if tag := <-entered; tag != "b" {
			t.Fatalf("worker added while running = %q, want b", tag)
		}
		if got := launches.Load(); got != 2 {
			t.Fatalf("launches after Go while running = %d, want 2", got)
		}
		if got := r.Running(); got != 2 {
			t.Fatalf("Running() = %d, want 2", got)
		}

		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := finishes.Load(); got != 2 {
			t.Fatalf("finishes after Stop = %d, want 2", got)
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() after Stop = %d, want 0", got)
		}
		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("second Stop: %v", err)
		}
		if got := finishes.Load(); got != 2 {
			t.Fatalf("second Stop re-ran workers: finishes = %d", got)
		}

		// Stop 期间新增的注册只登记，等下一次 Start 启动。
		r.Go(worker("c"))
		select {
		case tag := <-entered:
			t.Fatalf("worker %q ran while stopped", tag)
		default:
		}
		if got := launches.Load(); got != 2 {
			t.Fatalf("launches after Go while stopped = %d, want 2", got)
		}

		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("restart Start: %v", err)
		}
		seen := make(map[string]int, 3)
		for range 3 {
			seen[<-entered]++
		}
		for _, tag := range []string{"a", "b", "c"} {
			if seen[tag] != 1 {
				t.Fatalf("relaunch tags = %v, want each of a/b/c once", seen)
			}
		}
		if got := launches.Load(); got != 5 {
			t.Fatalf("launches after relaunch = %d, want 5", got)
		}
		if got := r.Running(); got != 3 {
			t.Fatalf("Running() after relaunch = %d, want 3", got)
		}
		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("final Stop: %v", err)
		}
		if got := finishes.Load(); got != 5 {
			t.Fatalf("finishes after final Stop = %d, want 5", got)
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() after final Stop = %d, want 0", got)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestResourcesStartWithCanceledContextDoesNotLaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		var launches atomic.Int32
		r.Go(func(ctx context.Context) {
			launches.Add(1)
			<-ctx.Done()
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := r.Start(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Start(canceled) = %v, want context.Canceled", err)
		}
		if got := launches.Load(); got != 0 {
			t.Fatalf("launches with canceled Start ctx = %d, want 0", got)
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() = %d, want 0", got)
		}
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start after canceled attempt: %v", err)
		}
		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := launches.Load(); got != 1 {
			t.Fatalf("launches after valid Start = %d, want 1", got)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestResourcesCloseRunsCleanupsLIFOAndJoinsErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		workerDone := make(chan struct{})
		r.Go(func(ctx context.Context) {
			<-ctx.Done()
			close(workerDone)
		})
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		errFirst := errors.New("first failed")
		errCloser := errors.New("closer failed")
		errLast := errors.New("last failed")
		var order []string
		r.AddCleanup("first", func() error {
			order = append(order, "first")
			return errFirst
		})
		r.AddCloser(resourcesCloserFunc(func() error {
			order = append(order, "closer")
			return errCloser
		}))
		r.AddCancel(func() {
			order = append(order, "cancel")
		})
		r.AddCleanup("last", func() error {
			order = append(order, "last")
			if !resourcesTestClosed(workerDone) {
				return errors.New("cleanup ran before worker stopped")
			}
			return errLast
		})

		err := r.Close(context.Background())
		if !errors.Is(err, errLast) || !errors.Is(err, errCloser) || !errors.Is(err, errFirst) {
			t.Fatalf("Close error = %v, want joined errLast/errCloser/errFirst", err)
		}
		wantOrder := []string{"last", "cancel", "closer", "first"}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("cleanup order = %v, want LIFO %v", order, wantOrder)
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() after Close = %d, want 0", got)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("second Close = %v, want nil", err)
		}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("second Close re-ran cleanups: %v", order)
		}
	})
}

func TestResourcesCleanupPanicContinuesRemainingCleanups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		var order []string
		r.AddCleanup("first", func() error {
			order = append(order, "first")
			return nil
		})
		r.AddCleanup("boom", func() error {
			order = append(order, "boom")
			panic("cleanup boom")
		})
		r.AddCleanup("last", func() error {
			order = append(order, "last")
			return nil
		})
		err := r.Close(context.Background())
		if err == nil || !strings.Contains(err.Error(), "cleanup boom") {
			t.Fatalf("Close error = %v, want cleanup boom", err)
		}
		wantOrder := []string{"last", "boom", "first"}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("cleanup order = %v, want %v", order, wantOrder)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("second Close = %v, want nil", err)
		}
	})
}

func TestResourcesWorkerPanicRecoveredAndReportedByStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		panicErr := errors.New("worker boom")
		r.Go(func(context.Context) {
			panic(panicErr)
		})
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		err := r.Stop(context.Background())
		if !errors.Is(err, panicErr) {
			t.Fatalf("Stop error = %v, want wrapped worker panic", err)
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() after panic stop = %d, want 0", got)
		}
		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("second Stop = %v, want nil", err)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestResourcesClosedRejectsFurtherWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		var beforeRan atomic.Bool
		r.AddCleanup("before", func() error {
			beforeRan.Store(true)
			return nil
		})
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !beforeRan.Load() {
			t.Fatal("Cleanup registered before Close did not run")
		}

		var afterRan atomic.Bool
		r.Go(func(context.Context) { afterRan.Store(true) })
		r.AddCloser(resourcesCloserFunc(func() error {
			afterRan.Store(true)
			return nil
		}))
		r.AddCleanup("after", func() error {
			afterRan.Store(true)
			return nil
		})
		r.AddCancel(func() { afterRan.Store(true) })
		if err := r.Start(context.Background()); !errors.Is(err, ErrResourcesClosed) {
			t.Fatalf("Start after Close = %v, want ErrResourcesClosed", err)
		}
		if err := r.Start(nil); !errors.Is(err, ErrResourcesClosed) { //nolint:staticcheck // nil context is explicitly supported by Resources
			t.Fatalf("Start(nil) after Close = %v, want ErrResourcesClosed", err)
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() after rejected work = %d, want 0", got)
		}
		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("Stop after Close = %v, want nil", err)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close after Close = %v, want nil", err)
		}
		if afterRan.Load() {
			t.Fatal("post-Close registration was accepted or executed")
		}
	})
}

func TestResourcesStopHonorsDeadlineWithoutWaiterGoroutineLeak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseWorker()
		started := make(chan struct{})
		done := make(chan struct{})
		r.Go(func(context.Context) {
			close(started)
			<-release
			close(done)
		})
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-started

		deadlineCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err := r.Stop(deadlineCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop(deadline) = %v, want context.DeadlineExceeded", err)
		}
		if got := r.Running(); got != 1 {
			t.Fatalf("Running() after timed-out Stop = %d, want 1", got)
		}
		if err := r.Start(context.Background()); !errors.Is(err, ErrResourcesActive) {
			t.Fatalf("Start while prior worker stuck = %v, want ErrResourcesActive", err)
		}

		synctest.Wait()
		if got, stacks := resourcesTestStackCount("plugin.(*Resources)."); got != 1 {
			t.Fatalf("Resources goroutines after Stop deadline = %d, want 1 (stuck worker, no waiter goroutine)\n%s", got, stacks)
		}

		releaseWorker()
		<-done
		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("Stop after worker exit = %v", err)
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() after drained Stop = %d, want 0", got)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestResourcesStopHonorsCanceledContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseWorker()
		started := make(chan struct{})
		done := make(chan struct{})
		r.Go(func(context.Context) {
			close(started)
			<-release
			close(done)
		})
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-started
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := r.Stop(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Stop(canceled) = %v, want context.Canceled", err)
		}
		if got := r.Running(); got != 1 {
			t.Fatalf("Running() after canceled Stop = %d, want 1", got)
		}
		releaseWorker()
		<-done
		if err := r.Stop(context.Background()); err != nil {
			t.Fatalf("Stop after worker exit = %v", err)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestResourcesConcurrentGoStartStopClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResources(nil)
		var live atomic.Int32
		startWorker := func() {
			r.Go(func(ctx context.Context) {
				live.Add(1)
				defer live.Add(-1)
				<-ctx.Done()
			})
		}

		var wg sync.WaitGroup
		errCh := make(chan error, 1024)
		const goroutines = 4
		const iterations = 25
		for id := range goroutines {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := range iterations {
					switch (id + i) % 4 {
					case 0:
						startWorker()
					case 1:
						err := r.Start(context.Background())
						if err != nil && !errors.Is(err, ErrResourcesClosed) && !errors.Is(err, ErrResourcesActive) {
							errCh <- fmt.Errorf("Start: %w", err)
						}
					case 2:
						if err := r.Stop(context.Background()); err != nil {
							errCh <- fmt.Errorf("Stop: %w", err)
						}
					case 3:
						if err := r.Close(context.Background()); err != nil {
							errCh <- fmt.Errorf("Close: %w", err)
						}
					}
				}
			}(id)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Error(err)
		}

		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("final Close: %v", err)
		}
		if got := r.Running(); got != 0 {
			t.Fatalf("Running() after final Close = %d, want 0", got)
		}
		if got := live.Load(); got != 0 {
			t.Fatalf("live workers after final Close = %d, want 0", got)
		}
		if err := r.Start(context.Background()); !errors.Is(err, ErrResourcesClosed) {
			t.Fatalf("Start after final Close = %v, want ErrResourcesClosed", err)
		}
		if err := r.Close(context.Background()); err != nil {
			t.Fatalf("Close after final Close = %v, want nil", err)
		}
	})
}

type resourcesTestPlugin struct {
	res       *Resources
	started   chan struct{}
	exited    chan struct{}
	startOnce sync.Once
	exitOnce  sync.Once
	cleaned   atomic.Bool
}

func newResourcesTestPlugin(pctx *Context) *resourcesTestPlugin {
	st := &resourcesTestPlugin{
		started: make(chan struct{}),
		exited:  make(chan struct{}),
	}
	st.res = NewResources(pctx)
	st.res.Go(func(ctx context.Context) {
		st.startOnce.Do(func() { close(st.started) })
		<-ctx.Done()
		st.exitOnce.Do(func() { close(st.exited) })
	})
	st.res.AddCleanup("plugin", func() error {
		st.cleaned.Store(true)
		return nil
	})
	return st
}

func (st *resourcesTestPlugin) start(ctx context.Context) error {
	if err := st.res.Start(ctx); err != nil {
		return err
	}
	select {
	case <-st.started:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (st *resourcesTestPlugin) stop(ctx context.Context) error {
	if err := st.res.Stop(ctx); err != nil {
		return err
	}
	if !resourcesTestClosed(st.exited) {
		return errors.New("worker still running after Stop returned")
	}
	return nil
}

type resourcesHostFixture struct {
	mu        sync.Mutex
	instances []*resourcesTestPlugin
}

func (f *resourcesHostFixture) add(st *resourcesTestPlugin) {
	f.mu.Lock()
	f.instances = append(f.instances, st)
	f.mu.Unlock()
}

func (f *resourcesHostFixture) snapshot() []*resourcesTestPlugin {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*resourcesTestPlugin(nil), f.instances...)
}

func newResourcesHostDescriptor(fixture *resourcesHostFixture, name string, failingReload bool) Factory {
	return func() *Descriptor {
		var current *resourcesTestPlugin
		d := &Descriptor{
			Manifest: testManifest(name, ScopeAccount),
			Setup: func(pctx *Context) (any, error) {
				current = newResourcesTestPlugin(pctx)
				fixture.add(current)
				return current, nil
			},
			Activate: func(pctx *Context) error {
				ctx := pctx.Ctx
				if ctx == nil {
					ctx = context.Background()
				}
				return current.start(ctx)
			},
			Deactivate: func(pctx *Context) error {
				ctx := pctx.Ctx
				if ctx == nil {
					ctx = context.Background()
				}
				return current.stop(ctx)
			},
			Teardown: func(pctx *Context) error {
				ctx := pctx.Ctx
				if ctx == nil {
					ctx = context.Background()
				}
				if err := current.res.Close(ctx); err != nil {
					return err
				}
				if !resourcesTestClosed(current.exited) {
					return errors.New("worker still running after Teardown Close returned")
				}
				return nil
			},
		}
		if failingReload {
			d.Reload = func(prev any, _ *Context) (any, error) {
				if prev != current {
					return nil, fmt.Errorf("unexpected reload prev %T", prev)
				}
				return nil, errors.New("reload boom")
			}
		}
		return d
	}
}

func TestResourcesHostLifecycleMappingAndDisable(t *testing.T) {
	leaktest.Check(t)
	ctx := context.Background()
	fixture := &resourcesHostFixture{}
	reg := NewRegistry()
	if err := reg.Register(newResourcesHostDescriptor(fixture, "resplug", false)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	instances := fixture.snapshot()
	if len(instances) != 1 {
		t.Fatalf("instances after Prepare = %d, want 1", len(instances))
	}
	first := instances[0]
	if resourcesTestClosed(first.started) || first.res.Running() != 0 {
		t.Fatal("worker ran during Setup/standby before Activate Start")
	}
	if first.cleaned.Load() {
		t.Fatal("cleanup ran before Teardown")
	}

	if err := h.Activate(ctx); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	waitChannel(t, "worker start after Activate", first.started)
	if got := first.res.Running(); got != 1 {
		t.Fatalf("Running() after Activate = %d, want 1", got)
	}

	if err := h.DisablePlugin(ctx, "resplug"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if !resourcesTestClosed(first.exited) {
		t.Fatal("worker still running after DisablePlugin returned")
	}
	if !first.cleaned.Load() {
		t.Fatal("cleanup not called on DisablePlugin")
	}
	if got := first.res.Running(); got != 0 {
		t.Fatalf("Running() after DisablePlugin = %d, want 0", got)
	}

	if err := h.EnablePlugin(ctx, "resplug"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	instances = fixture.snapshot()
	if len(instances) != 2 {
		t.Fatalf("instances after EnablePlugin = %d, want 2", len(instances))
	}
	second := instances[1]
	waitChannel(t, "worker start after EnablePlugin", second.started)
	if got := second.res.Running(); got != 1 {
		t.Fatalf("Running() after EnablePlugin = %d, want 1", got)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !resourcesTestClosed(second.exited) || !second.cleaned.Load() || second.res.Running() != 0 {
		t.Fatalf("second instance not fully released by Stop: exited=%v cleaned=%v running=%d",
			resourcesTestClosed(second.exited), second.cleaned.Load(), second.res.Running())
	}
}

func TestResourcesHostFailedInPlaceReloadKeepsOldScopeUsable(t *testing.T) {
	leaktest.Check(t)
	ctx := context.Background()
	fixture := &resourcesHostFixture{}
	reg := NewRegistry()
	if err := reg.Register(newResourcesHostDescriptor(fixture, "resplug", true)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	instances := fixture.snapshot()
	if len(instances) != 1 {
		t.Fatalf("instances after Start = %d, want 1", len(instances))
	}
	first := instances[0]
	waitChannel(t, "initial worker start", first.started)

	if err := h.ReloadPlugin(ctx, "resplug"); err == nil || !strings.Contains(err.Error(), "reload boom") {
		t.Fatalf("ReloadPlugin err = %v, want reload boom", err)
	}
	if len(fixture.snapshot()) != 1 {
		t.Fatalf("failed reload created new instance: count=%d", len(fixture.snapshot()))
	}
	if resourcesTestClosed(first.exited) {
		t.Fatal("old worker stopped on failed in-place reload")
	}
	if first.cleaned.Load() {
		t.Fatal("old scope cleanup ran on failed in-place reload")
	}
	if got := first.res.Running(); got != 1 {
		t.Fatalf("old scope Running() after failed reload = %d, want 1", got)
	}
	if got, ok := h.Get("resplug"); !ok || got != first {
		t.Fatalf("host instance after failed reload = %v/%v, want old instance", got, ok)
	}

	extraStarted := make(chan struct{})
	extraExited := make(chan struct{})
	first.res.Go(func(ctx context.Context) {
		close(extraStarted)
		<-ctx.Done()
		close(extraExited)
	})
	waitChannel(t, "worker added to old scope after failed reload", extraStarted)
	if got := first.res.Running(); got != 2 {
		t.Fatalf("old scope Running() after Go = %d, want 2", got)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !resourcesTestClosed(extraExited) || !resourcesTestClosed(first.exited) {
		t.Fatal("Stop did not stop all workers on old scope")
	}
	if !first.cleaned.Load() || first.res.Running() != 0 {
		t.Fatalf("old scope not closed by Stop: cleaned=%v running=%d", first.cleaned.Load(), first.res.Running())
	}
}

func TestResourcesHostReplacementReloadClosesOldScopes(t *testing.T) {
	leaktest.Check(t)
	ctx := context.Background()
	fixture := &resourcesHostFixture{}
	reg := NewRegistry()
	if err := reg.Register(newResourcesHostDescriptor(fixture, "resplug", false)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope: ScopeAccount, Account: &account, Registry: reg,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	const cycles = 4
	for i := range cycles {
		if err := h.ReloadPlugin(ctx, "resplug"); err != nil {
			t.Fatalf("ReloadPlugin cycle %d: %v", i, err)
		}
	}
	instances := fixture.snapshot()
	if len(instances) != cycles+1 {
		t.Fatalf("instances after %d reloads = %d, want %d", cycles, len(instances), cycles+1)
	}
	for i, st := range instances[:len(instances)-1] {
		if !resourcesTestClosed(st.started) {
			t.Fatalf("instance %d worker never started", i)
		}
		if !resourcesTestClosed(st.exited) {
			t.Fatalf("old instance %d worker still running after replacement reload", i)
		}
		if !st.cleaned.Load() {
			t.Fatalf("old instance %d cleanup not called after replacement reload", i)
		}
		if got := st.res.Running(); got != 0 {
			t.Fatalf("old instance %d Running() = %d, want 0", i, got)
		}
	}
	last := instances[len(instances)-1]
	waitChannel(t, "replacement worker start", last.started)
	if got := last.res.Running(); got != 1 {
		t.Fatalf("latest instance Running() = %d, want 1", got)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	for i, st := range instances {
		if !resourcesTestClosed(st.exited) || !st.cleaned.Load() || st.res.Running() != 0 {
			t.Fatalf("instance %d not released at Stop: exited=%v cleaned=%v running=%d",
				i, resourcesTestClosed(st.exited), st.cleaned.Load(), st.res.Running())
		}
	}
}
