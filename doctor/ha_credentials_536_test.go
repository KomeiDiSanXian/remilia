package doctor

import (
	"context"
	"sync"
	"testing"
)

type recordingProbe struct {
	mu    sync.Mutex
	redis []RedisConfig
	etcd  []EtcdConfig
}

func (p *recordingProbe) Redis(_ context.Context, cfg RedisConfig) (RedisInfo, error) {
	p.mu.Lock()
	p.redis = append(p.redis, cfg)
	p.mu.Unlock()
	return RedisInfo{Version: "7.2"}, nil
}

func (p *recordingProbe) Etcd(_ context.Context, cfg EtcdConfig) error {
	p.mu.Lock()
	p.etcd = append(p.etcd, cfg)
	p.mu.Unlock()
	return nil
}

// TestDoctorNodeModeRedisCredentialsConsistency 回归 #536：doctor 对
// state/spool/outbox 的 Redis 探测必须使用共享 Redis 凭据；etcd 租约凭据
// 只发给 etcd 探测，绝不出现在 Redis 探测配置中。
func TestDoctorNodeModeRedisCredentialsConsistency(t *testing.T) {
	cases := []struct {
		name      string
		redisUser string
		redisPass string
		leaseUser string
		leasePass string
	}{
		{name: "explicit shared credentials", redisUser: "shared-user", redisPass: "shared-pass", leaseUser: "etcd-user", leasePass: "etcd-pass"},
		{name: "no redis credentials", leaseUser: "etcd-user", leasePass: "etcd-pass"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput(t)
			in.Config.State = StateBackend{Backend: "redis", Addr: "redis.internal:6379", Username: tc.redisUser, Password: tc.redisPass}
			in.Config.Spool = SpoolBackend{Backend: "redis", Addr: "redis.internal:6379", Username: tc.redisUser, Password: tc.redisPass}
			in.Config.Outbox = OutboxBackend{Backend: "redis", Addr: "redis.internal:6379", Username: tc.redisUser, Password: tc.redisPass}
			in.Config.Lease = LeaseBackend{
				Backend:   "etcd",
				Endpoints: []string{"etcd.internal:2379"},
				Username:  tc.leaseUser,
				Password:  tc.leasePass,
			}
			probe := &recordingProbe{}
			in.Probe = probe
			report := Run(context.Background(), in)
			for _, name := range []string{"state-backend", "spool", "outbox", "lease-backend"} {
				if check := findCheck(t, report, name); check.Status != StatusPass {
					t.Fatalf("%s = %+v", name, check)
				}
			}
			if len(probe.redis) < 3 {
				t.Fatalf("redis probes = %d, want at least state/spool/outbox", len(probe.redis))
			}
			for _, cfg := range probe.redis {
				if cfg.Username != tc.redisUser || cfg.Password != tc.redisPass {
					t.Fatalf("redis probe credentials = %q/%q, want %q/%q", cfg.Username, cfg.Password, tc.redisUser, tc.redisPass)
				}
				if cfg.Username == tc.leaseUser && cfg.Password == tc.leasePass {
					t.Fatalf("etcd lease credentials sent to redis probe: %q/%q", cfg.Username, cfg.Password)
				}
			}
			if len(probe.etcd) != 1 {
				t.Fatalf("etcd probes = %d, want 1", len(probe.etcd))
			}
			if probe.etcd[0].Username != tc.leaseUser || probe.etcd[0].Password != tc.leasePass {
				t.Fatalf("etcd probe credentials = %q/%q, want %q/%q",
					probe.etcd[0].Username, probe.etcd[0].Password, tc.leaseUser, tc.leasePass)
			}
		})
	}
}
