package plugin

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// TestLeaderActiveStateVisibleInOnActive 回归 #494：
// OnActive 回调被调用时 Leader.Active() 必须已经为 true（先 setActive 再回调），
// 否则依赖回调同步的观察者会读到陈旧的 inactive 状态。
func TestLeaderActiveStateVisibleInOnActive(t *testing.T) {
	// #729：OnActive 回调顺序在 synctest 气泡内验证（默认 ticker 使用虚拟时钟）。
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		leases := lease.NewMemory()
		t.Cleanup(leases.Close)

		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest("active-order", ScopeCluster),
				Setup: func(*Context) (any, error) {
					return "active-order", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		active := make(chan struct{})
		var seenActive atomic.Bool
		var leader *Leader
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
				seenActive.Store(leader.Active())
				close(active)
			},
		})
		if err != nil {
			t.Fatalf("NewLeader: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- leader.Run(ctx) }()
		select {
		case <-active:
		case <-time.After(5 * time.Second):
			t.Fatal("leader did not become active")
		}
		if !seenActive.Load() {
			t.Fatal("OnActive observed Leader.Active() == false; setActive must run before callback")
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
	})
}
