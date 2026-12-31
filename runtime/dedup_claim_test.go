package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// flakyDedup 模拟可恢复/持续的 DedupStore 后端故障。
type flakyDedup struct {
	inner     *state.MemoryDedup
	failing   atomic.Bool
	claims    atomic.Int32
	failFirst int32
	mu        sync.Mutex
	left      int32
	err       error
}

func newFlakyDedup(err error, failFirst int32, failing bool) *flakyDedup {
	d := &flakyDedup{inner: state.NewMemoryDedup(), err: err, failFirst: failFirst, left: failFirst}
	d.failing.Store(failing)
	return d
}

func (d *flakyDedup) nextFailure() bool {
	d.claims.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	shouldFail := d.failing.Load()
	if d.left > 0 {
		d.left--
		shouldFail = true
	}
	return shouldFail
}

func (d *flakyDedup) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if d.nextFailure() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, d.err
	}
	return d.inner.Claim(ctx, key, ttl)
}

func (d *flakyDedup) ClaimStatus(ctx context.Context, key string, ttl time.Duration) (state.ClaimResult, error) {
	if d.nextFailure() {
		if err := ctx.Err(); err != nil {
			return state.ClaimResult{}, err
		}
		return state.ClaimResult{}, d.err
	}
	return d.inner.ClaimStatus(ctx, key, ttl)
}

func (d *flakyDedup) MarkClaimDone(ctx context.Context, key string, ttl time.Duration) error {
	return d.inner.MarkClaimDone(ctx, key, ttl)
}

func (d *flakyDedup) MarkClaimFailed(ctx context.Context, key string, ttl time.Duration) error {
	return d.inner.MarkClaimFailed(ctx, key, ttl)
}

func (d *flakyDedup) Release(ctx context.Context, key string) error {
	return d.inner.Release(ctx, key)
}

// blockingRetryHook 让测试显式控制 claim 重试退避推进，不依赖真实时间。
type blockingRetryHook struct {
	entered chan struct{}
	release chan struct{}
}

func newBlockingRetryHook() *blockingRetryHook {
	return &blockingRetryHook{entered: make(chan struct{}, 16), release: make(chan struct{}, 16)}
}

func (h *blockingRetryHook) wait(ctx context.Context, _ time.Duration) error {
	select {
	case h.entered <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.release:
		return nil
	}
}

func waitTestSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

// TestRuntimeDedupClaimErrorRetriesAndProcessesAfterRecovery 覆盖 #534：Claim
// 后端失败不能消费 dispatch item 或静默丢弃；恢复后同一进程内自动重试并处理，
// handler 只执行一次，spool 最终提交且 pending 归零。
func TestRuntimeDedupClaimErrorRetriesAndProcessesAfterRecovery(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "dedup-retry"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	dedupErr := errors.New("dedup backend down")
	dedup := newFlakyDedup(dedupErr, 1, false)
	hook := newBlockingRetryHook()
	errCh := make(chan error, 2)
	handled := make(chan event.Event, 1)
	var handlerCalls atomic.Int32
	rt, err := newRuntimeWithHooks(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   dedup,
		Epoch:   3,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			handlerCalls.Add(1)
			handled <- e
			return nil
		}),
		OnError: func(err error) {
			select {
			case errCh <- err:
			default:
			}
		},
	}, runtimeHooks{dedupRetryWait: hook.wait})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push failed")
	}
	select {
	case err := <-errCh:
		if !strings.Contains(err.Error(), "dedup claim") || !errors.Is(err, dedupErr) {
			t.Fatalf("OnError = %v, want dedup claim wrapping %v", err, dedupErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dedup claim error was not reported")
	}
	if got := handlerCalls.Load(); got != 0 {
		t.Fatalf("handler calls while claim failing = %d, want 0", got)
	}
	if stats := sp.Stats(); stats.Pending != 1 || stats.Committed != 0 {
		t.Fatalf("spool stats while claim failing = %+v, want pending=1 committed=0", stats)
	}
	waitTestSignal(t, "dedup retry wait", hook.entered)
	hook.release <- struct{}{}
	select {
	case e := <-handled:
		if e.DedupKey != "r1" {
			t.Fatalf("handled = %+v, want r1", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delivery was not reprocessed after dedup backend recovery")
	}
	waitRuntimeCond(t, "spool committed after recovery", func() bool {
		stats := sp.Stats()
		return stats.Committed == 1 && stats.Pending == 0
	})
	if got := handlerCalls.Load(); got != 1 {
		t.Fatalf("handler calls = %d, want exactly 1", got)
	}
	if got := dedup.claims.Load(); got < 2 {
		t.Fatalf("dedup claims = %d, want retry after failure", got)
	}
}

// TestRuntimeDedupClaimFailureDrainReportsErrorAndRecoversOnRetry 覆盖 #534：
// dedup 持续故障时 Drain 不得静默挂起在 spool 等待，而必须在 dispatch 阶段
// 返回显式 DrainIncompleteError；后端恢复后重试 Drain 正常完成并处理一次。
func TestRuntimeDedupClaimFailureDrainReportsErrorAndRecoversOnRetry(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "dedup-drain"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	dedup := newFlakyDedup(errors.New("dedup backend down"), 0, true)
	hook := newBlockingRetryHook()
	errCh := make(chan error, 2)
	handled := make(chan event.Event, 1)
	var handlerCalls atomic.Int32
	rt, err := newRuntimeWithHooks(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   dedup,
		Epoch:   1,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			handlerCalls.Add(1)
			handled <- e
			return nil
		}),
		OnError: func(err error) {
			select {
			case errCh <- err:
			default:
			}
		},
	}, runtimeHooks{dedupRetryWait: hook.wait})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	if !src.Push(transport.Delivery{Receipt: "r-drain", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push failed")
	}
	select {
	case err := <-errCh:
		if !strings.Contains(err.Error(), "dedup claim") {
			t.Fatalf("OnError = %v, want dedup claim", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dedup claim error was not reported")
	}
	waitTestSignal(t, "dedup retry wait", hook.entered)

	drainCtx, cancelDrain := context.WithCancel(context.Background())
	rt.drainStageHook = func(stage string) {
		if stage == DrainStageDispatch {
			cancelDrain()
		}
	}
	res, drainErr := rt.Drain(drainCtx)
	cancelDrain()
	if !errors.Is(drainErr, ErrDrainIncomplete) || !errors.Is(drainErr, context.Canceled) {
		t.Fatalf("Drain error = %v, want ErrDrainIncomplete + context.Canceled", drainErr)
	}
	var incomplete *DrainIncompleteError
	if !errors.As(drainErr, &incomplete) || incomplete.Stage != DrainStageDispatch {
		t.Fatalf("Drain incomplete = %+v, want stage dispatch", drainErr)
	}
	if res.Phase != DrainPhaseDraining || res.SpoolPending != 1 {
		t.Fatalf("Drain result = %+v, want draining with spool pending 1", res)
	}
	if got := handlerCalls.Load(); got != 0 {
		t.Fatalf("handler calls while drain incomplete = %d, want 0", got)
	}
	if stats := sp.Stats(); stats.Pending != 1 || stats.Committed != 0 {
		t.Fatalf("spool stats while drain incomplete = %+v, want pending=1 committed=0", stats)
	}

	// 后端恢复：放行重试并再次 Drain，delivery 必须正常处理且只执行一次。
	dedup.failing.Store(false)
	hook.release <- struct{}{}
	retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer retryCancel()
	retryRes, retryErr := rt.Drain(retryCtx)
	if retryErr != nil {
		t.Fatalf("Drain retry: %v", retryErr)
	}
	if retryRes.Phase != DrainPhaseDrained || retryRes.SpoolPending != 0 {
		t.Fatalf("Drain retry result = %+v, want drained with spool pending 0", retryRes)
	}
	select {
	case e := <-handled:
		if e.DedupKey != "r-drain" {
			t.Fatalf("handled = %+v, want r-drain", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delivery was not processed after drain retry")
	}
	waitRuntimeCond(t, "spool committed after drain retry", func() bool {
		stats := sp.Stats()
		return stats.Committed == 1 && stats.Pending == 0
	})
	if got := handlerCalls.Load(); got != 1 {
		t.Fatalf("handler calls = %d, want exactly 1", got)
	}
}

// TestRuntimeStopDuringDedupClaimKeepsDeliveryReplayable 覆盖 #534：Stop 取消
// lifetime 时中止 claim 重试且不调用 handler、不提交 spool；下一次启动重放
// 可以正常处理该 delivery（无静默消费）。
func TestRuntimeStopDuringDedupClaimKeepsDeliveryReplayable(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "dedup-stop"}
	sp := spool.NewMemory()
	if _, err := sp.Append(ctx, transport.Delivery{
		Receipt: "r-replay",
		Raw:     transport.RawEvent{Payload: []byte("chat-1")},
	}); err != nil {
		t.Fatalf("seed Append: %v", err)
	}
	src := mock.NewSource(account)
	dedup := newFlakyDedup(errors.New("dedup backend down"), 0, true)
	hook := newBlockingRetryHook()
	errCh := make(chan error, 2)
	var handlerCalls atomic.Int32
	rt, err := newRuntimeWithHooks(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   dedup,
		Epoch:   1,
		Handler: HandlerFunc(func(context.Context, event.Event) error {
			handlerCalls.Add(1)
			return nil
		}),
		OnError: func(err error) {
			select {
			case errCh <- err:
			default:
			}
		},
	}, runtimeHooks{dedupRetryWait: hook.wait})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case err := <-errCh:
		if !strings.Contains(err.Error(), "dedup claim") {
			t.Fatalf("OnError = %v, want dedup claim", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dedup claim error was not reported")
	}
	waitTestSignal(t, "dedup retry wait before Stop", hook.entered)
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := handlerCalls.Load(); got != 0 {
		t.Fatalf("handler calls after Stop during claim retry = %d, want 0", got)
	}
	if stats := sp.Stats(); stats.Pending != 1 || stats.Committed != 0 {
		t.Fatalf("spool stats after Stop = %+v, want pending=1 committed=0", stats)
	}

	// 重启恢复：新 runtime 用健康 dedup 重放同一 spool。
	recovered := make(chan event.Event, 1)
	rt2, err := New(Config{
		Account: account,
		Sources: []transport.Source{mock.NewSource(account)},
		Codec:   testCodec{},
		Spool:   sp,
		Dedup:   state.NewMemoryDedup(),
		Epoch:   2,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			recovered <- e
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New recovered: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		t.Fatalf("Start recovered: %v", err)
	}
	t.Cleanup(func() { _ = rt2.Stop(context.Background()) })
	select {
	case e := <-recovered:
		if e.DedupKey != "r-replay" {
			t.Fatalf("recovered event = %+v, want r-replay", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stranded delivery was not replayed after restart")
	}
	waitRuntimeCond(t, "spool committed after restart", func() bool {
		stats := sp.Stats()
		return stats.Committed == 1 && stats.Pending == 0
	})
}

// TestRuntimeDedupClaimRecoveryWithFileOutboxAndDrain 是集成测试（#534）：
// 真实 file outbox + 瞬时 dedup 后端故障；恢复后 handler 发出效果、spool 提交，
// Drain 等待 spool/outbox 完成。
func TestRuntimeDedupClaimRecoveryWithFileOutboxAndDrain(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "dedup-fileoutbox"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	sent := make(chan string, 2)
	outbox, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:     t.TempDir(),
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e.DedupKey
			return nil
		},
	})
	if err != nil {
		t.Fatalf("fileoutbox Open: %v", err)
	}
	dedup := newFlakyDedup(errors.New("dedup backend down"), 1, false)
	hook := newBlockingRetryHook()
	errCh := make(chan error, 2)
	var rt *Runtime
	rt, err = newRuntimeWithHooks(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
		Spool:       sp,
		Outbox:      outbox,
		CloseOutbox: true,
		Dedup:       dedup,
		Epoch:       1,
		Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
			return rt.Emit(ctx, effect.Effect{
				ID:       "eff-" + e.DedupKey,
				DedupKey: "eff-" + e.DedupKey,
				ShardKey: "s",
				Chat:     e.Chat,
				Action:   effect.ActionSend,
			})
		}),
		OnError: func(err error) {
			select {
			case errCh <- err:
			default:
			}
		},
	}, runtimeHooks{dedupRetryWait: hook.wait})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	if !src.Push(transport.Delivery{Receipt: "r-file", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push failed")
	}
	select {
	case err := <-errCh:
		if !strings.Contains(err.Error(), "dedup claim") {
			t.Fatalf("OnError = %v, want dedup claim", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dedup claim error was not reported")
	}
	waitTestSignal(t, "dedup retry wait", hook.entered)
	hook.release <- struct{}{}
	select {
	case key := <-sent:
		if key != "eff-r-file" {
			t.Fatalf("sent effect = %q, want eff-r-file", key)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("effect was not sent after dedup recovery")
	}
	waitRuntimeCond(t, "spool committed", func() bool {
		stats := sp.Stats()
		return stats.Committed == 1 && stats.Pending == 0
	})
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer drainCancel()
	res, err := rt.Drain(drainCtx)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if res.Phase != DrainPhaseDrained || res.SpoolPending != 0 || res.OutboxPending != 0 {
		t.Fatalf("Drain result = %+v, want drained with no pending work", res)
	}
}
