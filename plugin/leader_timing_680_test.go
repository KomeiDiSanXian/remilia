package plugin

import (
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func TestNewLeaderTimingValidation680(t *testing.T) {
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	base := LeaderConfig{
		Leases: leases,
		Owner:  "node-a",
		NewHost: func() (*Host, error) {
			return nil, nil
		},
	}

	cases := []struct {
		name      string
		cfg       LeaderConfig
		wantErr   string
		wantTTL   time.Duration
		wantRenew time.Duration
		wantRetry time.Duration
	}{
		{
			name:      "zero defaults",
			cfg:       base,
			wantTTL:   30 * time.Second,
			wantRenew: 10 * time.Second,
			wantRetry: 2 * time.Second,
		},
		{
			name:      "explicit valid",
			cfg:       withLeaderTiming(base, time.Second, 100*time.Millisecond, 10*time.Millisecond),
			wantTTL:   time.Second,
			wantRenew: 100 * time.Millisecond,
			wantRetry: 10 * time.Millisecond,
		},
		{
			name:      "zero renew defaults to third",
			cfg:       withLeaderTiming(base, 9*time.Second, 0, 500*time.Millisecond),
			wantTTL:   9 * time.Second,
			wantRenew: 3 * time.Second,
			wantRetry: 500 * time.Millisecond,
		},
		{name: "negative ttl", cfg: withLeaderTiming(base, -time.Second, time.Second, time.Second), wantErr: "ttl"},
		{name: "negative renew", cfg: withLeaderTiming(base, time.Second, -time.Millisecond, time.Second), wantErr: "renew interval"},
		{name: "negative retry", cfg: withLeaderTiming(base, time.Second, 100*time.Millisecond, -time.Millisecond), wantErr: "retry interval"},
		{name: "renew equals ttl", cfg: withLeaderTiming(base, time.Second, time.Second, time.Second), wantErr: "less than ttl"},
		{name: "renew exceeds ttl", cfg: withLeaderTiming(base, time.Second, 5*time.Second, time.Second), wantErr: "less than ttl"},
		{name: "explicit renew exceeds defaulted ttl", cfg: withLeaderTiming(base, 0, 45*time.Second, time.Second), wantErr: "less than ttl"},
		{name: "tiny ttl default renew truncates", cfg: withLeaderTiming(base, 2*time.Nanosecond, 0, time.Second), wantErr: "renew interval"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			leader, err := NewLeader(tc.cfg)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("NewLeader() error = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewLeader() error = %v", err)
			}
			if leader.cfg.TTL != tc.wantTTL || leader.cfg.RenewInterval != tc.wantRenew || leader.cfg.RetryInterval != tc.wantRetry {
				t.Fatalf("normalized timing = (ttl=%s renew=%s retry=%s), want (%s, %s, %s)",
					leader.cfg.TTL, leader.cfg.RenewInterval, leader.cfg.RetryInterval,
					tc.wantTTL, tc.wantRenew, tc.wantRetry)
			}
		})
	}
}

func withLeaderTiming(base LeaderConfig, ttl, renew, retry time.Duration) LeaderConfig {
	base.TTL = ttl
	base.RenewInterval = renew
	base.RetryInterval = retry
	return base
}
