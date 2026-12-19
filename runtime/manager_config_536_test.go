package runtime

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// TestAccountManagerLeaseConfigValidation 回归 #536：runtime manager 必须
// 拒绝非法 TTL/renew/grace 配置，不再静默替换 30s TTL 或接受 renew>=ttl。
func TestAccountManagerLeaseConfigValidation(t *testing.T) {
	unused := func(identity.AccountRef) (*Runtime, error) {
		return nil, errors.New("runtime factory should not be called")
	}
	valid := []struct {
		name  string
		ttl   time.Duration
		renew time.Duration
		grace time.Duration
	}{
		{name: "documented config defaults", ttl: 10 * time.Second, renew: 3 * time.Second, grace: 0},
		{name: "grace below ttl", ttl: 10 * time.Second, renew: 9 * time.Second, grace: 9 * time.Second},
		{name: "renew near ttl", ttl: time.Second, renew: 999 * time.Millisecond, grace: 0},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			m, err := NewAccountManager(ManagerConfig{
				Leases:         lease.NewMemory(),
				LeaseTTL:       tc.ttl,
				RenewInterval:  tc.renew,
				SelfFenceGrace: tc.grace,
				NewRuntime:     unused,
			})
			if err != nil {
				t.Fatalf("NewAccountManager: %v", err)
			}
			if m.cfg.LeaseTTL != tc.ttl || m.cfg.RenewInterval != tc.renew || m.cfg.SelfFenceGrace != tc.grace {
				t.Fatalf("manager rewrote lease timings: %s/%s/%s, want %s/%s/%s",
					m.cfg.LeaseTTL, m.cfg.RenewInterval, m.cfg.SelfFenceGrace, tc.ttl, tc.renew, tc.grace)
			}
		})
	}

	invalid := []struct {
		name    string
		ttl     time.Duration
		renew   time.Duration
		grace   time.Duration
		wantErr string
	}{
		{name: "zero ttl", ttl: 0, renew: 3 * time.Second, wantErr: "ttl"},
		{name: "negative ttl", ttl: -time.Second, renew: 100 * time.Millisecond, wantErr: "ttl"},
		{name: "zero renew", ttl: 10 * time.Second, renew: 0, wantErr: "renew"},
		{name: "negative renew", ttl: 10 * time.Second, renew: -time.Second, wantErr: "renew"},
		{name: "renew equals ttl", ttl: 10 * time.Second, renew: 10 * time.Second, wantErr: "less than lease ttl"},
		{name: "renew after ttl", ttl: 10 * time.Second, renew: 30 * time.Second, grace: 60 * time.Second, wantErr: "less than lease ttl"},
		{name: "negative grace", ttl: 10 * time.Second, renew: 3 * time.Second, grace: -time.Second, wantErr: "grace"},
		{name: "grace equals ttl", ttl: 10 * time.Second, renew: 3 * time.Second, grace: 10 * time.Second, wantErr: "grace"},
		{name: "grace after ttl", ttl: 10 * time.Second, renew: 3 * time.Second, grace: 60 * time.Second, wantErr: "grace"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, err := NewAccountManager(ManagerConfig{
				Leases:         lease.NewMemory(),
				LeaseTTL:       tc.ttl,
				RenewInterval:  tc.renew,
				SelfFenceGrace: tc.grace,
				NewRuntime:     unused,
			})
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err, tc.wantErr)
			}
		})
	}
}

type recordingRenewLease struct {
	acquired chan time.Duration
	renewed  chan lease.Lease
}

func (l *recordingRenewLease) Acquire(_ context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	select {
	case l.acquired <- ttl:
	default:
	}
	return lease.Lease{Key: key, Owner: "owner-a", Epoch: 1}, nil
}

func (l *recordingRenewLease) Renew(_ context.Context, got lease.Lease) error {
	select {
	case l.renewed <- got:
	default:
	}
	return nil
}

func (l *recordingRenewLease) Release(context.Context, lease.Lease) error { return nil }

func (l *recordingRenewLease) Watch(context.Context) (<-chan lease.Assignment, error) {
	ch := make(chan lease.Assignment)
	close(ch)
	return ch, nil
}

// TestAccountManagerRenewsBeforeExpiryWithConfiguredTimings 回归 #536：
// manager 按显式 RenewInterval 安排 ticker，并在续约时用 LeaseTTL 计算新
// 过期时间；{ttl:10s, renew:3s} 的首次续约发生在过期之前。
func TestAccountManagerRenewsBeforeExpiryWithConfiguredTimings(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	factory := func(account identity.AccountRef) (*Runtime, error) {
		return New(Config{
			Account: account,
			Sources: []transport.Source{mock.NewSource(account)},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var clockNS atomic.Int64
	clockNS.Store(base.UnixNano())
	now := func() time.Time { return time.Unix(0, clockNS.Load()).UTC() }
	leases := &recordingRenewLease{
		acquired: make(chan time.Duration, 1),
		renewed:  make(chan lease.Lease, 1),
	}
	ticker := newManagerManualTicker()
	tickerDurations := make(chan time.Duration, 1)
	m, err := newAccountManagerWithHooks(ManagerConfig{
		Leases:        leases,
		LeaseTTL:      10 * time.Second,
		RenewInterval: 3 * time.Second,
		NewRuntime:    factory,
	}, managerHooks{
		now: now,
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			select {
			case tickerDurations <- d:
			default:
			}
			return ticker.source(d)
		},
	})
	if err != nil {
		t.Fatalf("newAccountManagerWithHooks: %v", err)
	}
	if err := m.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case ttl := <-leases.acquired:
		if ttl != 10*time.Second {
			t.Fatalf("acquire ttl = %s, want 10s", ttl)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for acquire (deadlock guard)")
	}
	select {
	case got := <-tickerDurations:
		if got != 3*time.Second {
			t.Fatalf("renew ticker interval = %s, want 3s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for renew ticker (deadlock guard)")
	}
	// 首次续约在 3s 触发，早于 10s 租约过期。
	renewAt := base.Add(3 * time.Second)
	clockNS.Store(renewAt.UnixNano())
	ticker.Tick()
	var renewed lease.Lease
	select {
	case renewed = <-leases.renewed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for renewal (deadlock guard)")
	}
	if !renewAt.Before(base.Add(10 * time.Second)) {
		t.Fatal("test timing precondition violated: renewal must happen before original expiry")
	}
	if want := renewAt.Add(10 * time.Second); !renewed.Expires.Equal(want) {
		t.Fatalf("renewed expiry = %s, want %s (now + lease ttl)", renewed.Expires, want)
	}
	if len(m.Accounts()) != 1 {
		t.Fatalf("accounts after renewal = %d, want 1", len(m.Accounts()))
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitManagerSignal(t, "renew ticker stop", ticker.Stopped())
}
