package runtime

import (
	"context"
	"errors"
	"sync"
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

type trackedFenceSource struct {
	*mock.Source
	closed chan struct{}
	once   sync.Once
}

func newTrackedFenceSource(ref identity.AccountRef) *trackedFenceSource {
	return &trackedFenceSource{Source: mock.NewSource(ref), closed: make(chan struct{})}
}

func (s *trackedFenceSource) Close(ctx context.Context) error {
	err := s.Source.Close(ctx)
	s.once.Do(func() { close(s.closed) })
	return err
}

type fenceEffectRecorder struct {
	ch chan effect.Effect
}

func newfenceEffectRecorder() *fenceEffectRecorder {
	return &fenceEffectRecorder{ch: make(chan effect.Effect, 16)}
}

func (r *fenceEffectRecorder) send(_ context.Context, e effect.Effect) error {
	r.ch <- e
	return nil
}

func waitFenceEffect(t *testing.T, rec *fenceEffectRecorder, dedup string) effect.Effect {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case e := <-rec.ch:
			if e.DedupKey == dedup {
				return e
			}
			t.Fatalf("unexpected effect %+v, want dedup %q", e, dedup)
		case <-deadline.C:
			t.Fatalf("timed out waiting for effect %s", dedup)
			return effect.Effect{}
		}
	}
}

func waitFenceCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	synctest.Wait()
	if !cond() {
		t.Fatalf("timed out waiting for %s", what)
	}
}

func fenceRuntime(t *testing.T, account identity.AccountRef, src transport.Source, sp spool.Spool, outbox effect.Outbox) *Runtime {
	t.Helper()
	var rt *Runtime
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
		Spool:       sp,
		Outbox:      outbox,
		CloseOutbox: true,
		Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
			return rt.Emit(ctx, effect.Effect{
				ID:       "eff-" + e.DedupKey,
				DedupKey: "eff:" + e.DedupKey,
				ShardKey: "s",
				Chat:     e.Chat,
				Action:   effect.ActionSend,
			})
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	return rt
}

// TestStaleHolderRuntimeFencedAfterTakeover 覆盖 #397：旧 owner 的租约被接管后，
// AccountManager 自停旧 runtime、关闭旧 outbox、停止旧 source 追加 spool；旧 lease
// 的 Renew/Release 被拒绝；新 owner 以递增 epoch 正常提交效果。
// #729 迁移到 synctest：以 synctest.Wait 与虚拟 renew ticker 驱动验证。
func TestStaleHolderRuntimeFencedAfterTakeover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "fence"}
		leases := lease.NewMemory()
		defer leases.Close()
		sp := spool.NewMemory()

		recA, recB := newfenceEffectRecorder(), newfenceEffectRecorder()
		outboxA, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{Workers: 1, Send: recA.send})
		if err != nil {
			t.Fatalf("NewMemoryOutbox A: %v", err)
		}
		t.Cleanup(func() { _ = outboxA.Close(context.Background()) })
		outboxB, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{Workers: 1, Send: recB.send})
		if err != nil {
			t.Fatalf("NewMemoryOutbox B: %v", err)
		}
		t.Cleanup(func() { _ = outboxB.Close(context.Background()) })
		srcA := newTrackedFenceSource(account)
		srcB := newTrackedFenceSource(account)
		rtA := fenceRuntime(t, account, srcA, sp, outboxA)
		rtB := fenceRuntime(t, account, srcB, sp, outboxB)

		errCh := make(chan error, 1)
		mgrA, err := NewAccountManager(ManagerConfig{
			Leases:        leases,
			LeaseTTL:      time.Minute,
			RenewInterval: 5 * time.Millisecond,
			NewRuntime:    func(identity.AccountRef) (*Runtime, error) { return rtA, nil },
			OnError: func(err error) {
				select {
				case errCh <- err:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("NewAccountManager A: %v", err)
		}
		mgrB, err := NewAccountManager(ManagerConfig{
			Leases:        leases,
			LeaseTTL:      time.Minute,
			RenewInterval: 5 * time.Millisecond,
			NewRuntime:    func(identity.AccountRef) (*Runtime, error) { return rtB, nil },
		})
		if err != nil {
			t.Fatalf("NewAccountManager B: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgrB.Stop(stopCtx)
			_ = mgrA.Stop(stopCtx)
		})

		if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start A: %v", err)
		}
		if got := len(mgrA.Accounts()); got != 1 {
			t.Fatalf("A accounts = %d, want 1", got)
		}
		statusA := mgrA.Status()[0]
		staleA := lease.Lease{
			Key:     "account/" + account.Key(),
			Owner:   statusA.Owner,
			Epoch:   statusA.Epoch,
			Expires: statusA.LeaseExpires,
		}
		if staleA.Owner == "" || staleA.Epoch == 0 {
			t.Fatalf("A status = %+v", statusA)
		}

		// 旧 owner 在持有期间正常处理事件并产生 epoch=1 的效果。
		if !srcA.Push(transport.Delivery{Receipt: "a1", Raw: transport.RawEvent{Payload: []byte("a1")}}) {
			t.Fatal("push a1 failed")
		}
		eA := waitFenceEffect(t, recA, "eff:a1")
		if eA.Epoch != staleA.Epoch {
			t.Fatalf("A effect epoch = %d, want %d", eA.Epoch, staleA.Epoch)
		}
		waitFenceCondition(t, "spool commit a1", func() bool { return sp.Stats().Committed >= 1 })
		appendedBefore := sp.Stats().Appended

		// 模拟旧 lease 失效/被撤销：直接删除 lease 记录；随后 B 接管 epoch 递增。
		if err := leases.Release(ctx, staleA); err != nil {
			t.Fatalf("force lose A lease: %v", err)
		}
		if err := mgrB.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start B: %v", err)
		}
		if got := len(mgrB.Accounts()); got != 1 {
			t.Fatalf("B accounts = %d, want 1", got)
		}
		statusB := mgrB.Status()[0]
		if statusB.Epoch <= staleA.Epoch {
			t.Fatalf("B epoch = %d, want > %d", statusB.Epoch, staleA.Epoch)
		}

		// 旧 owner 的续约循环必须自停，旧 source 被关闭（确定性信号）。
		// 根 goroutine 阻塞时虚拟时钟推进到 5ms renew ticker，触发代际失效自围栏。
		select {
		case <-srcA.closed:
		case <-time.After(5 * time.Second):
			t.Fatal("old runtime did not self-fence after lease loss")
		}
		select {
		case err := <-errCh:
			if !errors.Is(err, lease.ErrStale) && !errors.Is(err, lease.ErrNotFound) {
				t.Fatalf("self-fence cause = %v, want ErrStale/ErrNotFound", err)
			}
		default:
			t.Fatal("self-fence did not report lease loss error")
		}

		// 旧 holder 不能续约/释放，且不能破坏新 holder 的租约。
		if err := leases.Renew(ctx, staleA); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("stale Renew = %v, want ErrStale", err)
		}
		if err := leases.Release(ctx, staleA); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("stale Release = %v, want ErrStale", err)
		}
		renewB := lease.Lease{
			Key:     staleA.Key,
			Owner:   statusB.Owner,
			Epoch:   statusB.Epoch,
			Expires: time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC),
		}
		if err := leases.Renew(ctx, renewB); err != nil {
			t.Fatalf("B lease damaged by stale holder: %v", err)
		}

		// 自停后的旧 runtime/outbox/source 全部拒绝旧 owner 的新提交。
		if rtA.Ready() {
			t.Fatal("old runtime still reports ready after self-fence")
		}
		staleEffect := effect.Effect{
			ID:       "stale-effect",
			DedupKey: "eff:stale",
			ShardKey: "s",
			Action:   effect.ActionSend,
			Chat:     event.Chat{ID: "chat"},
		}
		if err := rtA.Emit(ctx, staleEffect); !errors.Is(err, ErrNotActive) {
			t.Fatalf("old runtime Emit = %v, want ErrNotActive", err)
		}
		if err := outboxA.Enqueue(ctx, staleEffect); !errors.Is(err, effect.ErrOutboxClosed) {
			t.Fatalf("old outbox Enqueue = %v, want ErrOutboxClosed", err)
		}
		if srcA.Push(transport.Delivery{Receipt: "a2", Raw: transport.RawEvent{Payload: []byte("a2")}}) {
			t.Fatal("old source still accepted delivery after self-fence")
		}
		if got := sp.Stats().Appended; got != appendedBefore {
			t.Fatalf("spool appended changed after stopped source push: %d -> %d", appendedBefore, got)
		}

		// 新 owner 正常接替并以新 epoch 提交。
		if !srcB.Push(transport.Delivery{Receipt: "b1", Raw: transport.RawEvent{Payload: []byte("b1")}}) {
			t.Fatal("push b1 failed")
		}
		eB := waitFenceEffect(t, recB, "eff:b1")
		if eB.Epoch != statusB.Epoch {
			t.Fatalf("B effect epoch = %d, want %d", eB.Epoch, statusB.Epoch)
		}
		if rtB.Epoch() != statusB.Epoch {
			t.Fatalf("B runtime epoch = %d, want %d", rtB.Epoch(), statusB.Epoch)
		}
		waitFenceCondition(t, "spool commit b1", func() bool { return sp.Stats().Committed >= 2 })
		if got := sp.Stats().Appended; got != appendedBefore+1 {
			t.Fatalf("spool appended after B event = %d, want %d", got, appendedBefore+1)
		}
	})
}
