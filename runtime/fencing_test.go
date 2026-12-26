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
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

var errPartitioned = errors.New("simulated lease backend partition")

// controllableLease 是可注入时钟与分区状态的共享租约表，用于确定性验证
// 租约过期、接管、epoch fencing 与旧 holder 无法续约/释放。
type controllableLease struct {
	mu          sync.Mutex
	now         time.Time
	leases      map[string]lease.Lease
	epochs      map[string]uint64
	ttls        map[string]time.Duration
	partitioned map[string]bool
}

func newControllableLease(start time.Time) *controllableLease {
	return &controllableLease{
		now:         start,
		leases:      make(map[string]lease.Lease),
		epochs:      make(map[string]uint64),
		ttls:        make(map[string]time.Duration),
		partitioned: make(map[string]bool),
	}
}

func (c *controllableLease) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *controllableLease) nowTime() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *controllableLease) setPartitioned(owner string, blocked bool) {
	c.mu.Lock()
	if blocked {
		c.partitioned[owner] = true
	} else {
		delete(c.partitioned, owner)
	}
	c.mu.Unlock()
}

func (c *controllableLease) node(owner string) lease.Assigner {
	return &nodeLease{base: c, owner: owner}
}

type nodeLease struct {
	base  *controllableLease
	owner string
}

func (n *nodeLease) Acquire(ctx context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	if err := ctx.Err(); err != nil {
		return lease.Lease{}, err
	}
	if key == "" {
		return lease.Lease{}, errors.New("lease: empty key")
	}
	if ttl <= 0 {
		return lease.Lease{}, errors.New("lease: ttl must be positive")
	}
	b := n.base
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.partitioned[n.owner] {
		return lease.Lease{}, errPartitioned
	}
	if cur, ok := b.leases[key]; ok && !cur.Expired(b.now) {
		return lease.Lease{}, lease.ErrHeld
	}
	b.epochs[key]++
	l := lease.Lease{
		Key:     key,
		Owner:   n.owner,
		Epoch:   b.epochs[key],
		Expires: b.now.Add(ttl),
	}
	b.ttls[key] = ttl
	b.leases[key] = l
	return l, nil
}

func (n *nodeLease) Renew(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b := n.base
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.partitioned[l.Owner] {
		return errPartitioned
	}
	cur, ok := b.leases[l.Key]
	if !ok {
		return lease.ErrNotFound
	}
	if cur.Owner != l.Owner || cur.Epoch != l.Epoch || cur.Expired(b.now) {
		return lease.ErrStale
	}
	cur.Expires = b.now.Add(b.ttls[l.Key])
	b.leases[l.Key] = cur
	return nil
}

func (n *nodeLease) Release(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b := n.base
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.partitioned[l.Owner] {
		return errPartitioned
	}
	cur, ok := b.leases[l.Key]
	if !ok {
		return lease.ErrNotFound
	}
	if cur.Owner != l.Owner || cur.Epoch != l.Epoch {
		return lease.ErrStale
	}
	delete(b.leases, l.Key)
	return nil
}

func (n *nodeLease) Watch(context.Context) (<-chan lease.Assignment, error) {
	ch := make(chan lease.Assignment)
	close(ch)
	return ch, nil
}

type recordedEffect struct {
	node  string
	epoch uint64
	key   string
}

// #729：本文件 fencing 测试迁移到 synctest，使用 Wait 与虚拟 ticker 驱动，
// 清理路径在 bubble 内停止 manager/runtime。
// TestStaleHolderFencedAfterLeaseExpiryAndTakeover 覆盖分区+租约过期：
// 旧节点无法续约/释放，被 manager 自隔离并停止运行时；新节点 epoch 递增接管；
// 旧 epoch 的续约/释放/重放 claim 都不能影响或抑制新 holder。
func TestStaleHolderFencedAfterLeaseExpiryAndTakeover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "split-brain"}
		key := "account/" + account.Key()
		base := newControllableLease(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
		sharedSpool := spool.NewMemory()
		dedup := state.NewMemoryDedup()
		effects := make(chan recordedEffect, 8)
		tickers := make(map[string]chan time.Time)

		buildNode := func(node string) (*AccountManager, *mock.Source, func() *Runtime) {
			tickCh := make(chan time.Time, 1)
			tickers[node] = tickCh
			src := mock.NewSource(account)
			var mu sync.Mutex
			var last *Runtime
			factory := func(ref identity.AccountRef) (*Runtime, error) {
				outbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
					Workers: 1,
					Send: func(_ context.Context, e effect.Effect) error {
						effects <- recordedEffect{node: node, epoch: e.Epoch, key: e.DedupKey}
						return nil
					},
				})
				if err != nil {
					return nil, err
				}
				var rt *Runtime
				rt, err = New(Config{
					Account:     ref,
					Sources:     []transport.Source{src},
					Codec:       orderedCodec{},
					Spool:       sharedSpool,
					Outbox:      outbox,
					CloseOutbox: true,
					Dedup:       dedup,
					Epoch:       0,
					Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
						return rt.Emit(ctx, effect.Effect{
							ID:       "eff-" + e.DedupKey,
							DedupKey: "eff-" + e.DedupKey,
							ShardKey: "s",
							Chat:     e.Chat,
							Action:   effect.ActionSend,
						})
					}),
				})
				if err != nil {
					return nil, err
				}
				mu.Lock()
				last = rt
				mu.Unlock()
				return rt, nil
			}
			mgr, err := newAccountManagerWithHooks(ManagerConfig{
				Leases:         base.node(node),
				LeaseTTL:       time.Minute,
				RenewInterval:  5 * time.Millisecond,
				SelfFenceGrace: 0,
				NewRuntime:     factory,
			}, managerHooks{
				now: base.nowTime,
				newTicker: func(time.Duration) (<-chan time.Time, func()) {
					return tickCh, func() {}
				},
			})
			if err != nil {
				t.Fatalf("NewAccountManager(%s): %v", node, err)
			}
			return mgr, src, func() *Runtime {
				mu.Lock()
				defer mu.Unlock()
				return last
			}
		}

		mgrA, srcA, runtimeA := buildNode("A")
		if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start A: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = mgrA.Stop(stopCtx)
		})
		statusA := mgrA.Status()
		if len(statusA) != 1 || !statusA[0].Owned || statusA[0].Epoch != 1 {
			t.Fatalf("A status = %+v, want owned epoch 1", statusA)
		}
		// A 在分区前处理一个事件，效果带 epoch 1。
		if !srcA.Push(transport.Delivery{Receipt: "a1", Raw: transport.RawEvent{Payload: []byte("chat-a")}}) {
			t.Fatal("Push a1 failed")
		}
		select {
		case e := <-effects:
			if e.node != "A" || e.epoch != 1 || e.key != "eff-a1" {
				t.Fatalf("effect A = %+v, want node A epoch 1 eff-a1", e)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("A effect did not arrive")
		}
		synctest.Wait()
		if got := sharedSpool.Stats().Committed; got != 1 {
			t.Fatalf("a1 committed = %d, want 1", got)
		}

		// 模拟 A 网络分区并越过租约 TTL：A 续约失败并被 manager 自隔离。
		base.setPartitioned("A", true)
		base.advance(2 * time.Minute)
		select {
		case tickers["A"] <- base.nowTime():
		case <-ctx.Done():
			t.Fatal("A renew tick blocked")
		}
		synctest.Wait()
		if got := len(mgrA.Accounts()); got != 0 {
			t.Fatalf("A self-fenced accounts = %d, want 0", got)
		}
		oldRT := runtimeA()
		if oldRT == nil || oldRT.Ready() || oldRT.effectsReady.Load() {
			t.Fatalf("old runtime still active after self-fence: %+v", oldRT)
		}
		if err := oldRT.Emit(ctx, effect.Effect{DedupKey: "stale", ShardKey: "s"}); !errors.Is(err, ErrNotActive) {
			t.Fatalf("stale runtime Emit = %v, want ErrNotActive", err)
		}
		// 旧 holder 的 lease 在恢复网络后仍因 epoch/owner 不匹配而被拒绝。
		base.setPartitioned("A", false)
		staleLease := lease.Lease{Key: key, Owner: "A", Epoch: 1}
		if err := base.node("A").Renew(ctx, staleLease); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("stale Renew = %v, want ErrStale", err)
		}

		// B 接管已过期租约，epoch 递增。
		mgrB, srcB, _ := buildNode("B")
		if err := mgrB.Start(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("Start B: %v", err)
		}
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			_ = mgrB.Stop(stopCtx)
		})
		statusB := mgrB.Status()
		if len(statusB) != 1 || !statusB[0].Owned || statusB[0].Epoch != 2 {
			t.Fatalf("B status = %+v, want owned epoch 2", statusB)
		}
		if err := base.node("A").Release(ctx, staleLease); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("stale Release after takeover = %v, want ErrStale", err)
		}
		// A 重新 Reconcile 不能抢占 B 持有的租约。
		if err := mgrA.Reconcile(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("A Reconcile: %v", err)
		}
		if got := len(mgrA.Accounts()); got != 0 {
			t.Fatalf("A re-acquired while B owns lease: %d", got)
		}
		// B 处理新事件，效果 epoch 为 2，共享 spool 提交。
		if !srcB.Push(transport.Delivery{Receipt: "b1", Raw: transport.RawEvent{Payload: []byte("chat-b")}}) {
			t.Fatal("Push b1 failed")
		}
		select {
		case e := <-effects:
			if e.node != "B" || e.epoch != 2 || e.key != "eff-b1" {
				t.Fatalf("effect B = %+v, want node B epoch 2 eff-b1", e)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("B effect did not arrive")
		}
		synctest.Wait()
		if got := sharedSpool.Stats().Committed; got != 2 {
			t.Fatalf("b1 committed = %d, want 2", got)
		}
		if got := sharedSpool.Stats().Pending; got != 0 {
			t.Fatalf("shared spool pending = %d, want 0", got)
		}

		// B 释放后 A 可重新竞争，但必须获得更高 epoch（不能复用旧 epoch）。
		if err := mgrB.Stop(ctx); err != nil {
			t.Fatalf("Stop B: %v", err)
		}
		if err := mgrA.Reconcile(ctx, []identity.AccountRef{account}); err != nil {
			t.Fatalf("A Reconcile after B release: %v", err)
		}
		statusA2 := mgrA.Status()
		if len(statusA2) != 1 || !statusA2[0].Owned || statusA2[0].Epoch <= 2 {
			t.Fatalf("A re-acquire status = %+v, want owned epoch > 2", statusA2)
		}
	})
}

// TestEpochScopedDedupDoesNotSuppressNewOwnerReplay 覆盖 claim key 的 epoch
// fencing：旧 epoch 的未过期 claim 不能抑制新 epoch owner 重放同一 receipt。
// #729 迁移到 synctest。
func TestEpochScopedDedupDoesNotSuppressNewOwnerReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "dedup-epoch"}
		sp := spool.NewMemory()
		if _, err := sp.Append(ctx, transport.Delivery{
			Receipt: "r1",
			Raw:     transport.RawEvent{Payload: []byte("chat-1")},
		}); err != nil {
			t.Fatalf("Append r1: %v", err)
		}
		dedup := state.NewMemoryDedup()
		if ok, err := dedup.Claim(ctx, state.ClaimKey("r1", 1), time.Minute); err != nil || !ok {
			t.Fatalf("seed old epoch claim = %v, %v; want true", ok, err)
		}
		src := mock.NewSource(account)
		var calls int
		var mu sync.Mutex
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   orderedCodec{},
			Spool:   sp,
			Dedup:   dedup,
			Epoch:   2,
			Handler: HandlerFunc(func(context.Context, event.Event) error {
				mu.Lock()
				calls++
				mu.Unlock()
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = rt.Stop(context.Background()) })
		synctest.Wait()
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("new epoch handler calls = %d, want 1", gotCalls)
		}
		synctest.Wait()
		if got := sp.Stats(); got.Committed != 1 || got.Pending != 0 {
			t.Fatalf("spool after new epoch replay = %+v, want committed=1 pending=0", got)
		}
		// 同 epoch 再次投递应被 claim 抑制（不重复执行 handler）。
		if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
			t.Fatal("Push duplicate failed")
		}
		synctest.Wait()
		if got := sp.Stats(); len(src.Acked()) < 1 || got.Committed != 1 || got.Pending != 0 {
			t.Fatalf("duplicate acked=%v spool=%+v, want acked>=1 committed=1 pending=0", src.Acked(), got)
		}
		mu.Lock()
		gotCalls = calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("handler calls = %d, want 1 (old epoch claim must not block, new epoch claim must dedup)", gotCalls)
		}
	})
}
