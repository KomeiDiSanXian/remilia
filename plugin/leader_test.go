package plugin

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestLeaderGatesClusterHost(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leases := lease.NewMemory()
	defer leases.Close()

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

	newLeader := func() *Leader {
		t.Helper()
		l, err := NewLeader(LeaderConfig{
			Leases:        leases,
			Owner:         "node-a",
			TTL:           time.Second,
			RenewInterval: 100 * time.Millisecond,
			RetryInterval: 10 * time.Millisecond,
			NewHost: func() (*Host, error) {
				return NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
			},
		})
		if err != nil {
			t.Fatalf("NewLeader: %v", err)
		}
		return l
	}

	first := newLeader()
	firstDone := make(chan error, 1)
	go func() { firstDone <- first.Run(ctx) }()
	waitFor(t, "first leader", first.Active)
	if starts.Load() != 1 || activates.Load() != 1 {
		t.Fatalf("starts/activates = %d/%d, want 1/1", starts.Load(), activates.Load())
	}

	secondCtx, secondCancel := context.WithCancel(context.Background())
	defer secondCancel()
	second := newLeader()
	secondDone := make(chan error, 1)
	go func() { secondDone <- second.Run(secondCtx) }()
	time.Sleep(100 * time.Millisecond)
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
	waitFor(t, "host stop", func() bool { return stops.Load() == 1 })
	waitFor(t, "second leader takeover", second.Active)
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
	waitFor(t, "second stop", func() bool { return stops.Load() == 2 })
}

func TestNewLeaderValidation(t *testing.T) {
	if _, err := NewLeader(LeaderConfig{}); err == nil {
		t.Fatal("missing lease assigner should fail")
	}
	if _, err := NewLeader(LeaderConfig{Leases: lease.NewMemory()}); err == nil {
		t.Fatal("missing owner should fail")
	}
	if _, err := NewLeader(LeaderConfig{Leases: lease.NewMemory(), Owner: "n"}); err == nil {
		t.Fatal("missing host factory should fail")
	}
}
