package plugin

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func waitChannel(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestLeaderRunStopsHostAndLeavesNoGoroutines 验证 plugin.Leader.Run 在
// ctx 取消后释放 cluster host、退出 renew 循环且不留下后台 goroutine。
func TestLeaderRunStopsHostAndLeavesNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)

	reg := NewRegistry()
	var starts, stops atomic.Int32
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("singleton", ScopeCluster),
			Setup: func(*Context) (any, error) {
				starts.Add(1)
				return "singleton", nil
			},
			Teardown: func(*Context) error {
				stops.Add(1)
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	active := make(chan struct{})
	inactive := make(chan struct{})
	leader, err := NewLeader(LeaderConfig{
		Leases:        leases,
		Owner:         "node-a",
		TTL:           time.Hour,
		RenewInterval: 10 * time.Minute,
		RetryInterval: time.Hour,
		NewHost: func() (*Host, error) {
			return NewHost(HostConfig{Scope: ScopeCluster, Registry: reg})
		},
		OnActive: func(*Host) {
			select {
			case <-active:
			default:
				close(active)
			}
		},
		OnInactive: func(*Host) {
			select {
			case <-inactive:
			default:
				close(inactive)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewLeader: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- leader.Run(ctx) }()
	waitChannel(t, "leader active", active)
	if !leader.Active() {
		t.Fatal("leader not active after OnActive")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Leader.Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Leader.Run did not stop after cancel")
	}
	waitChannel(t, "leader inactive", inactive)
	if leader.Active() {
		t.Fatal("leader still active after Run returned")
	}
	if starts.Load() != 1 || stops.Load() != 1 {
		t.Fatalf("starts/stops = %d/%d, want 1/1", starts.Load(), stops.Load())
	}
}

// TestHostTimeoutCleanupLeavesNoGoroutines 覆盖 Host 的 Setup/Activate 超时
// 路径：超时返回后迟到 goroutine 最终退出，Host.Stop 后不留下泄漏。
func TestHostTimeoutCleanupLeavesNoGoroutines(t *testing.T) {
	t.Run("setup timeout", func(t *testing.T) {
		leaktest.Check(t)
		release := make(chan struct{})
		lateDone := make(chan struct{})
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("slow-setup", ScopeNode),
				Setup: func(*Context) (any, error) {
					<-release
					close(lateDone)
					return "slow", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, SetupTimeout: 30 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(context.Background()); err == nil {
			t.Fatal("Start accepted timed-out setup")
		}
		close(release)
		waitChannel(t, "late setup exit", lateDone)
		if err := h.Stop(context.Background()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})

	t.Run("activate timeout", func(t *testing.T) {
		leaktest.Check(t)
		release := make(chan struct{})
		lateDone := make(chan struct{})
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("slow-activate", ScopeNode),
				Setup:    func(*Context) (any, error) { return "ok", nil },
				Activate: func(*Context) error {
					<-release
					close(lateDone)
					return nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg, SetupTimeout: 30 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(context.Background()); err == nil {
			t.Fatal("Start accepted timed-out activate")
		}
		close(release)
		waitChannel(t, "late activate exit", lateDone)
		if err := h.Stop(context.Background()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// TestHostStopRunsTeardownAndReleasesPluginGoroutines 验证 Host.Stop 会调用
// Teardown/Close，使插件在 Setup 启动的后台 goroutine 确定性退出。
func TestHostStopRunsTeardownAndReleasesPluginGoroutines(t *testing.T) {
	leaktest.Check(t)
	stopCh := make(chan struct{})
	workerDone := make(chan struct{})
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("worker", ScopeNode),
			Setup: func(*Context) (any, error) {
				go func() {
					defer close(workerDone)
					<-stopCh
				}()
				return "worker", nil
			},
			Teardown: func(*Context) error {
				close(stopCh)
				return nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitChannel(t, "plugin worker exit", workerDone)
}
