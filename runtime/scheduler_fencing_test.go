package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type fenceTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fenceTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fenceTestClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

type schedulerNode struct {
	sched *scheduler.Scheduler
	fence *LeaseFence
	rt    *Runtime
}

// TestSchedulerAccountFailoverFencesStaleOwner 是多实例 lease 接管 + 调度器
// cluster-singleton epoch fencing 集成测试（#431）：
//   - A 持有账号 lease epoch=1 时触发并阻塞在作业中；
//   - A 分区丢租约后 manager 自围栏撤销所有权，B 以 epoch=2 接管并执行同一错过触发点；
//   - A 的迟到成功结果提交被 ErrStaleOwner 拒绝，不覆盖 B 的持久历史；
//   - 非 owner 不再执行作业或产生效果，只计入 leader skip。
func TestSchedulerAccountFailoverFencesStaleOwner(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "sched-failover"}
	base := newControllableLease(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
	clk := &fenceTestClock{now: time.Date(2026, 12, 10, 0, 0, 30, 0, time.UTC)}
	sharedState := state.NewMemory()

	started := make(chan string, 4)
	releaseA := make(chan struct{})
	effects := make(chan string, 8)

	buildNode := func(node string) (*AccountManager, func() *schedulerNode) {
		src := mock.NewSource(account)
		var mu sync.Mutex
		var last *schedulerNode
		factory := func(ref identity.AccountRef) (*Runtime, error) {
			fence := NewLeaseFence()
			sched := scheduler.New(
				scheduler.WithClock(clk.Now),
				scheduler.WithState(sharedState),
				scheduler.WithNamespace("scheduler"),
				scheduler.WithOwnership(fence),
				scheduler.WithMissedPolicy(scheduler.MissedRunOnce),
			)
			if err := sched.AddCronWithOptions("singleton", "* * * * *", scheduler.CronJobOptions{Singleton: true}, func(ctx context.Context) error {
				started <- node
				effects <- fmt.Sprintf("%s@%d", node, fence.Epoch())
				if node == "A" {
					<-releaseA
				}
				return nil
			}); err != nil {
				return nil, err
			}
			nr := &schedulerNode{sched: sched, fence: fence}
			rt, err := New(Config{
				Account: ref,
				Sources: []transport.Source{src},
				Codec:   orderedCodec{},
				Spool:   spool.NewMemory(),
				Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
				Fence:   fence,
			})
			if err != nil {
				return nil, err
			}
			nr.rt = rt
			mu.Lock()
			last = nr
			mu.Unlock()
			return rt, nil
		}
		mgr, err := NewAccountManager(ManagerConfig{
			Leases:         base.node(node),
			LeaseTTL:       time.Minute,
			RenewInterval:  5 * time.Millisecond,
			SelfFenceGrace: 0,
			// #770：Manager 与 controllableLease 使用同一时间基线；否则慢 runner
			// 先完成一次成功续约会把 Expires 写成真实时钟，partition+advance 后
			// 需要等待真实 1 分钟才 self-fence，导致测试偶发超时。
			Primitives: clock.Source{Clock: clock.Func(base.nowTime)},
			NewRuntime: factory,
		})
		if err != nil {
			t.Fatalf("NewAccountManager(%s): %v", node, err)
		}
		return mgr, func() *schedulerNode {
			mu.Lock()
			defer mu.Unlock()
			return last
		}
	}

	mgrA, nodeA := buildNode("A")
	if err := mgrA.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start A: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgrA.Stop(stopCtx)
	})
	if st := mgrA.Status(); len(st) != 1 || !st[0].Owned || st[0].Epoch != 1 {
		t.Fatalf("A status = %+v, want owned epoch 1", st)
	}
	nrA := nodeA()
	if nrA == nil || !nrA.fence.Owned() || nrA.fence.Epoch() != 1 {
		t.Fatalf("A fence = %+v", nrA)
	}

	// A 在 epoch=1 触发并阻塞。
	clk.Set(time.Date(2026, 12, 10, 0, 1, 5, 0, time.UTC))
	doneA := make(chan error, 1)
	go func() { doneA <- nrA.sched.RunDue(ctx) }()
	select {
	case node := <-started:
		if node != "A" {
			t.Fatalf("started node = %s, want A", node)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("A job did not start")
	}
	if got := <-effects; got != "A@1" {
		t.Fatalf("A effect = %s, want A@1", got)
	}

	// A 分区并越过租约；manager 自围栏后 B 以 epoch=2 接管。
	base.setPartitioned("A", true)
	base.advance(2 * time.Minute)
	waitRuntimeCond(t, "A self-fenced", func() bool { return len(mgrA.Accounts()) == 0 && !nrA.fence.Owned() })
	if nrA.fence.Owned() {
		t.Fatal("A fence still owned after lease loss")
	}

	mgrB, nodeB := buildNode("B")
	if err := mgrB.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start B: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgrB.Stop(stopCtx)
	})
	if st := mgrB.Status(); len(st) != 1 || !st[0].Owned || st[0].Epoch != 2 {
		t.Fatalf("B status = %+v, want owned epoch 2", st)
	}
	nrB := nodeB()
	if nrB == nil || !nrB.fence.Owned() || nrB.fence.Epoch() != 2 {
		t.Fatalf("B fence = %+v", nrB)
	}
	if err := nrB.sched.RunDue(ctx); err != nil {
		t.Fatalf("B RunDue: %v", err)
	}
	select {
	case node := <-started:
		if node != "B" {
			t.Fatalf("started node = %s, want B", node)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("B job did not start")
	}
	if got := <-effects; got != "B@2" {
		t.Fatalf("B effect = %s, want B@2", got)
	}

	// A 的迟到完成结果被 fencing 拒绝，不能覆盖 B 的提交。
	close(releaseA)
	select {
	case err := <-doneA:
		if !errors.Is(err, scheduler.ErrStaleOwner) {
			t.Fatalf("stale A RunDue = %v, want ErrStaleOwner", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("A stale run did not finish")
	}
	if nrA.sched.Stats().StaleCommits == 0 {
		t.Fatal("A stale commit metric = 0")
	}
	readState := scheduler.New(
		scheduler.WithClock(clk.Now),
		scheduler.WithState(sharedState),
		scheduler.WithOwnership(NewLeaseFence()),
	)
	st, ok := readState.Status("singleton")
	if !ok || st.Runs != 1 || !st.LastSuccess {
		t.Fatalf("persisted status after failover = %+v ok=%v", st, ok)
	}
	history, _ := readState.History("singleton", 0)
	if len(history) != 1 || !history[0].Success {
		t.Fatalf("persisted history after stale rejection = %+v", history)
	}

	// 非 owner（旧 A）后续触发不执行、不产生效果；只记录 leader skip。
	clk.Set(time.Date(2026, 12, 10, 0, 2, 5, 0, time.UTC))
	if err := nrA.sched.RunDue(ctx); err != nil {
		t.Fatalf("non-owner RunDue: %v", err)
	}
	select {
	case got := <-effects:
		t.Fatalf("non-owner produced effect %s", got)
	default:
	}
	if nrA.sched.Stats().LeaderSkips == 0 {
		t.Fatal("non-owner leader skip metric = 0")
	}
}
