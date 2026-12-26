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

// 回归 #759：Drain 期间直接写入 spool 的 orphan pending（非 handler failure）
// 必须在本次 drain 中重放、执行并提交，而不是卡在 spool 阶段。
func TestRuntimeDrainRecoversOrphanPending759(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "orphan-759"}
		src := mock.NewSource(account)
		sp := spool.NewMemory()
		handled := make(chan transport.Receipt, 4)
		rt, err := New(Config{
			Account:     account,
			Sources:     []transport.Source{src},
			Codec:       testCodec{},
			Spool:       sp,
			ChatWorkers: 1,
			Handler: HandlerFunc(func(_ context.Context, ev event.Event) error {
				handled <- transport.Receipt(ev.DedupKey)
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = rt.Stop(stopCtx)
		})
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		var once sync.Once
		rt.drainStageHook = func(stage string) {
			if stage == DrainStageChats {
				once.Do(func() {
					// 模拟 webhook 直接 append 在 drain 关闭 intake 后落入 spool 但未走 dispatch。
					if _, err := sp.Append(ctx, transport.Delivery{
						Receipt: "orphan-1",
						Raw:     transport.RawEvent{Payload: []byte("chat")},
					}); err != nil {
						t.Errorf("direct append during drain: %v", err)
					}
				})
			}
		}
		res, err := rt.Drain(ctx)
		if err != nil {
			t.Fatalf("Drain error = %v, want nil", err)
		}
		if res.Phase != DrainPhaseDrained || res.SpoolPending != 0 {
			t.Fatalf("Drain result = %+v, want drained pending 0", res)
		}
		select {
		case receipt := <-handled:
			if receipt != "orphan-1" {
				t.Fatalf("handled receipt = %q, want orphan-1", receipt)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("orphan pending record was not replayed")
		}
		if stats := sp.Stats(); stats.Pending != 0 || stats.Committed != 1 {
			t.Fatalf("spool stats = %+v, want pending=0 committed=1", stats)
		}
	})
}

// 回归 #759：Drain 返回后 effectsReady 已永久关闭，后续 Emit 一律 ErrNotActive。
func TestRuntimeDrainDisablesEmitAfterCompletion759(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "emit-759"}
		src := mock.NewSource(account)
		rt, err := New(Config{
			Account:     account,
			Sources:     []transport.Source{src},
			Codec:       testCodec{},
			Spool:       spool.NewMemory(),
			ChatWorkers: 1,
			Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = rt.Stop(stopCtx)
		})
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if _, err := rt.Drain(ctx); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		err = rt.Emit(ctx, effect.Effect{
			ID: "late", DedupKey: "late", ShardKey: "s", Action: effect.ActionSend,
			Chat: event.Chat{ID: "chat"},
		})
		if !errors.Is(err, ErrNotActive) {
			t.Fatalf("Emit after Drain = %v, want ErrNotActive", err)
		}
	})
}

type fenceCheckLease759 struct {
	lease.Assigner
	fence   **LeaseFence
	release chan bool
}

func (l *fenceCheckLease759) Release(ctx context.Context, lease lease.Lease) error {
	owned := true
	if l.fence != nil && *l.fence != nil {
		owned = (*l.fence).Owned()
	}
	select {
	case l.release <- owned:
	default:
	}
	return l.Assigner.Release(ctx, lease)
}

// 回归 #759：Manager.Drain 在 Leases.Release 之前撤销 runtime ownership/fence。
func TestManagerDrainRevokesOwnershipBeforeRelease759(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "release-order-759"}
		base := lease.NewMemory()
		t.Cleanup(base.Close)
		lw := &fenceCheckLease759{Assigner: base, release: make(chan bool, 2)}
		var rt *Runtime
		mgr, err := NewAccountManager(ManagerConfig{
			Leases:        lw,
			LeaseTTL:      time.Minute,
			RenewInterval: 30 * time.Second,
			NewRuntime: func(ref identity.AccountRef) (*Runtime, error) {
				var err error
				rt, err = New(Config{
					Account: ref, Sources: []transport.Source{mock.NewSource(ref)},
					Codec: testCodec{}, Spool: spool.NewMemory(),
					Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
				})
				if err != nil {
					return nil, err
				}
				lw.fence = &rt.fence
				return rt, nil
			},
		})
		if err != nil {
			t.Fatalf("NewAccountManager: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = mgr.Stop(stopCtx)
		})
		if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if _, err := mgr.Drain(ctx, account); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		select {
		case owned := <-lw.release:
			if owned {
				t.Fatal("lease Release observed runtime fence still owned")
			}
		default:
			t.Fatal("lease Release hook was not called")
		}
	})
}
