package plugin

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

type leaderTestLeases struct {
	mu     sync.Mutex
	held   bool
	epoch  uint64
	heldBy string
}

func (l *leaderTestLeases) Acquire(ctx context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	if err := ctx.Err(); err != nil {
		return lease.Lease{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held {
		return lease.Lease{}, lease.ErrHeld
	}
	l.held = true
	l.epoch++
	l.heldBy = "cluster-owner"
	return lease.Lease{
		Key:     key,
		Owner:   l.heldBy,
		Epoch:   l.epoch,
		Expires: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(ttl),
	}, nil
}

func (l *leaderTestLeases) Renew(ctx context.Context, in lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held || in.Epoch != l.epoch || in.Owner != l.heldBy {
		return lease.ErrStale
	}
	if !in.Expires.After(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		return lease.ErrStale
	}
	return nil
}

func (l *leaderTestLeases) Release(ctx context.Context, in lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held || in.Epoch != l.epoch || in.Owner != l.heldBy {
		return lease.ErrStale
	}
	l.held = false
	return nil
}

func (l *leaderTestLeases) Watch(ctx context.Context) (<-chan lease.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan lease.Assignment)
	close(ch)
	return ch, nil
}

func neverTickingSource(time.Duration) (<-chan time.Time, func()) {
	return make(chan time.Time), func() {}
}

func waitLeaderChannel(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

func TestLeaderGatesClusterHost(t *testing.T) {
	// #729：Leader 租约门控主机与切换路径使用注入时钟/手动 ticker，在 synctest 气泡内验证。
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		leases := &leaderTestLeases{}

		reg := NewRegistry()
		var starts, stops, activates atomic.Int32
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("singleton", ScopeCluster),
				Setup: func(*Context) (any, error) {
					starts.Add(1)
					return "singleton", nil
				},
				Activate: func(*Context) error {
					activates.Add(1)
					return nil
				},
				Teardown: func(*Context) error {
					stops.Add(1)
					return nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		firstActive := make(chan struct{})
		var firstActiveOnce sync.Once
		first, err := newLeaderWithHooks(LeaderConfig{
			Leases:        leases,
			Owner:         "node-a",
			TTL:           time.Second,
			RenewInterval: 100 * time.Millisecond,
			RetryInterval: 10 * time.Millisecond,
			NewHost: func() (*Host, error) {
				return NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
			},
			OnActive: func(*Host) { firstActiveOnce.Do(func() { close(firstActive) }) },
		}, leaderHooks{
			now:       func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
			newTicker: neverTickingSource,
		})
		if err != nil {
			t.Fatalf("NewLeader first: %v", err)
		}
		firstDone := make(chan error, 1)
		go func() { firstDone <- first.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
		})
		waitLeaderChannel(t, "first leader active", firstActive)
		if starts.Load() != 1 || activates.Load() != 1 {
			t.Fatalf("starts/activates = %d/%d, want 1/1", starts.Load(), activates.Load())
		}

		secondCtx, secondCancel := context.WithCancel(context.Background())
		t.Cleanup(secondCancel)
		retryWaiting := make(chan struct{})
		retryRelease := make(chan struct{})
		var retryOnce sync.Once
		releaseRetry := func() { retryOnce.Do(func() { close(retryRelease) }) }
		t.Cleanup(releaseRetry)
		secondActive := make(chan struct{})
		var secondActiveOnce sync.Once
		second, err := newLeaderWithHooks(LeaderConfig{
			Leases:        leases,
			Owner:         "node-b",
			TTL:           time.Second,
			RenewInterval: 100 * time.Millisecond,
			RetryInterval: 10 * time.Millisecond,
			NewHost: func() (*Host, error) {
				return NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
			},
			OnActive: func(*Host) { secondActiveOnce.Do(func() { close(secondActive) }) },
		}, leaderHooks{
			now:       func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
			newTicker: neverTickingSource,
			sleepFn: func(sleepCtx context.Context, _ time.Duration) bool {
				select {
				case <-retryWaiting:
				default:
					close(retryWaiting)
				}
				select {
				case <-sleepCtx.Done():
					return false
				case <-retryRelease:
					return true
				}
			},
		})
		if err != nil {
			t.Fatalf("NewLeader second: %v", err)
		}
		secondDone := make(chan error, 1)
		go func() { secondDone <- second.Run(secondCtx) }()
		waitLeaderChannel(t, "second leader retry wait", retryWaiting)
		if second.Active() {
			t.Fatal("second leader must not be active while first holds the lease")
		}
		if starts.Load() != 1 {
			t.Fatalf("starts while held = %d, want 1", starts.Load())
		}
		if activates.Load() != 1 {
			t.Fatalf("activates while held = %d, want 1", activates.Load())
		}

		cancel()
		if err := <-firstDone; err != nil {
			t.Fatalf("first Run: %v", err)
		}
		if stops.Load() != 1 {
			t.Fatalf("stops after first release = %d, want 1", stops.Load())
		}
		releaseRetry()
		waitLeaderChannel(t, "second leader takeover", secondActive)
		if starts.Load() != 2 {
			t.Fatalf("starts after takeover = %d, want 2", starts.Load())
		}
		if activates.Load() != 2 {
			t.Fatalf("activates after takeover = %d, want 2", activates.Load())
		}
		secondCancel()
		if err := <-secondDone; err != nil {
			t.Fatalf("second Run: %v", err)
		}
		if stops.Load() != 2 {
			t.Fatalf("stops after second release = %d, want 2", stops.Load())
		}
	})
}

func TestNewLeaderValidation(t *testing.T) {
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	if _, err := NewLeader(LeaderConfig{}); err == nil {
		t.Fatal("missing lease assigner should fail")
	}
	if _, err := NewLeader(LeaderConfig{Leases: leases}); err == nil {
		t.Fatal("missing owner should fail")
	}
	if _, err := NewLeader(LeaderConfig{Leases: leases, Owner: "n"}); err == nil {
		t.Fatal("missing host factory should fail")
	}
}
