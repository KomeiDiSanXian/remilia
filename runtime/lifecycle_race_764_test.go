package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// #764：阻塞 Prepare/Activate 的可控 lifecycle。
type blockingLifecycle764 struct {
	fakeLifecycle
	prepareEntered chan struct{}
	prepareRelease chan struct{}
	prepareOnce    sync.Once
	activateHook   func()
	stopHook       func()
}

func (l *blockingLifecycle764) Prepare(ctx context.Context) error {
	l.prepares.Add(1)
	if l.prepareEntered != nil {
		l.prepareOnce.Do(func() { close(l.prepareEntered) })
		select {
		case <-l.prepareRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (l *blockingLifecycle764) Activate(ctx context.Context) error {
	if l.activateHook != nil {
		l.activateHook()
	}
	l.activates.Add(1)
	return ctx.Err()
}

func (l *blockingLifecycle764) Stop(ctx context.Context) error {
	if l.stopHook != nil {
		l.stopHook()
	}
	l.stops.Add(1)
	return nil
}

type prepareFailOnceLifecycle764 struct {
	fakeLifecycle
	prepares atomic.Int32
}

func (l *prepareFailOnceLifecycle764) Prepare(ctx context.Context) error {
	if l.prepares.Add(1) == 1 {
		return errors.New("prepare boom")
	}
	return nil
}
func (l *prepareFailOnceLifecycle764) Stop(context.Context) error {
	l.stops.Add(1)
	return nil
}

type closeCountingSource764 struct {
	*blockingConnectSource
	closes atomic.Int32
}

func (s *closeCountingSource764) Close(ctx context.Context) error {
	s.closes.Add(1)
	return s.blockingConnectSource.Close(ctx)
}

type replayGateSpool764 struct {
	*spool.Memory
	entered chan struct{}
	replay  chan transport.Delivery
	once    sync.Once
	calls   atomic.Int32
}

func (s *replayGateSpool764) Replay(context.Context) (<-chan transport.Delivery, error) {
	s.calls.Add(1)
	s.once.Do(func() { close(s.entered) })
	return s.replay, nil
}

type activateGateLifecycle764 struct {
	fakeLifecycle
	entered chan struct{}
	release chan struct{}
}

func (l *activateGateLifecycle764) Activate(context.Context) error {
	close(l.entered)
	<-l.release
	l.activates.Add(1)
	return nil
}

type reloadBlockingLifecycle764 struct {
	fakeLifecycle
	reloadEntered chan struct{}
	reloadRelease chan struct{}
}

func (l *reloadBlockingLifecycle764) ReloadPluginConfig(context.Context, string, map[string]any) error {
	close(l.reloadEntered)
	<-l.reloadRelease
	return nil
}

func newLifecycleRuntime764(t *testing.T, lc Lifecycle, sources []transport.Source, sp spool.Spool) *Runtime {
	t.Helper()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "lifecycle-764"}
	if sp == nil {
		sp = spool.NewMemory()
	}
	rt, err := New(Config{
		Account:     account,
		Sources:     sources,
		Codec:       drainCodec{},
		Spool:       sp,
		Lifecycle:   lc,
		Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
		CloseOutbox: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return rt
}

// 回归 #764：并发 Prepare 是 singleflight，等待期间 Prepared() 为 false，
// 不会提前放行并发的 Start/Activate。
func TestRuntimePrepareSingleflight764(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		lc := &blockingLifecycle764{
			prepareEntered: make(chan struct{}),
			prepareRelease: make(chan struct{}),
		}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(lc.prepareRelease) }) }
		defer release()
		rt := newLifecycleRuntime764(t, lc, nil, nil)

		first := make(chan error, 1)
		go func() { first <- rt.Prepare(ctx) }()
		<-lc.prepareEntered
		if rt.Prepared() {
			t.Fatal("Prepared() = true before Lifecycle.Prepare completed")
		}
		second := make(chan error, 1)
		go func() { second <- rt.Prepare(ctx) }()
		synctest.Wait()
		select {
		case err := <-second:
			t.Fatalf("second Prepare returned before first completed: %v", err)
		default:
		}
		if got := lc.prepares.Load(); got != 1 {
			t.Fatalf("Lifecycle.Prepare calls = %d, want 1", got)
		}
		release()
		for name, ch := range map[string]chan error{"first": first, "second": second} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("%s Prepare = %v, want nil", name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s Prepare did not return", name)
			}
		}
		if !rt.Prepared() {
			t.Fatal("Prepared() = false after Prepare completed")
		}
		if got := lc.prepares.Load(); got != 1 {
			t.Fatalf("Lifecycle.Prepare calls = %d, want 1", got)
		}
	})
}

// 回归 #764：Prepare 失败后不留下 prepared 状态，后续可重试。
func TestRuntimePrepareFailureAllowsRetry764(t *testing.T) {
	ctx := context.Background()
	lc := &prepareFailOnceLifecycle764{}
	rt := newLifecycleRuntime764(t, lc, nil, nil)
	if err := rt.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "prepare boom") {
		t.Fatalf("first Prepare = %v, want prepare boom", err)
	}
	if rt.Prepared() {
		t.Fatal("Prepared() = true after Prepare failure")
	}
	if err := rt.Prepare(ctx); err != nil {
		t.Fatalf("retry Prepare = %v, want nil", err)
	}
	if !rt.Prepared() {
		t.Fatal("Prepared() = false after retry success")
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := lc.stops.Load(); got != 2 {
		t.Fatalf("Lifecycle.Stop calls = %d, want 2 (failed prepare cleanup + stop)", got)
	}
}

// 回归 #764：Start 阻塞在 Connect 时 Stop 必须等待并中止启动；不会在 Stop
// 后继续 Activate/replay（旧实现会向已关闭 dispatch 发送并 panic）。
func TestRuntimeStopDuringBlockedStartAbortsBeforeActivate764(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "stop-start-764"}
		base := newBlockingConnectSource(account, true)
		src := &closeCountingSource764{blockingConnectSource: base}
		lc := &blockingLifecycle764{}
		sp := spool.NewMemory()
		if _, err := sp.Append(ctx, transport.Delivery{Receipt: "pending-1", Raw: transport.RawEvent{Payload: []byte("chat")}}); err != nil {
			t.Fatalf("append pending: %v", err)
		}
		rt := newLifecycleRuntime764(t, lc, []transport.Source{src}, sp)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(base.release) }) }
		defer release()

		startDone := make(chan error, 1)
		go func() { startDone <- rt.Start(ctx) }()
		<-base.entered

		stopDone := make(chan error, 1)
		go func() { stopDone <- rt.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-stopDone:
			t.Fatalf("Stop returned before blocked Start finished cleanup: %v", err)
		default:
		}
		if got := lc.activates.Load(); got != 0 {
			t.Fatalf("Lifecycle.Activate calls while Connect blocked = %d, want 0", got)
		}
		release()
		select {
		case err := <-startDone:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("Start error = %v, want ErrClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return after Stop")
		}
		select {
		case err := <-stopDone:
			if err != nil {
				t.Fatalf("Stop = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not return after Start cleanup")
		}
		if rt.Ready() {
			t.Fatal("Ready() = true after Stop during Start")
		}
		if got := lc.activates.Load(); got != 0 {
			t.Fatalf("Lifecycle.Activate calls = %d, want 0", got)
		}
		if got := lc.prepares.Load(); got != 1 {
			t.Fatalf("Lifecycle.Prepare calls = %d, want 1", got)
		}
		if got := lc.stops.Load(); got != 1 {
			t.Fatalf("Lifecycle.Stop calls = %d, want 1", got)
		}
		if got := src.closes.Load(); got != 1 {
			t.Fatalf("Source.Close calls = %d, want 1", got)
		}
		if got := sp.Stats(); got.Pending != 1 || got.Committed != 0 {
			t.Fatalf("spool stats = %+v, want pending=1 committed=0 (replay never ran)", got)
		}
		if err := rt.Start(ctx); err == nil || !strings.Contains(err.Error(), "already stopped") {
			t.Fatalf("Start after stopped runtime = %v, want already stopped", err)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("repeat Stop = %v, want nil", err)
		}
	})
}

// 回归 #764：Stop 在 replay 阶段中止启动，Start 返回 ErrClosed 且不向已关闭
// dispatch 发送；pending 记录保留给后续 owner/重放。
func TestRuntimeStopDuringReplayReturnsCleanly764(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "replay-stop-764"}
		src := &closeCountingSource764{blockingConnectSource: newBlockingConnectSource(account, false)}
		close(src.blockingConnectSource.release)
		lc := &blockingLifecycle764{}
		mem := spool.NewMemory()
		if _, err := mem.Append(ctx, transport.Delivery{Receipt: "pending-r", Raw: transport.RawEvent{Payload: []byte("chat")}}); err != nil {
			t.Fatalf("append pending: %v", err)
		}
		sp := &replayGateSpool764{Memory: mem, entered: make(chan struct{}), replay: make(chan transport.Delivery)}
		var closeOnce sync.Once
		closeReplay := func() { closeOnce.Do(func() { close(sp.replay) }) }
		defer closeReplay()
		rt := newLifecycleRuntime764(t, lc, []transport.Source{src}, sp)

		startDone := make(chan error, 1)
		go func() { startDone <- rt.Start(ctx) }()
		<-sp.entered

		stopDone := make(chan error, 1)
		go func() { stopDone <- rt.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-startDone:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("Start error = %v, want ErrClosed", err)
			}
		default:
			t.Fatal("Start still blocked in replay after Stop")
		}
		select {
		case err := <-stopDone:
			if err != nil {
				t.Fatalf("Stop = %v, want nil", err)
			}
		default:
			t.Fatal("Stop did not complete after replay cancellation")
		}
		if got := sp.calls.Load(); got != 1 {
			t.Fatalf("Replay calls = %d, want 1", got)
		}
		if got := mem.Stats(); got.Pending != 1 || got.Committed != 0 {
			t.Fatalf("spool stats = %+v, want pending=1 committed=0", got)
		}
		if got := lc.activates.Load(); got != 1 {
			t.Fatalf("Lifecycle.Activate calls = %d, want 1 before replay", got)
		}
		if got := lc.stops.Load(); got != 1 {
			t.Fatalf("Lifecycle.Stop calls = %d, want 1", got)
		}
	})
}

// 回归 #764：Prepare 尚在进行时第二个 Start 必须失败，不能绕过 prepared
// 保护并行 Activate/启动。
func TestRuntimeConcurrentStartOnlyOneRuns764(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		lc := &blockingLifecycle764{
			prepareEntered: make(chan struct{}),
			prepareRelease: make(chan struct{}),
		}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(lc.prepareRelease) }) }
		defer release()
		rt := newLifecycleRuntime764(t, lc, nil, nil)

		first := make(chan error, 1)
		go func() { first <- rt.Start(ctx) }()
		<-lc.prepareEntered
		second := make(chan error, 1)
		go func() { second <- rt.Start(ctx) }()
		synctest.Wait()
		select {
		case err := <-second:
			if err == nil || !strings.Contains(err.Error(), "already started") {
				t.Fatalf("second Start = %v, want already started", err)
			}
		default:
			t.Fatal("second Start blocked while first Prepare in progress")
		}
		if got := lc.activates.Load(); got != 0 {
			t.Fatalf("Lifecycle.Activate calls while Prepare blocked = %d, want 0", got)
		}
		release()
		select {
		case err := <-first:
			if err != nil {
				t.Fatalf("first Start = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("first Start did not return")
		}
		if got := lc.prepares.Load(); got != 1 {
			t.Fatalf("Lifecycle.Prepare calls = %d, want 1", got)
		}
		if got := lc.activates.Load(); got != 1 {
			t.Fatalf("Lifecycle.Activate calls = %d, want 1", got)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// 回归 #764：Start 阻塞在 Lifecycle.Activate 时 Stop 等待并清理，Activate
// 返回后不会继续 replay/start source，Lifecycle.Stop 恰好一次。
func TestRuntimeStopDuringActivateAbortsStart764(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		lc := &activateGateLifecycle764{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(lc.release) }) }
		defer release()
		rt := newLifecycleRuntime764(t, lc, nil, nil)

		startDone := make(chan error, 1)
		go func() { startDone <- rt.Start(ctx) }()
		<-lc.entered
		stopDone := make(chan error, 1)
		go func() { stopDone <- rt.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-stopDone:
			t.Fatalf("Stop returned while Activate in flight: %v", err)
		default:
		}
		release()
		select {
		case err := <-startDone:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("Start = %v, want ErrClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not abort after Activate returned")
		}
		select {
		case err := <-stopDone:
			if err != nil {
				t.Fatalf("Stop = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not return")
		}
		if rt.Ready() {
			t.Fatal("Ready() = true after stopped during Activate")
		}
		if got := lc.activates.Load(); got != 1 {
			t.Fatalf("Lifecycle.Activate calls = %d, want 1", got)
		}
		if got := lc.stops.Load(); got != 1 {
			t.Fatalf("Lifecycle.Stop calls = %d, want 1", got)
		}
	})
}

// 回归 #764：Reload 与 Stop 串行化；Stop 等待在途 reload 完成后才停止 lifecycle。
func TestRuntimeReloadSerializedWithStop764(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		lc := &reloadBlockingLifecycle764{
			reloadEntered: make(chan struct{}),
			reloadRelease: make(chan struct{}),
		}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(lc.reloadRelease) }) }
		defer release()
		rt := &Runtime{cfg: Config{Lifecycle: lc}}
		if err := rt.Prepare(ctx); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		reloadDone := make(chan error, 1)
		go func() { reloadDone <- rt.ReloadPluginConfig(ctx, "workflow", map[string]any{"v": 1}) }()
		<-lc.reloadEntered
		stopDone := make(chan error, 1)
		go func() { stopDone <- rt.Stop(ctx) }()
		synctest.Wait()
		select {
		case err := <-stopDone:
			t.Fatalf("Stop returned while ReloadPluginConfig in flight: %v", err)
		default:
		}
		if got := lc.stops.Load(); got != 0 {
			t.Fatalf("Lifecycle.Stop called before reload finished: %d", got)
		}
		release()
		select {
		case err := <-reloadDone:
			if err != nil {
				t.Fatalf("ReloadPluginConfig = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ReloadPluginConfig did not return")
		}
		select {
		case err := <-stopDone:
			if err != nil {
				t.Fatalf("Stop = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not return after reload")
		}
		if got := lc.stops.Load(); got != 1 {
			t.Fatalf("Lifecycle.Stop calls = %d, want 1", got)
		}
		if err := rt.ReloadPluginConfig(ctx, "workflow", nil); !errors.Is(err, ErrNotActive) {
			t.Fatalf("Reload after Stop = %v, want ErrNotActive", err)
		}
	})
}

// 回归 #764：Stop 等待者 ctx 超时不阻止已发出的启动取消；启动清理后 Stop
// 终态一致，后续 Stop 返回 nil。
func TestRuntimeStopTimeoutDuringStartStillAborts764(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "stop-timeout-764"}
		base := newBlockingConnectSource(account, true)
		src := &closeCountingSource764{blockingConnectSource: base}
		lc := &blockingLifecycle764{}
		rt := newLifecycleRuntime764(t, lc, []transport.Source{src}, nil)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(base.release) }) }
		defer release()

		startDone := make(chan error, 1)
		go func() { startDone <- rt.Start(ctx) }()
		<-base.entered

		stopCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		stopErr := make(chan error, 1)
		go func() { stopErr <- rt.Stop(stopCtx) }()
		select {
		case err := <-stopErr:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("timed Stop = %v, want DeadlineExceeded", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed Stop did not return")
		}
		release()
		select {
		case err := <-startDone:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("Start = %v, want ErrClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not abort")
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop after aborted Start = %v, want nil", err)
		}
		if err := rt.Start(ctx); err == nil || !strings.Contains(err.Error(), "already stopped") {
			t.Fatalf("Start after stopped = %v, want already stopped", err)
		}
	})
}
