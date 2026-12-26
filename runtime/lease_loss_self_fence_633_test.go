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
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type commitCountingSpool struct {
	*spool.Memory
	commits atomic.Int32
}

func (s *commitCountingSpool) Commit(ctx context.Context, receipt transport.Receipt) error {
	s.commits.Add(1)
	return s.Memory.Commit(ctx, receipt)
}

// TestLeaseLossSelfFenceBlocksInFlightHandlerEmitAndCommit633 回归 #633：
// 旧 owner 的 handler 阻塞在租约丢失/自围栏期间；新 owner epoch=2 接管并提交
// 同一事件后，旧 handler 的 Emit 必须返回 ErrNotActive、不产生效果且不提交
// spool；handler 上下文必须随自围栏立即取消。#729 迁移到 synctest，失败路径
// 通过 sync.Once 释放阻塞门控并清理 manager/outbox。
func TestLeaseLossSelfFenceBlocksInFlightHandlerEmitAndCommit633(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "fence-inflight"}
		baseTime := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
		base := newControllableLease(baseTime)
		sharedSpool := spool.NewMemory()
		sharedDedup := state.NewMemoryDedup()

		handlerStarted := make(chan struct{})
		handlerCanceled := make(chan struct{})
		releaseHandler := make(chan struct{})
		var releaseOnce sync.Once
		releaseHandlerCh := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
		handlerEmitErr := make(chan error, 1)
		handlerDone := make(chan struct{})

		var rtA *Runtime
		spA := &commitCountingSpool{Memory: sharedSpool}
		recA := newfenceEffectRecorder()
		outboxA, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{Workers: 1, Send: recA.send})
		if err != nil {
			t.Fatalf("outbox A: %v", err)
		}
		t.Cleanup(func() { _ = outboxA.Close(context.Background()) })
		srcA := mock.NewSource(account)
		rtA, err = New(Config{
			Account:     account,
			Sources:     []transport.Source{srcA},
			Codec:       testCodec{},
			Spool:       spA,
			Outbox:      outboxA,
			CloseOutbox: true,
			Dedup:       sharedDedup,
			Epoch:       0,
			Handler: HandlerFunc(func(hctx context.Context, e event.Event) error {
				close(handlerStarted)
				<-hctx.Done()
				close(handlerCanceled)
				<-releaseHandler
				err := rtA.Emit(hctx, effect.Effect{
					ID: "eff-a", DedupKey: "eff:a", ShardKey: "s", Chat: e.Chat, Action: effect.ActionSend,
				})
				handlerEmitErr <- err
				close(handlerDone)
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("New A: %v", err)
		}

		tickerA := newManagerManualTicker()
		mgrA, err := newAccountManagerWithHooks(ManagerConfig{
			Leases:         base.node("A"),
			LeaseTTL:       time.Minute,
			RenewInterval:  time.Second,
			SelfFenceGrace: 0,
			NewRuntime:     func(identity.AccountRef) (*Runtime, error) { return rtA, nil },
		}, managerHooks{
			now: func() time.Time {
				base.mu.Lock()
				defer base.mu.Unlock()
				return base.now
			},
			newTicker: func(time.Duration) (<-chan time.Time, func()) { return tickerA.source(time.Second) },
		})
		if err != nil {
			t.Fatalf("newAccountManagerWithHooks A: %v", err)
		}
		t.Cleanup(func() {
			releaseHandlerCh()
			rtA.RevokeOwnership()
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgrA.Stop(stopCtx)
		})
		if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start A: %v", err)
		}
		if !srcA.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat")}}) {
			t.Fatal("Push r1 failed")
		}
		waitTestSignal(t, "A handler start", handlerStarted)

		// 模拟 A 租约过期/丢失：推进时钟并触发 renew tick => self-fence。
		base.advance(2 * time.Minute)
		tickerA.Tick()
		// 根 goroutine 等待所有后台 goroutine 阻塞：self-fence 已取消在途 handler
		// 上下文并使 effectsReady=false，而旧 Stop 正在等待 handler 释放。
		synctest.Wait()
		if rtA.Fence().Owned() || rtA.effectsReady.Load() {
			t.Fatal("A self-fenced condition not met")
		}
		waitTestSignal(t, "A handler context canceled on self-fence", handlerCanceled)

		// B 以 epoch=2 接管并处理/提交同一事件。
		var rtB *Runtime
		spB := &commitCountingSpool{Memory: sharedSpool}
		recB := newfenceEffectRecorder()
		outboxB, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{Workers: 1, Send: recB.send})
		if err != nil {
			t.Fatalf("outbox B: %v", err)
		}
		t.Cleanup(func() { _ = outboxB.Close(context.Background()) })
		srcB := mock.NewSource(account)
		rtB, err = New(Config{
			Account:     account,
			Sources:     []transport.Source{srcB},
			Codec:       testCodec{},
			Spool:       spB,
			Outbox:      outboxB,
			CloseOutbox: true,
			Dedup:       sharedDedup,
			Epoch:       0,
			Handler: HandlerFunc(func(hctx context.Context, e event.Event) error {
				return rtB.Emit(hctx, effect.Effect{
					ID: "eff-b", DedupKey: "eff:b", ShardKey: "s", Chat: e.Chat, Action: effect.ActionSend,
				})
			}),
		})
		if err != nil {
			t.Fatalf("New B: %v", err)
		}
		var once sync.Once
		mgrB, err := NewAccountManager(ManagerConfig{
			Leases:        base.node("B"),
			LeaseTTL:      time.Minute,
			RenewInterval: 30 * time.Second,
			NewRuntime: func(identity.AccountRef) (*Runtime, error) {
				once.Do(func() {})
				return rtB, nil
			},
		})
		if err != nil {
			t.Fatalf("NewAccountManager B: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgrB.Stop(stopCtx)
		})
		if err := mgrB.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start B: %v", err)
		}
		waitFenceEffect(t, recB, "eff:b")
		synctest.Wait()
		if st := sharedSpool.Stats(); st.Committed != 1 || st.Pending != 0 {
			t.Fatalf("B committed shared spool: %+v, want committed=1 pending=0", st)
		}
		if got := spB.commits.Load(); got == 0 {
			t.Fatal("B did not commit spool")
		}

		// 放行 A 的阻塞 handler：Emit 必须被 fence 拒绝，且 commit 不执行。
		releaseHandlerCh()
		select {
		case err := <-handlerEmitErr:
			if !errors.Is(err, ErrNotActive) {
				t.Fatalf("stale handler Emit = %v, want ErrNotActive", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stale handler Emit did not return")
		}
		waitTestSignal(t, "A handler done", handlerDone)
		synctest.Wait()
		if rtA.Ready() {
			t.Fatal("A stopped condition not met")
		}
		if got := spA.commits.Load(); got != 0 {
			t.Fatalf("stale owner spool commits = %d, want 0", got)
		}
		select {
		case e := <-recA.ch:
			t.Fatalf("stale owner emitted effect: %+v", e)
		default:
		}
	})
}
