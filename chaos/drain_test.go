package chaos

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/redislease"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// drainRecorder 记录接管测试中实际发送的效果。
type drainRecorder struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (r *drainRecorder) send(_ context.Context, e effect.Effect) error {
	r.mu.Lock()
	r.effects = append(r.effects, e)
	r.mu.Unlock()
	return nil
}

func (r *drainRecorder) keys() map[string]int {
	out := make(map[string]int)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.effects {
		out[e.DedupKey]++
	}
	return out
}

// newDrainNode 构造一个使用共享内存 spool 的节点：自己的 source/outbox。
func newDrainNode(t *testing.T, leases lease.Assigner, account identity.AccountRef, sp spool.Spool, src *mock.Source, rec *drainRecorder) *runtime.AccountManager {
	t.Helper()
	factory := func(ref identity.AccountRef) (*runtime.Runtime, error) {
		outbox, err := effect.NewMemoryOutbox(context.Background(), effect.OutboxConfig{
			Workers: 4,
			Send:    rec.send,
		})
		if err != nil {
			return nil, err
		}
		var rt *runtime.Runtime
		rt, err = runtime.New(runtime.Config{
			Account:     ref,
			Sources:     []transport.Source{src},
			Codec:       codec{account: ref},
			Spool:       sp,
			Outbox:      outbox,
			CloseOutbox: true,
			Handler: runtime.HandlerFunc(func(ctx context.Context, e event.Event) error {
				// 模拟真实 handler 的工作量，让 drain 与在途流量重叠。
				time.Sleep(10 * time.Millisecond)
				return rt.Emit(ctx, effect.Effect{
					ID:       "eff-" + e.DedupKey,
					DedupKey: "eff-" + e.DedupKey,
					ShardKey: "s",
					Chat:     e.Chat,
					Action:   effect.ActionSend,
				})
			}),
		})
		return rt, err
	}
	mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 100 * time.Millisecond,
		NewRuntime:    factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	return mgr
}

// TestDrainDuringTrafficTakeover 覆盖 drain 期间仍有流量的 planned handover：
// A drain 时 B 持续 Reconcile；A 释放租约后 B 立即接管，所有已 append 的事件
// 恰好产生一次效果（干净 drain 不进入重复窗口）。
func TestDrainDuringTrafficTakeover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	account := identity.AccountRef{Tenant: "chaos", Platform: "drain", Account: fmt.Sprintf("h-%d", time.Now().UnixNano())}
	leases := lease.NewMemory()
	defer leases.Close()
	sp := spool.NewMemory()
	rec := &drainRecorder{}
	sourceA := mock.NewSource(account)
	mgrA := newDrainNode(t, leases, account, sp, sourceA, rec)
	if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start A: %v", err)
	}

	const total = 8
	for i := 0; i < total; i++ {
		push(t, sourceA, fmt.Sprintf("a%d", i))
	}
	waitFor(t, "spool append", func() bool { return sp.Stats().Appended >= total })

	// B 在 A drain 期间持续竞选租约；Acquire 返回 ErrHeld 时会被忽略。
	sourceB := mock.NewSource(account)
	mgrB := newDrainNode(t, leases, account, sp, sourceB, rec)
	reconcileCtx, stopReconcile := context.WithCancel(ctx)
	defer stopReconcile()
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-reconcileCtx.Done():
				return
			case <-ticker.C:
				_ = mgrB.Reconcile(reconcileCtx, []identity.AccountRef{account})
			}
		}
	}()

	start := time.Now()
	res, err := mgrA.Drain(ctx, account)
	if err != nil {
		t.Fatalf("Drain A: %v", err)
	}
	if res.Phase != runtime.DrainPhaseStopped {
		t.Fatalf("drain phase = %s", res.Phase)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("drain took %v, want < 2s", elapsed)
	}
	waitFor(t, "B takeover", func() bool { return len(mgrB.Accounts()) == 1 })
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("takeover took %v, want < 2s", elapsed)
	}

	keys := rec.keys()
	if len(keys) != total {
		t.Fatalf("effects = %d, want %d: %v", len(keys), total, keys)
	}
	for i := 0; i < total; i++ {
		if keys[fmt.Sprintf("eff-a%d", i)] != 1 {
			t.Fatalf("effect eff-a%d = %d, want exactly once", i, keys[fmt.Sprintf("eff-a%d", i)])
		}
	}
	if got := sp.Stats().Pending; got != 0 {
		t.Fatalf("spool pending = %d", got)
	}
	if err := mgrB.Stop(ctx); err != nil {
		t.Fatalf("Stop B: %v", err)
	}
}

// TestRedisDrainHandover 覆盖 Redis lease + Redis spool/outbox 的 drain handover。
// 没有 REDIS_URL 时跳过；验证 epoch 递增、共享 outbox 不重复发送、接任者继续收流量。
func TestRedisDrainHandover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	account := identity.AccountRef{Tenant: "chaos", Platform: "drain", Account: fmt.Sprintf("redis-%d", time.Now().UnixNano())}
	client := redisClient(t)
	defer client.Close()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := client.Keys(cleanup, "{a:"+account.Key()+"}:*").Result()
		leaseKeys, _ := client.Keys(cleanup, "lease:{account/"+account.Key()+"}*").Result()
		keys = append(keys, leaseKeys...)
		if len(keys) > 0 {
			_ = client.Del(cleanup, keys...).Err()
		}
	}()

	leasesA, err := redislease.Open(ctx, redislease.Config{Client: client, Owner: "node-a"})
	if err != nil {
		t.Fatalf("lease A: %v", err)
	}
	defer leasesA.Close()
	leasesB, err := redislease.Open(ctx, redislease.Config{Client: client, Owner: "node-b"})
	if err != nil {
		t.Fatalf("lease B: %v", err)
	}
	defer leasesB.Close()

	rec := &drainRecorder{}
	newRuntime := func(ref identity.AccountRef, src *mock.Source, instance string) (*runtime.Runtime, *redisstream.Spool) {
		sp, openErr := redisstream.Open(ctx, redisstream.Config{Account: ref, Client: client})
		if openErr != nil {
			t.Fatalf("spool: %v", openErr)
		}
		outbox, openErr := redisoutbox.Open(ctx, redisoutbox.Config{
			Account:      ref,
			Client:       client,
			InstanceID:   instance,
			PollInterval: 20 * time.Millisecond,
			Send:         rec.send,
		})
		if openErr != nil {
			t.Fatalf("outbox: %v", openErr)
		}
		var rt *runtime.Runtime
		rt, openErr = runtime.New(runtime.Config{
			Account:     ref,
			Sources:     []transport.Source{src},
			Codec:       codec{account: ref},
			Spool:       sp,
			Outbox:      outbox,
			CloseOutbox: true,
			Handler: runtime.HandlerFunc(func(ctx context.Context, e event.Event) error {
				time.Sleep(5 * time.Millisecond)
				return rt.Emit(ctx, effect.Effect{
					ID: "eff-" + e.DedupKey, DedupKey: "eff-" + e.DedupKey,
					ShardKey: "s", Chat: e.Chat, Action: effect.ActionSend,
				})
			}),
			OnStop: func(context.Context) error { return sp.Close() },
		})
		if openErr != nil {
			t.Fatalf("runtime: %v", openErr)
		}
		return rt, sp
	}
	newManager := func(leases lease.Assigner, rt *runtime.Runtime) *runtime.AccountManager {
		mgr, mgrErr := runtime.NewAccountManager(runtime.ManagerConfig{
			Leases:        leases,
			LeaseTTL:      time.Minute,
			RenewInterval: 100 * time.Millisecond,
			NewRuntime:    func(identity.AccountRef) (*runtime.Runtime, error) { return rt, nil },
		})
		if mgrErr != nil {
			t.Fatalf("manager: %v", mgrErr)
		}
		return mgr
	}

	sourceA := mock.NewSource(account)
	rtA, spA := newRuntime(account, sourceA, "node-a")
	mgrA := newManager(leasesA, rtA)
	if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start A: %v", err)
	}
	for i := 0; i < 3; i++ {
		push(t, sourceA, fmt.Sprintf("a%d", i))
	}
	waitFor(t, "effects A", func() bool { return len(rec.keys()) == 3 })
	if got := spA.Stats().Pending; got != 0 {
		t.Fatalf("spool A pending = %d", got)
	}

	res, err := mgrA.Drain(ctx, account)
	if err != nil {
		t.Fatalf("Drain A: %v", err)
	}
	if res.Phase != runtime.DrainPhaseStopped || res.NextEpoch < 2 {
		t.Fatalf("drain result = %+v", res)
	}

	sourceB := mock.NewSource(account)
	rtB, _ := newRuntime(account, sourceB, "node-b")
	mgrB := newManager(leasesB, rtB)
	if err := mgrB.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start B: %v", err)
	}
	status := mgrB.Status()
	if len(status) != 1 || !status[0].Owned || status[0].Epoch < 2 {
		t.Fatalf("B status = %+v", status)
	}
	// 给 B 的 outbox 一个调度窗口：A 已发送的效果不能重复。
	time.Sleep(150 * time.Millisecond)
	keys := rec.keys()
	if len(keys) != 3 {
		t.Fatalf("effects after takeover = %v, want 3", keys)
	}
	for i := 0; i < 3; i++ {
		if keys[fmt.Sprintf("eff-a%d", i)] != 1 {
			t.Fatalf("effect eff-a%d duplicated: %v", i, keys)
		}
	}
	push(t, sourceB, "b1")
	waitFor(t, "effect b1", func() bool { return rec.keys()["eff-b1"] == 1 })
	if err := mgrB.Stop(ctx); err != nil {
		t.Fatalf("Stop B: %v", err)
	}
}
