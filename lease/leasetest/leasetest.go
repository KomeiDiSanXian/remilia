// Package leasetest 提供 lease.Assigner 的跨后端行为契约测试套件（#397）。
//
// 每个后端测试在独立命名空间中实现 Backend，然后调用 Run。套件只通过
// lease.Assigner 接口与少量确定性测试钩子观察行为，所有子测试都创建新的
// Backend，避免共享可变状态或依赖测试执行顺序。
package leasetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// Backend 是隔离的租约测试后端。
//
// Open 使用同一存储/命名空间为指定 owner 创建 Assigner；t.Cleanup 负责关闭
// 连接并清理后端数据。Expire 用于模拟 key 的租约失效（过期、删除或服务端
// TTL 到期），使过期接管测试无需依赖真实 sleep。
type Backend interface {
	Open(t *testing.T, owner string) lease.Assigner
	Expire(t *testing.T, key string)
}

// Clock 是可选接口：支持确定性时钟的后端实现它后，套件会验证
// Lease.Expires 使用注入时钟而非真实时间。
type Clock interface {
	Now() time.Time
	Advance(d time.Duration)
}

// Suite 描述一个 lease 后端的契约能力和工厂。
type Suite struct {
	// New 为每个子测试创建隔离 Backend；必须通过 t.Cleanup 清理资源。
	New func(t *testing.T) Backend
	// SupportsExpiryTakeover 表示租约过期/失效后，其他 owner 可以接管并
	// 获得递增 epoch。filelease 基于 OS 锁，TTL 只用于观测，因此为 false。
	SupportsExpiryTakeover bool
	// WatchEvents 表示 Acquire 会让 Watch 产生 Assignment 事件。
	WatchEvents bool
	// WatchClosesOnCancel 表示传给 Watch 的 ctx 取消后返回的 channel 会被关闭。
	WatchClosesOnCancel bool
}

// Run 执行完整契约测试套件。
func Run(t *testing.T, suite Suite) {
	t.Helper()
	if suite.New == nil {
		t.Fatal("leasetest: Suite.New is required")
	}
	t.Run("AcquireRenewReleaseEpoch", func(t *testing.T) {
		testAcquireRenewReleaseEpoch(t, suite)
	})
	t.Run("ValidationAndCancellation", func(t *testing.T) {
		testValidation(t, suite)
	})
	t.Run("ExpiryTakeoverAndStaleFencing", func(t *testing.T) {
		if !suite.SupportsExpiryTakeover {
			t.Log("backend uses lock-based ownership; TTL expiry takeover is N/A")
			return
		}
		testExpiryTakeover(t, suite)
	})
	t.Run("InjectedClockExpires", func(t *testing.T) {
		testInjectedClock(t, suite)
	})
	t.Run("ConcurrentAcquireSingleWinner", func(t *testing.T) {
		testConcurrentAcquire(t, suite)
	})
	t.Run("WatchContract", func(t *testing.T) {
		testWatch(t, suite)
	})
}

func testAcquireRenewReleaseEpoch(t *testing.T, suite Suite) {
	ctx := context.Background()
	b := suite.New(t)
	const key = "account/contract/epoch"
	const ttl = time.Minute

	a := b.Open(t, "owner-a")
	l1, err := a.Acquire(ctx, key, ttl)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if l1.Key != key || l1.Owner == "" || l1.Epoch == 0 || l1.Expires.IsZero() {
		t.Fatalf("unexpected lease: %+v", l1)
	}
	if l1.Expired(l1.Expires.Add(-time.Nanosecond)) {
		t.Fatalf("lease expired before its deadline: %+v", l1)
	}
	if !l1.Expired(l1.Expires) {
		t.Fatalf("lease should be expired at its deadline: %+v", l1)
	}

	if _, err := a.Acquire(ctx, key, ttl); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("second Acquire = %v, want ErrHeld", err)
	}
	other := b.Open(t, "owner-b")
	if _, err := other.Acquire(ctx, key, ttl); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("other owner Acquire = %v, want ErrHeld", err)
	}

	renewed := l1
	renewed.Expires = l1.Expires.Add(ttl)
	if err := a.Renew(ctx, renewed); err != nil {
		t.Fatalf("Renew: %v", err)
	}

	// owner/epoch 必须同时参与校验：伪造 owner 或 epoch 都不能续约/释放。
	badOwner := renewed
	badOwner.Owner = "intruder"
	if err := a.Renew(ctx, badOwner); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew tampered owner = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, badOwner); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release tampered owner = %v, want ErrStale", err)
	}
	badEpoch := renewed
	badEpoch.Epoch++
	if err := a.Renew(ctx, badEpoch); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew tampered epoch = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, badEpoch); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release tampered epoch = %v, want ErrStale", err)
	}

	if err := a.Release(ctx, l1); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := a.Release(ctx, l1); !isStaleOrNotFound(err) {
		t.Fatalf("second Release = %v, want ErrStale or ErrNotFound", err)
	}

	l2, err := a.Acquire(ctx, key, ttl)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	if l2.Epoch <= l1.Epoch {
		t.Fatalf("epoch after reacquire = %d, want > %d", l2.Epoch, l1.Epoch)
	}
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old lease Renew = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old lease Release = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l2); err != nil {
		t.Fatalf("Release l2: %v", err)
	}
}

func testValidation(t *testing.T, suite Suite) {
	ctx := context.Background()
	b := suite.New(t)
	a := b.Open(t, "owner-a")

	if _, err := a.Acquire(ctx, "", time.Minute); err == nil {
		t.Fatal("Acquire empty key returned nil error")
	}
	if _, err := a.Acquire(ctx, "account/contract/validate", 0); err == nil {
		t.Fatal("Acquire zero ttl returned nil error")
	}
	if _, err := a.Acquire(ctx, "account/contract/validate", -time.Second); err == nil {
		t.Fatal("Acquire negative ttl returned nil error")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Acquire(canceled, "account/contract/validate", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire canceled ctx = %v, want context.Canceled", err)
	}
	if ch, err := a.Watch(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch canceled ctx = %v (ch=%v), want context.Canceled", err, ch != nil)
	}

	// 校验失败和取消不得留下租约。
	l, err := a.Acquire(ctx, "account/contract/validate", time.Minute)
	if err != nil {
		t.Fatalf("valid Acquire after rejected attempts: %v", err)
	}
	if err := a.Renew(canceled, l); !errors.Is(err, context.Canceled) {
		t.Fatalf("Renew canceled ctx = %v, want context.Canceled", err)
	}
	if err := a.Release(canceled, l); !errors.Is(err, context.Canceled) {
		t.Fatalf("Release canceled ctx = %v, want context.Canceled", err)
	}
	// 取消的操作不能破坏现有租约。
	next := l
	next.Expires = l.Expires.Add(time.Minute)
	if err := a.Renew(ctx, next); err != nil {
		t.Fatalf("Renew after canceled ops: %v", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release after canceled ops: %v", err)
	}
}

func testExpiryTakeover(t *testing.T, suite Suite) {
	ctx := context.Background()
	b := suite.New(t)
	const key = "account/contract/expiry"

	a := b.Open(t, "owner-a")
	other := b.Open(t, "owner-b")
	l1, err := a.Acquire(ctx, key, time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	b.Expire(t, key)
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew expired lease = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release expired lease = %v, want ErrStale", err)
	}

	l2, err := other.Acquire(ctx, key, time.Minute)
	if err != nil {
		t.Fatalf("Acquire after expiry: %v", err)
	}
	if l2.Epoch <= l1.Epoch {
		t.Fatalf("takeover epoch = %d, want > %d", l2.Epoch, l1.Epoch)
	}
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Renew after takeover = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Release after takeover = %v, want ErrStale", err)
	}
	// 旧 holder 的失败操作不能破坏新 holder 的租约。
	if err := other.Renew(ctx, l2); err != nil {
		t.Fatalf("new owner Renew after stale ops: %v", err)
	}
	if err := other.Release(ctx, l2); err != nil {
		t.Fatalf("new owner Release: %v", err)
	}
}

func testInjectedClock(t *testing.T, suite Suite) {
	b := suite.New(t)
	clock, ok := b.(Clock)
	if !ok {
		t.Log("backend uses server-side real TTL; injected clock assertions N/A")
		return
	}
	ctx := context.Background()
	a := b.Open(t, "owner-a")
	const ttl = time.Minute
	before := clock.Now()
	l, err := a.Acquire(ctx, "account/contract/clock", ttl)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if !l.Expires.Equal(before.Add(ttl)) {
		t.Fatalf("Expires = %v, want %v (injected clock)", l.Expires, before.Add(ttl))
	}
	if l.Expired(clock.Now()) {
		t.Fatalf("lease expired before advance: %+v", l)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release: %v", err)
	}
	clock.Advance(ttl)
	if !l.Expired(clock.Now()) {
		t.Fatalf("lease should be expired at boundary: %+v now=%v", l, clock.Now())
	}
}

func testConcurrentAcquire(t *testing.T, suite Suite) {
	ctx := context.Background()
	b := suite.New(t)
	const (
		key    = "account/contract/concurrent"
		owners = 8
	)
	assigners := make([]lease.Assigner, owners)
	for i := range assigners {
		assigners[i] = b.Open(t, fmt.Sprintf("owner-%d", i))
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]lease.Lease, owners)
	errs := make([]error, owners)
	for i := range owners {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = assigners[i].Acquire(ctx, key, time.Minute)
		}(i)
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, err := range errs {
		if err == nil {
			if winner != -1 {
				t.Fatalf("multiple winners: %d and %d", winner, i)
			}
			winner = i
			if results[i].Key != key || results[i].Owner == "" || results[i].Epoch == 0 {
				t.Fatalf("winner lease = %+v", results[i])
			}
			continue
		}
		if !errors.Is(err, lease.ErrHeld) {
			t.Fatalf("loser %d error = %v, want ErrHeld", i, err)
		}
	}
	if winner == -1 {
		t.Fatal("no concurrent Acquire winner")
	}
	if err := assigners[winner].Release(ctx, results[winner]); err != nil {
		t.Fatalf("winner Release: %v", err)
	}
}

func testWatch(t *testing.T, suite Suite) {
	b := suite.New(t)
	a := b.Open(t, "owner-a")
	key := "account/contract/watch"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := a.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	if suite.WatchEvents {
		l, err := a.Acquire(ctx, key, time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		select {
		case got, ok := <-ch:
			if !ok {
				t.Fatal("Watch channel closed before assignment")
			}
			if got.Key != key || got.Owner != l.Owner || got.Epoch != l.Epoch {
				t.Fatalf("assignment = %+v, want key=%s owner=%s epoch=%d", got, key, l.Owner, l.Epoch)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for watch assignment")
		}
		if err := a.Release(ctx, l); err != nil {
			t.Fatalf("Release: %v", err)
		}
	}

	if suite.WatchClosesOnCancel {
		cancel()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case _, ok := <-ch:
				if !ok {
					return
				}
			case <-deadline.C:
				t.Fatal("Watch channel did not close after context cancellation")
			}
		}
	}
	// 未声明 WatchClosesOnCancel 的后端（memory 共享 watch）由后端专项测试
	// 验证 Close 行为；这里只需取消上下文确保其后台资源可回收。
	cancel()
}

func isStaleOrNotFound(err error) bool {
	return errors.Is(err, lease.ErrStale) || errors.Is(err, lease.ErrNotFound)
}
