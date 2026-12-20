package plugin

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

type leaderValidationAssigner680 struct {
	calls atomic.Int32
}

func (a *leaderValidationAssigner680) Acquire(context.Context, string, time.Duration) (lease.Lease, error) {
	a.calls.Add(1)
	return lease.Lease{}, errors.New("unexpected Acquire on construction")
}

func (a *leaderValidationAssigner680) Renew(context.Context, lease.Lease) error {
	a.calls.Add(1)
	return errors.New("unexpected Renew on construction")
}

func (a *leaderValidationAssigner680) Release(context.Context, lease.Lease) error {
	a.calls.Add(1)
	return errors.New("unexpected Release on construction")
}

func (a *leaderValidationAssigner680) Watch(context.Context) (<-chan lease.Assignment, error) {
	a.calls.Add(1)
	return nil, errors.New("unexpected Watch on construction")
}

func leaderConfigForValidation680(leases lease.Assigner) LeaderConfig {
	return LeaderConfig{
		Leases:  leases,
		Owner:   "node-a",
		NewHost: func() (*Host, error) { return nil, errors.New("host factory must not run") },
	}
}

// TestNewLeaderValidationDefaultsEqualityAndBoundaries680 回归 #680：
// NewLeader 与 runtime.NewAccountManager 一致校验租约时间关系，拒绝
// RenewInterval >= TTL 与负值/极小 TTL 无效组合，同时保留零值默认语义。
func TestNewLeaderValidationDefaultsEqualityAndBoundaries680(t *testing.T) {
	valid := []struct {
		name      string
		ttl       time.Duration
		renew     time.Duration
		retry     time.Duration
		wantTTL   time.Duration
		wantRenew time.Duration
		wantRetry time.Duration
	}{
		{
			name: "zero defaults", ttl: 0, renew: 0, retry: 0,
			wantTTL: 30 * time.Second, wantRenew: 10 * time.Second, wantRetry: 2 * time.Second,
		},
		{
			name: "explicit valid preserved", ttl: time.Second, renew: 100 * time.Millisecond, retry: 50 * time.Millisecond,
			wantTTL: time.Second, wantRenew: 100 * time.Millisecond, wantRetry: 50 * time.Millisecond,
		},
		{
			name: "renew below ttl boundary", ttl: time.Second, renew: 999 * time.Millisecond, retry: time.Nanosecond,
			wantTTL: time.Second, wantRenew: 999 * time.Millisecond, wantRetry: time.Nanosecond,
		},
		{
			name: "ttl defaults renew and retry", ttl: 3 * time.Second, renew: 0, retry: 0,
			wantTTL: 3 * time.Second, wantRenew: time.Second, wantRetry: 2 * time.Second,
		},
		{
			name: "renew explicit with default ttl", ttl: 0, renew: 5 * time.Second, retry: 0,
			wantTTL: 30 * time.Second, wantRenew: 5 * time.Second, wantRetry: 2 * time.Second,
		},
		{
			name: "tiny ttl clamps default renew to positive", ttl: 2 * time.Nanosecond, renew: 0, retry: 0,
			wantTTL: 2 * time.Nanosecond, wantRenew: time.Nanosecond, wantRetry: 2 * time.Second,
		},
		{
			name: "three nanosecond ttl default renew", ttl: 3 * time.Nanosecond, renew: 0, retry: 0,
			wantTTL: 3 * time.Nanosecond, wantRenew: time.Nanosecond, wantRetry: 2 * time.Second,
		},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			leases := &leaderValidationAssigner680{}
			var hostCalls atomic.Int32
			cfg := leaderConfigForValidation680(leases)
			cfg.TTL, cfg.RenewInterval, cfg.RetryInterval = tc.ttl, tc.renew, tc.retry
			cfg.NewHost = func() (*Host, error) {
				hostCalls.Add(1)
				return nil, errors.New("host factory must not run")
			}
			leader, err := NewLeader(cfg)
			if err != nil {
				t.Fatalf("NewLeader: %v", err)
			}
			if leader.cfg.TTL != tc.wantTTL || leader.cfg.RenewInterval != tc.wantRenew || leader.cfg.RetryInterval != tc.wantRetry {
				t.Fatalf("resolved timings = ttl:%s renew:%s retry:%s, want ttl:%s renew:%s retry:%s",
					leader.cfg.TTL, leader.cfg.RenewInterval, leader.cfg.RetryInterval,
					tc.wantTTL, tc.wantRenew, tc.wantRetry)
			}
			if leader.cfg.RenewInterval <= 0 || leader.cfg.RenewInterval >= leader.cfg.TTL {
				t.Fatalf("invalid resolved renew relation: renew=%s ttl=%s", leader.cfg.RenewInterval, leader.cfg.TTL)
			}
			if leases.calls.Load() != 0 || hostCalls.Load() != 0 {
				t.Fatalf("construction side effects: assigner=%d host=%d, want 0/0", leases.calls.Load(), hostCalls.Load())
			}
		})
	}

	invalid := []struct {
		name    string
		ttl     time.Duration
		renew   time.Duration
		retry   time.Duration
		wantErr string
	}{
		{name: "negative ttl", ttl: -time.Nanosecond, wantErr: "ttl must not be negative"},
		{name: "negative ttl second", ttl: -time.Second, renew: 100 * time.Millisecond, wantErr: "ttl must not be negative"},
		{name: "negative renew", ttl: time.Second, renew: -time.Nanosecond, wantErr: "renew interval must not be negative"},
		{name: "negative renew with zero ttl", ttl: 0, renew: -time.Second, wantErr: "renew interval must not be negative"},
		{name: "negative retry", ttl: time.Second, renew: 100 * time.Millisecond, retry: -time.Nanosecond, wantErr: "retry interval must not be negative"},
		{name: "renew equals ttl", ttl: time.Second, renew: time.Second, wantErr: "less than leader ttl"},
		{name: "renew greater ttl", ttl: time.Second, renew: 5 * time.Second, wantErr: "less than leader ttl"},
		{name: "explicit renew exceeds default ttl", ttl: 0, renew: 30 * time.Second, wantErr: "less than leader ttl"},
		{name: "tiny ttl one nanosecond default", ttl: time.Nanosecond, renew: 0, wantErr: "less than leader ttl"},
		{name: "tiny ttl equal explicit renew", ttl: 2 * time.Nanosecond, renew: 2 * time.Nanosecond, wantErr: "less than leader ttl"},
		{name: "tiny ttl greater explicit renew", ttl: 2 * time.Nanosecond, renew: 3 * time.Nanosecond, wantErr: "less than leader ttl"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			leases := &leaderValidationAssigner680{}
			var hostCalls atomic.Int32
			cfg := leaderConfigForValidation680(leases)
			cfg.TTL, cfg.RenewInterval, cfg.RetryInterval = tc.ttl, tc.renew, tc.retry
			cfg.NewHost = func() (*Host, error) {
				hostCalls.Add(1)
				return nil, errors.New("host factory must not run")
			}
			leader, err := NewLeader(cfg)
			if err == nil {
				t.Fatal("NewLeader accepted invalid leader timing config")
			}
			if leader != nil {
				t.Fatalf("NewLeader returned non-nil leader with error: %+v", leader)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if leases.calls.Load() != 0 || hostCalls.Load() != 0 {
				t.Fatalf("invalid construction side effects: assigner=%d host=%d, want 0/0", leases.calls.Load(), hostCalls.Load())
			}
			_, secondErr := NewLeader(cfg)
			if secondErr == nil || secondErr.Error() != err.Error() {
				t.Fatalf("repeated NewLeader error = %v, want %q", secondErr, err.Error())
			}
		})
	}
}
