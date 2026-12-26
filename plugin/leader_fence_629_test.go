package plugin

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestLeaderExposesTermFenceAndLifecycle629 验证 leader term 暴露 Owner/Epoch/Owned
// 并在 term 结束后立即撤销所有权，下一任期 epoch 递增（#629）。
func TestLeaderExposesTermFenceAndLifecycle629(t *testing.T) {
	// #729：leader term fence 生命周期使用注入时钟/手动 ticker，在 synctest 气泡内验证。
	synctest.Test(t, func(t *testing.T) {
		leases := &leaderTestLeases{}
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("cluster-state", ScopeCluster),
				Setup:    func(*Context) (any, error) { return "cluster-state", nil },
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		ticks := make(chan time.Time)
		var fenceMu = make(chan *LeaderFence, 4)
		active := make(chan struct{}, 4)
		inactive := make(chan struct{}, 4)
		leader, err := newLeaderWithHooks(LeaderConfig{
			Leases: leases, Owner: "node-a", TTL: time.Second, RenewInterval: 100 * time.Millisecond,
			RetryInterval: time.Millisecond,
			NewHostWithFence: func(fence *LeaderFence) (*Host, error) {
				fenceMu <- fence
				return NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
			},
			OnActive:   func(*Host) { active <- struct{}{} },
			OnInactive: func(*Host) { inactive <- struct{}{} },
		}, leaderHooks{
			now:       func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
			newTicker: func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} },
		})
		if err != nil {
			t.Fatalf("NewLeader: %v", err)
		}
		ctxA, cancelA := context.WithCancel(context.Background())
		t.Cleanup(cancelA)
		doneA := make(chan error, 1)
		go func() { doneA <- leader.Run(ctxA) }()
		select {
		case <-active:
		case <-time.After(5 * time.Second):
			cancelA()
			t.Fatal("leader A did not become active")
		}
		fenceA := <-fenceMu
		if fenceA.Owner() != "node-a" || fenceA.Epoch() != 1 || !fenceA.Owned() {
			t.Fatalf("term A fence = {owner:%s epoch:%d owned:%v}", fenceA.Owner(), fenceA.Epoch(), fenceA.Owned())
		}
		if leader.Fence() != fenceA {
			t.Fatalf("Leader.Fence() = %p, want term fence %p", leader.Fence(), fenceA)
		}
		cancelA()
		select {
		case <-doneA:
		case <-time.After(5 * time.Second):
			t.Fatal("leader A did not stop")
		}
		select {
		case <-inactive:
		default:
			t.Fatal("OnInactive not called for term A")
		}
		if fenceA.Owned() {
			t.Fatal("term A fence still owned after leader stop")
		}
		if leader.Fence() != nil {
			t.Fatal("Leader.Fence() not cleared after term A")
		}

		// 第二任期（重新选举）获得更高 epoch 的新 fence。
		leases.mu.Lock()
		leases.held = false
		leases.mu.Unlock()
		ctxB, cancelB := context.WithCancel(context.Background())
		t.Cleanup(cancelB)
		doneB := make(chan error, 1)
		go func() { doneB <- leader.Run(ctxB) }()
		select {
		case <-active:
		case <-time.After(5 * time.Second):
			cancelB()
			t.Fatal("leader B did not become active")
		}
		fenceB := <-fenceMu
		if fenceB.Epoch() <= fenceA.Epoch() || !fenceB.Owned() {
			t.Fatalf("term B fence = {epoch:%d owned:%v}, want epoch > %d and owned", fenceB.Epoch(), fenceB.Owned(), fenceA.Epoch())
		}
		cancelB()
		<-doneB
		if fenceB.Owned() {
			t.Fatal("term B fence still owned after stop")
		}
	})
}

// TestLeaderFenceSchedulerStaleCommitAndFailover629 验证 LeaderFence 直接驱动
// scheduler 持久化所有权：旧 leader 失去所有权后提交被 fencing 拒绝，新
// leader 以更高 epoch 从共享状态恢复并继续执行 durable job（#629）。
func TestLeaderFenceSchedulerStaleCommitAndFailover629(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
		now := start
		clock := func() time.Time { return now }
		shared := state.NewMemory()
		ownA := newLeaderFence("node-a", 1, true)
		schedA := scheduler.New(
			scheduler.WithClock(clock),
			scheduler.WithState(shared),
			scheduler.WithOwnership(ownA),
			scheduler.WithMissedPolicy(scheduler.MissedSkip),
		)
		var effectsA atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseNow)
		if err := schedA.AddCronWithOptions("cluster/singleton", "* * * * *", scheduler.CronJobOptions{Singleton: true}, func(context.Context) error {
			effectsA.Add(1)
			close(started)
			<-release
			return nil
		}); err != nil {
			t.Fatalf("schedA AddCron: %v", err)
		}
		now = time.Date(2026, 1, 1, 0, 1, 5, 0, time.UTC)
		doneA := make(chan error, 1)
		go func() { doneA <- schedA.RunDue(context.Background()) }()
		select {
		case <-started:
		case err := <-doneA:
			t.Fatalf("schedA RunDue returned before job start: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("schedA job did not start (deadlock guard)")
		}

		// Leader A 租约丢失：fence 撤销所有权；Leader B 更高 epoch 接管共享状态。
		ownA.setOwned(false)
		ownB := newLeaderFence("node-b", 2, true)
		schedB := scheduler.New(
			scheduler.WithClock(clock),
			scheduler.WithState(shared),
			scheduler.WithOwnership(ownB),
			scheduler.WithMissedPolicy(scheduler.MissedRunOnce),
		)
		var effectsB atomic.Int32
		if err := schedB.AddCronWithOptions("cluster/singleton", "* * * * *", scheduler.CronJobOptions{Singleton: true}, func(context.Context) error {
			effectsB.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("schedB AddCron: %v", err)
		}
		if err := schedB.RunDue(context.Background()); err != nil {
			t.Fatalf("schedB RunDue: %v", err)
		}
		if effectsB.Load() != 1 {
			t.Fatalf("new leader runs = %d, want 1", effectsB.Load())
		}
		releaseNow()
		if err := <-doneA; !errors.Is(err, scheduler.ErrStaleOwner) {
			t.Fatalf("stale leader RunDue error = %v, want ErrStaleOwner", err)
		}
		if schedA.Stats().StaleCommits == 0 {
			t.Fatalf("stale leader stale commits = 0")
		}
		if effectsA.Load() != 1 {
			t.Fatalf("old leader total effects = %d, want 1", effectsA.Load())
		}
		// 共享持久化状态只记录新 leader 的成功执行。
		reader := scheduler.New(scheduler.WithClock(clock), scheduler.WithState(shared))
		st, ok := reader.Status("cluster/singleton")
		if !ok || st.Runs != 1 || !st.LastSuccess {
			t.Fatalf("persisted job after failover = %+v, ok=%v", st, ok)
		}
	})
}
