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

func waitRuntimeCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func drainResult(t *testing.T, done <-chan struct {
	res DrainResult
	err error
}) (DrainResult, error) {
	t.Helper()
	select {
	case got := <-done:
		return got.res, got.err
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not return (deadlock guard)")
		return DrainResult{}, nil
	}
}

func stageSignal(rt *Runtime, want string) <-chan struct{} {
	ch := make(chan struct{})
	var once sync.Once
	rt.drainStageHook = func(stage string) {
		if stage == want {
			once.Do(func() { close(ch) })
		}
	}
	return ch
}

func waitStage(t *testing.T, ch <-chan struct{}, stage string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("Drain did not reach stage %s", stage)
	}
}

// blockingRecvSource 的 Recv 忽略 ctx 取消直到 release，用于在 Drain 的
// Sources 阶段制造确定性的等待与超时。
type blockingRecvSource struct {
	ref         identity.AccountRef
	recvStarted chan struct{}
	cancelSeen  chan struct{}
	release     chan struct{}
	startOnce   sync.Once
	cancelOnce  sync.Once
	closes      atomic.Int32
}

func newBlockingRecvSource(ref identity.AccountRef) *blockingRecvSource {
	return &blockingRecvSource{
		ref:         ref,
		recvStarted: make(chan struct{}),
		cancelSeen:  make(chan struct{}),
		release:     make(chan struct{}),
	}
}

func (s *blockingRecvSource) Identity() identity.AccountRef { return s.ref }
func (s *blockingRecvSource) Connect(context.Context) error { return nil }
func (s *blockingRecvSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	s.startOnce.Do(func() { close(s.recvStarted) })
	<-ctx.Done()
	s.cancelOnce.Do(func() { close(s.cancelSeen) })
	<-s.release
	return nil, ctx.Err()
}
func (s *blockingRecvSource) Ack(context.Context, transport.Receipt) error { return nil }
func (s *blockingRecvSource) Nack(context.Context, transport.Receipt, error) error {
	return nil
}
func (s *blockingRecvSource) Shard() (int, int, bool) { return 0, 1, false }
func (s *blockingRecvSource) Close(context.Context) error {
	s.closes.Add(1)
	return nil
}

// TestRuntimeDrainSourcesStageIncompleteAndRetry 覆盖 Sources 阶段：source 不响应
// 取消时 Drain 必须按 ctx 返回 stage=sources，释放后可重试成功并无泄漏清理。
// #729 迁移到 synctest，用 Wait 取代真实时间等待。
func TestRuntimeDrainSourcesStageIncompleteAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-sources"}
		src := newBlockingRecvSource(account)
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   drainCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var releaseOnce sync.Once
		releaseSource := func() { releaseOnce.Do(func() { close(src.release) }) }
		defer func() {
			releaseSource()
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = rt.Stop(stopCtx)
		}()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		synctest.Wait()
		select {
		case <-src.recvStarted:
		default:
			t.Fatal("source Recv did not start")
		}

		sourcesStage := stageSignal(rt, DrainStageSources)
		drainCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct {
			res DrainResult
			err error
		}, 1)
		go func() {
			res, err := rt.Drain(drainCtx)
			done <- struct {
				res DrainResult
				err error
			}{res, err}
		}()
		waitStage(t, sourcesStage, DrainStageSources)
		synctest.Wait()
		select {
		case <-src.cancelSeen:
		default:
			t.Fatal("source intake was not canceled")
		}
		cancel()
		res, err := drainResult(t, done)
		if !errors.Is(err, ErrDrainIncomplete) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Drain error = %v, want ErrDrainIncomplete + context.Canceled", err)
		}
		var incomplete *DrainIncompleteError
		if !errors.As(err, &incomplete) || incomplete.Stage != DrainStageSources {
			t.Fatalf("incomplete = %+v, want stage %s", incomplete, DrainStageSources)
		}
		if res.Phase != DrainPhaseDraining || rt.DrainPhase() != DrainPhaseDraining {
			t.Fatalf("phase = %s / %s, want draining", res.Phase, rt.DrainPhase())
		}
		if rt.Ready() {
			t.Fatal("runtime still Ready during draining")
		}

		releaseSource()
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer retryCancel()
		retry, err := rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("Drain retry: %v", err)
		}
		if retry.Phase != DrainPhaseDrained {
			t.Fatalf("retry phase = %s, want drained", retry.Phase)
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := rt.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if src.closes.Load() != 1 {
			t.Fatalf("source closes = %d, want 1", src.closes.Load())
		}
	})
}

// blockingDecodeCodec 在 Decode 阶段阻塞，用于命中 Drain 的 Dispatch 阶段。
type blockingDecodeCodec struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingDecodeCodec) Decode(d transport.Delivery) (event.Event, error) {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return event.Event{
		ID:       string(d.Receipt),
		DedupKey: string(d.Receipt),
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: "chat-dispatch"},
	}, nil
}

func (*blockingDecodeCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

// TestRuntimeDrainDispatchStageIncompleteAndRetry 覆盖 Dispatch 阶段：
// dispatch 队列关闭后仍有阻塞事件时，ctx 取消必须报告 stage=dispatch，
// 释放后重试会完成该事件的提交。#729 迁移到 synctest。
func TestRuntimeDrainDispatchStageIncompleteAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-dispatch"}
		src := mock.NewSource(account)
		codec := &blockingDecodeCodec{started: make(chan struct{}), release: make(chan struct{})}
		sp := spool.NewMemory()
		handled := make(chan struct{}, 1)
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   codec,
			Spool:   sp,
			Handler: HandlerFunc(func(context.Context, event.Event) error {
				handled <- struct{}{}
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var releaseOnce sync.Once
		releaseCodec := func() { releaseOnce.Do(func() { close(codec.release) }) }
		defer func() {
			releaseCodec()
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = rt.Stop(stopCtx)
		}()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(transport.Delivery{Receipt: "r-dispatch", Raw: transport.RawEvent{Payload: []byte("x")}}) {
			t.Fatal("Push failed")
		}
		synctest.Wait()
		select {
		case <-codec.started:
		default:
			t.Fatal("Decode did not start")
		}

		dispatchStage := stageSignal(rt, DrainStageDispatch)
		drainCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct {
			res DrainResult
			err error
		}, 1)
		go func() {
			res, err := rt.Drain(drainCtx)
			done <- struct {
				res DrainResult
				err error
			}{res, err}
		}()
		// Drain 进入 Dispatch 阶段（已关闭 dispatch 队列并等待 dispatchWG）。
		waitStage(t, dispatchStage, DrainStageDispatch)
		rt.mu.Lock()
		dispatchClosed := rt.dispatchClosed
		rt.mu.Unlock()
		if !dispatchClosed {
			t.Fatal("Drain reached dispatch wait before closing queue")
		}
		cancel()
		res, err := drainResult(t, done)
		if !errors.Is(err, ErrDrainIncomplete) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Drain error = %v, want ErrDrainIncomplete + context.Canceled", err)
		}
		var incomplete *DrainIncompleteError
		if !errors.As(err, &incomplete) || incomplete.Stage != DrainStageDispatch {
			t.Fatalf("incomplete = %+v, want stage %s", incomplete, DrainStageDispatch)
		}
		if res.Phase != DrainPhaseDraining {
			t.Fatalf("phase = %s, want draining", res.Phase)
		}
		if sp.Stats().Committed != 0 {
			t.Fatalf("spool committed while decode blocked = %+v", sp.Stats())
		}

		releaseCodec()
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer retryCancel()
		retry, err := rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("Drain retry: %v", err)
		}
		if retry.Phase != DrainPhaseDrained {
			t.Fatalf("retry phase = %s, want drained", retry.Phase)
		}
		synctest.Wait()
		select {
		case <-handled:
		default:
			t.Fatal("event was not handled after dispatch unblocked")
		}
		if got := sp.Stats(); got.Committed != 1 || got.Pending != 0 {
			t.Fatalf("spool stats after retry = %+v, want committed=1 pending=0", got)
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := rt.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// pendingHoldSpool 让 Stats().Pending 保持非零并通知 waitSpoolEmpty 已进入。
type pendingHoldSpool struct {
	*spool.Memory
	hold atomic.Bool
}

func (s *pendingHoldSpool) Stats() spool.Stats {
	st := s.Memory.Stats()
	if s.hold.Load() && st.Pending == 0 {
		st.Pending = 1
	}
	return st
}

// TestRuntimeDrainSpoolStageIncompleteAndRetry 覆盖 Spool 阶段：
// spool pending 未归零时 ctx 取消报告 stage=spool 与 pending 快照，清理后重试成功。
// #729 迁移到 synctest。
func TestRuntimeDrainSpoolStageIncompleteAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-spool"}
		src := mock.NewSource(account)
		sp := &pendingHoldSpool{Memory: spool.NewMemory()}
		sp.hold.Store(true)
		handled := make(chan struct{}, 1)
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   drainCodec{},
			Spool:   sp,
			Handler: HandlerFunc(func(context.Context, event.Event) error {
				handled <- struct{}{}
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = rt.Stop(stopCtx)
		}()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(transport.Delivery{Receipt: "r-spool", Raw: transport.RawEvent{Payload: []byte("x")}}) {
			t.Fatal("Push failed")
		}
		synctest.Wait()
		select {
		case <-handled:
		default:
			t.Fatal("handler did not run")
		}

		spoolStage := stageSignal(rt, DrainStageSpool)
		drainCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct {
			res DrainResult
			err error
		}, 1)
		go func() {
			res, err := rt.Drain(drainCtx)
			done <- struct {
				res DrainResult
				err error
			}{res, err}
		}()
		waitStage(t, spoolStage, DrainStageSpool)
		cancel()
		res, err := drainResult(t, done)
		if !errors.Is(err, ErrDrainIncomplete) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Drain error = %v, want ErrDrainIncomplete + context.Canceled", err)
		}
		var incomplete *DrainIncompleteError
		if !errors.As(err, &incomplete) || incomplete.Stage != DrainStageSpool {
			t.Fatalf("incomplete = %+v, want stage %s", incomplete, DrainStageSpool)
		}
		if res.SpoolPending != 1 || incomplete.SpoolPending != 1 {
			t.Fatalf("pending = %d / %d, want 1", res.SpoolPending, incomplete.SpoolPending)
		}
		if res.Phase != DrainPhaseDraining {
			t.Fatalf("phase = %s, want draining", res.Phase)
		}

		sp.hold.Store(false)
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer retryCancel()
		retry, err := rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("Drain retry: %v", err)
		}
		if retry.Phase != DrainPhaseDrained || retry.SpoolPending != 0 {
			t.Fatalf("retry result = %+v, want drained/pending 0", retry)
		}
		if got := sp.Memory.Stats(); got.Committed != 1 || got.Pending != 0 {
			t.Fatalf("spool stats after retry = %+v, want committed=1 pending=0", got)
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := rt.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// TestRuntimeDrainChatsStageIncompleteDeterministic 覆盖 Chats 阶段：不依赖
// 固定 50ms 超时，通过 handler 阻塞屏障与显式 ctx 取消验证 stage=chats。
// #729 迁移到 synctest。
func TestRuntimeDrainChatsStageIncompleteDeterministic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-chats"}
		src := mock.NewSource(account)
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   drainCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error {
				started <- struct{}{}
				<-release
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var releaseOnce sync.Once
		releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
		defer func() {
			releaseHandler()
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = rt.Stop(stopCtx)
		}()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(transport.Delivery{Receipt: "r-chats", Raw: transport.RawEvent{Payload: []byte("x")}}) {
			t.Fatal("Push failed")
		}
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("handler did not start")
		}
		chatsStage := stageSignal(rt, DrainStageChats)
		drainCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct {
			res DrainResult
			err error
		}, 1)
		go func() {
			res, err := rt.Drain(drainCtx)
			done <- struct {
				res DrainResult
				err error
			}{res, err}
		}()
		waitStage(t, chatsStage, DrainStageChats)
		cancel()
		res, err := drainResult(t, done)
		if !errors.Is(err, ErrDrainIncomplete) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Drain error = %v, want ErrDrainIncomplete + context.Canceled", err)
		}
		var incomplete *DrainIncompleteError
		if !errors.As(err, &incomplete) || incomplete.Stage != DrainStageChats {
			t.Fatalf("incomplete = %+v, want stage %s", incomplete, DrainStageChats)
		}
		if res.Phase != DrainPhaseDraining {
			t.Fatalf("phase = %s, want draining", res.Phase)
		}
		releaseHandler()
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer retryCancel()
		retry, err := rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("Drain retry: %v", err)
		}
		if retry.Phase != DrainPhaseDrained {
			t.Fatalf("retry phase = %s, want drained", retry.Phase)
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := rt.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// blockingIdleOutbox 实现 Outbox + IdleWaiter + PendingReporter。
type blockingIdleOutbox struct {
	idleStarted chan struct{}
	release     chan struct{}
	once        sync.Once
	closes      atomic.Int32
}

func (o *blockingIdleOutbox) Enqueue(context.Context, effect.Effect) error { return nil }
func (o *blockingIdleOutbox) Close(context.Context) error {
	o.closes.Add(1)
	return nil
}
func (o *blockingIdleOutbox) Pending() int { return 1 }
func (o *blockingIdleOutbox) WaitIdle(ctx context.Context) error {
	o.once.Do(func() { close(o.idleStarted) })
	select {
	case <-o.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestRuntimeDrainOutboxStageIncompleteAndRetry 覆盖 Outbox 阶段：
// IdleWaiter 未完成时 ctx 取消报告 stage=outbox 与 OutboxPending，释放后重试成功。
// #729 迁移到 synctest。
func TestRuntimeDrainOutboxStageIncompleteAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-outbox"}
		src := mock.NewSource(account)
		box := &blockingIdleOutbox{idleStarted: make(chan struct{}), release: make(chan struct{})}
		rt, err := New(Config{
			Account:     account,
			Sources:     []transport.Source{src},
			Codec:       drainCodec{},
			Spool:       spool.NewMemory(),
			Outbox:      box,
			CloseOutbox: true,
			Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var releaseOnce sync.Once
		releaseOutbox := func() { releaseOnce.Do(func() { close(box.release) }) }
		defer func() {
			releaseOutbox()
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = rt.Stop(stopCtx)
		}()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		outboxStage := stageSignal(rt, DrainStageOutbox)
		drainCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct {
			res DrainResult
			err error
		}, 1)
		go func() {
			res, err := rt.Drain(drainCtx)
			done <- struct {
				res DrainResult
				err error
			}{res, err}
		}()
		waitStage(t, outboxStage, DrainStageOutbox)
		synctest.Wait()
		select {
		case <-box.idleStarted:
		default:
			t.Fatal("Drain did not invoke outbox WaitIdle")
		}
		cancel()
		res, err := drainResult(t, done)
		if !errors.Is(err, ErrDrainIncomplete) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Drain error = %v, want ErrDrainIncomplete + context.Canceled", err)
		}
		var incomplete *DrainIncompleteError
		if !errors.As(err, &incomplete) || incomplete.Stage != DrainStageOutbox {
			t.Fatalf("incomplete = %+v, want stage %s", incomplete, DrainStageOutbox)
		}
		if res.OutboxPending != 1 || incomplete.OutboxPending != 1 {
			t.Fatalf("outbox pending = %d / %d, want 1", res.OutboxPending, incomplete.OutboxPending)
		}
		releaseOutbox()
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer retryCancel()
		retry, err := rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("Drain retry: %v", err)
		}
		if retry.Phase != DrainPhaseDrained {
			t.Fatalf("retry phase = %s, want drained", retry.Phase)
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := rt.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if box.closes.Load() != 1 {
			t.Fatalf("outbox closes = %d, want 1", box.closes.Load())
		}
	})
}

// noIdleOutbox 不实现 IdleWaiter，但通过 PendingReporter 暴露积压。
type noIdleOutbox struct {
	closes  atomic.Int32
	pending int
}

func (o *noIdleOutbox) Enqueue(context.Context, effect.Effect) error { return nil }
func (o *noIdleOutbox) Close(context.Context) error {
	o.closes.Add(1)
	return nil
}
func (o *noIdleOutbox) Pending() int { return o.pending }

// TestRuntimeDrainOutboxWithoutIdleWaiterCompletes 覆盖 outbox 未实现
// IdleWaiter：Drain 视为已排空但不阻塞，并在结果/诊断中保留 PendingReporter 数值。
// #729 迁移到 synctest。
func TestRuntimeDrainOutboxWithoutIdleWaiterCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-no-idle"}
		box := &noIdleOutbox{pending: 3}
		rt, err := New(Config{
			Account:     account,
			Sources:     []transport.Source{mock.NewSource(account)},
			Codec:       drainCodec{},
			Spool:       spool.NewMemory(),
			Outbox:      box,
			CloseOutbox: true,
			Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = rt.Stop(stopCtx)
		}()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		res, err := rt.Drain(ctx)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if res.Phase != DrainPhaseDrained || res.OutboxPending != 3 {
			t.Fatalf("drain result = %+v, want drained with outbox pending 3", res)
		}
		if got := rt.OutboxPending(); got != 3 {
			t.Fatalf("OutboxPending = %d, want 3", got)
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := rt.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if box.closes.Load() != 1 {
			t.Fatalf("outbox closes = %d, want 1", box.closes.Load())
		}
	})
}

// releaseControlLease 记录并控制 Release 结果，用于 Drain 释放失败/过期语义。
type releaseControlLease struct {
	lease.Assigner
	mu       sync.Mutex
	err      error
	released []lease.Lease
}

func (l *releaseControlLease) Release(ctx context.Context, in lease.Lease) error {
	l.mu.Lock()
	l.released = append(l.released, in)
	err := l.err
	l.mu.Unlock()
	if err != nil {
		return err
	}
	return l.Assigner.Release(ctx, in)
}

func (l *releaseControlLease) lastReleased() (lease.Lease, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.released) == 0 {
		return lease.Lease{}, false
	}
	return l.released[len(l.released)-1], true
}

// TestManagerDrainReleaseFailureReportedAndResourcesStopped 覆盖 Drain 释放租约
// 失败：返回错误、记录 error 指标、运行时仍停止并移出 active set（不静默成功）。
// #729 迁移到 synctest。
func TestManagerDrainReleaseFailureReportedAndResourcesStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-release-fail"}
		base := lease.NewMemory()
		t.Cleanup(func() { base.Close() })
		leases := &releaseControlLease{Assigner: base}
		var rtRef *Runtime
		factory := func(ref identity.AccountRef) (*Runtime, error) {
			rt, err := New(Config{
				Account: ref,
				Sources: []transport.Source{mock.NewSource(ref)},
				Codec:   drainCodec{},
				Spool:   spool.NewMemory(),
				Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
			})
			if err == nil {
				rtRef = rt
			}
			return rt, err
		}
		mgr, err := NewAccountManager(ManagerConfig{
			Leases:        leases,
			LeaseTTL:      time.Minute,
			RenewInterval: 100 * time.Millisecond,
			NewRuntime:    factory,
		})
		if err != nil {
			t.Fatalf("NewAccountManager: %v", err)
		}
		defer func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = mgr.Stop(stopCtx)
		}()
		if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		releaseErr := errors.New("release backend unavailable")
		leases.mu.Lock()
		leases.err = releaseErr
		leases.mu.Unlock()

		res, err := mgr.Drain(ctx, account)
		if !errors.Is(err, releaseErr) {
			t.Fatalf("Drain error = %v, want %v", err, releaseErr)
		}
		if res.Phase != DrainPhaseStopped || res.Error == "" {
			t.Fatalf("drain result = %+v, want stopped with error recorded", res)
		}
		if got := len(mgr.Accounts()); got != 0 {
			t.Fatalf("manager still owns %d accounts after Drain", got)
		}
		if rtRef == nil || rtRef.Ready() {
			t.Fatal("runtime still ready after Drain")
		}
		if err := rtRef.Emit(context.Background(), effect.Effect{DedupKey: "x", ShardKey: "s"}); !errors.Is(err, ErrNotActive) {
			t.Fatalf("Emit after drained runtime = %v, want ErrNotActive", err)
		}
		stats, ok := mgr.DrainMetrics().Accounts[account.Key()]
		if !ok || stats.Handover["error"] != 1 {
			t.Fatalf("drain metrics = %+v, want handover error=1", mgr.DrainMetrics())
		}
		// 释放失败的租约仍在底层持有：其他节点不能立即接管。
		other, err := NewAccountManager(ManagerConfig{
			Leases:        base,
			LeaseTTL:      time.Minute,
			RenewInterval: 30 * time.Second,
			NewRuntime:    factory,
		})
		if err != nil {
			t.Fatalf("NewAccountManager other: %v", err)
		}
		if err := other.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start other: %v", err)
		}
		if got := len(other.Accounts()); got != 0 {
			t.Fatalf("other node acquired lease despite failed release: %d", got)
		}
		// 清理：直接释放底层记录到的租约，避免等待 TTL。
		if l, ok := leases.lastReleased(); ok {
			_ = base.Release(context.Background(), l)
		}
		if err := mgr.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// TestManagerDrainReleaseStaleTreatedAsSuccess 覆盖释放返回 ErrStale/ErrNotFound：
// 说明已被接管/过期，handover 已达成，不应报告失败。#729 迁移到 synctest。
func TestManagerDrainReleaseStaleTreatedAsSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "drain-release-stale"}
		base := lease.NewMemory()
		t.Cleanup(func() { base.Close() })
		leases := &releaseControlLease{Assigner: base, err: lease.ErrStale}
		factory := func(ref identity.AccountRef) (*Runtime, error) {
			return New(Config{
				Account: ref,
				Sources: []transport.Source{mock.NewSource(ref)},
				Codec:   drainCodec{},
				Spool:   spool.NewMemory(),
				Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
			})
		}
		mgr, err := NewAccountManager(ManagerConfig{
			Leases:        leases,
			LeaseTTL:      time.Minute,
			RenewInterval: 100 * time.Millisecond,
			NewRuntime:    factory,
		})
		if err != nil {
			t.Fatalf("NewAccountManager: %v", err)
		}
		defer func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = mgr.Stop(stopCtx)
		}()
		if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		res, err := mgr.Drain(ctx, account)
		if err != nil {
			t.Fatalf("Drain with stale release = %v, want nil", err)
		}
		if res.Phase != DrainPhaseStopped || res.Error != "" {
			t.Fatalf("drain result = %+v, want stopped without error", res)
		}
		if stats := mgr.DrainMetrics().Accounts[account.Key()]; stats.Handover["success"] != 1 {
			t.Fatalf("drain metrics = %+v, want success=1", mgr.DrainMetrics())
		}
		if l, ok := leases.lastReleased(); ok {
			_ = base.Release(context.Background(), l)
		}
		if err := mgr.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// TestManagerDrainAllPartialStopsRemainingAccounts 覆盖 DrainAll 在第二个账号
// 被 ctx 中断时返回已处理结果与聚合错误，且不再 drain 剩余账号。
// #729 迁移到 synctest，用 stage 信号与 Wait 取代 waitRuntimeCond 轮询。
func TestManagerDrainAllPartialStopsRemainingAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		accounts := []identity.AccountRef{
			{Tenant: "t", Platform: "p", Account: "a"},
			{Tenant: "t", Platform: "p", Account: "b"},
			{Tenant: "t", Platform: "p", Account: "c"},
		}
		leases := lease.NewMemory()
		t.Cleanup(leases.Close)
		sources := make(map[string]*mock.Source, len(accounts))
		runtimes := make(map[string]*Runtime, len(accounts))
		var mu sync.Mutex
		startedB := make(chan struct{}, 1)
		releaseB := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseB) }) }
		t.Cleanup(release)
		factoryWithHandler := func(ref identity.AccountRef) (*Runtime, error) {
			src := mock.NewSource(ref)
			rt, err := New(Config{
				Account: ref,
				Sources: []transport.Source{src},
				Codec:   drainCodec{},
				Spool:   spool.NewMemory(),
				Handler: HandlerFunc(func(context.Context, event.Event) error {
					if ref.Account == "b" {
						startedB <- struct{}{}
						<-releaseB
					}
					return nil
				}),
			})
			if err != nil {
				return nil, err
			}
			mu.Lock()
			sources[ref.Key()] = src
			runtimes[ref.Key()] = rt
			mu.Unlock()
			return rt, nil
		}
		mgr, err := NewAccountManager(ManagerConfig{
			Leases:        leases,
			LeaseTTL:      time.Minute,
			RenewInterval: 100 * time.Millisecond,
			NewRuntime:    factoryWithHandler,
		})
		if err != nil {
			t.Fatalf("NewAccountManager: %v", err)
		}
		if err := mgr.Start(ctx, accounts); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			release()
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgr.Stop(stopCtx)
		}()
		keyB := accounts[1].Key()
		mu.Lock()
		srcB := sources[keyB]
		rtB := runtimes[keyB]
		mu.Unlock()
		chatsB := stageSignal(rtB, DrainStageChats)
		if !srcB.Push(transport.Delivery{Receipt: "r-b", Raw: transport.RawEvent{Payload: []byte("x")}}) {
			t.Fatal("Push b failed")
		}
		synctest.Wait()
		select {
		case <-startedB:
		default:
			t.Fatal("handler b did not start")
		}

		drainCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type allResult struct {
			results []DrainResult
			err     error
		}
		done := make(chan allResult, 1)
		go func() {
			results, err := mgr.DrainAll(drainCtx)
			done <- allResult{results: results, err: err}
		}()
		// a 先按 key 排序 drain 完成；等待 b 进入 chats 等待（handler 阻塞）再取消。
		waitStage(t, chatsB, DrainStageChats)
		if stats, ok := mgr.DrainMetrics().Accounts[accounts[0].Key()]; !ok || stats.Handover["success"] != 1 {
			t.Fatalf("account a drain metrics = %+v (ok=%t), want success=1", stats, ok)
		}
		cancel()
		select {
		case got := <-done:
			if !errors.Is(got.err, ErrDrainIncomplete) || !errors.Is(got.err, context.Canceled) {
				t.Fatalf("DrainAll error = %v, want partial ErrDrainIncomplete + canceled", got.err)
			}
			if len(got.results) != 2 {
				t.Fatalf("DrainAll results = %d (%+v), want 2 (a + partial b; c skipped)", len(got.results), got.results)
			}
			if got.results[0].Account.Account != "a" || got.results[0].Phase != DrainPhaseStopped {
				t.Fatalf("first result = %+v, want a stopped", got.results[0])
			}
			if got.results[1].Account.Account != "b" || got.results[1].Phase != DrainPhaseDraining {
				t.Fatalf("second result = %+v, want b draining", got.results[1])
			}
		case <-time.After(5 * time.Second):
			t.Fatal("DrainAll did not return after ctx cancel")
		}
		if !mgr.Draining() {
			t.Fatal("manager should still report draining for partial account b")
		}
		owned := mgr.Accounts()
		if len(owned) != 2 {
			t.Fatalf("manager owns %v, want b and c still owned", owned)
		}
		statsB := mgr.DrainMetrics().Accounts[keyB]
		if statsB.Handover["incomplete"] != 1 {
			t.Fatalf("b drain metrics = %+v, want incomplete=1", statsB)
		}
		if _, ok := mgr.DrainMetrics().Accounts[accounts[2].Key()]; ok {
			t.Fatal("account c should not have been drained after ctx cancellation")
		}
		release()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := mgr.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}
