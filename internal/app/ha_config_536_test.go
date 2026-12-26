package app

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const leaseConfigBase = `
version: 1
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`

func leaseConfigBody(lease string) string {
	return leaseConfigBase + "ha:\n  mode: process\n  lease:\n    backend: memory\n" + lease
}

// TestLeaseConfigValidation 回归 #536：租约时序非法值必须在解析/校验阶段
// 失败并给出明确字段路径，合法值与默认值保持文档语义。
func TestLeaseConfigValidation(t *testing.T) {
	cfg, err := ParseConfig([]byte(leaseConfigBase))
	if err != nil {
		t.Fatalf("ParseConfig defaults: %v", err)
	}
	if cfg.HA.Lease.TTL != "10s" || cfg.HA.Lease.Renew != "3s" || cfg.HA.Lease.Grace != "0s" {
		t.Fatalf("lease defaults = %s/%s/%s, want 10s/3s/0s", cfg.HA.Lease.TTL, cfg.HA.Lease.Renew, cfg.HA.Lease.Grace)
	}

	cases := []struct {
		name    string
		lease   string
		want    []string
		wantErr bool
	}{
		{name: "valid explicit", lease: "    ttl: 20s\n    renew: 5s\n    grace: 2s\n"},
		{name: "valid grace below ttl", lease: "    ttl: 10s\n    renew: 3s\n    grace: 9s\n"},
		{
			name:    "invalid ttl duration",
			lease:   "    ttl: soon\n",
			wantErr: true,
			want:    []string{"ha.lease.ttl", "invalid duration"},
		},
		{
			name:    "invalid renew duration",
			lease:   "    ttl: 10s\n    renew: nope\n",
			wantErr: true,
			want:    []string{"ha.lease.renew", "invalid duration"},
		},
		{
			name:    "invalid grace duration",
			lease:   "    ttl: 10s\n    renew: 3s\n    grace: bad\n",
			wantErr: true,
			want:    []string{"ha.lease.grace", "invalid duration"},
		},
		{
			name:    "zero ttl",
			lease:   "    ttl: 0s\n",
			wantErr: true,
			want:    []string{"ha.lease.ttl", "> 0"},
		},
		{
			name:    "negative ttl",
			lease:   "    ttl: -1s\n",
			wantErr: true,
			want:    []string{"ha.lease.ttl", "> 0"},
		},
		{
			name:    "zero renew",
			lease:   "    ttl: 10s\n    renew: 0s\n",
			wantErr: true,
			want:    []string{"ha.lease.renew", "> 0"},
		},
		{
			name:    "negative renew",
			lease:   "    ttl: 10s\n    renew: -1s\n",
			wantErr: true,
			want:    []string{"ha.lease.renew", "> 0"},
		},
		{
			name:    "negative grace",
			lease:   "    ttl: 10s\n    renew: 3s\n    grace: -5s\n",
			wantErr: true,
			want:    []string{"ha.lease.grace", ">= 0"},
		},
		{
			name:    "renew equals ttl",
			lease:   "    ttl: 10s\n    renew: 10s\n",
			wantErr: true,
			want:    []string{"ha.lease.renew", "ha.lease.ttl", "less than"},
		},
		{
			name:    "renew after ttl",
			lease:   "    ttl: 10s\n    renew: 30s\n    grace: 60s\n",
			wantErr: true,
			want:    []string{"ha.lease.renew", "ha.lease.ttl", "less than"},
		},
		{
			name:    "grace equals ttl",
			lease:   "    ttl: 10s\n    renew: 3s\n    grace: 10s\n",
			wantErr: true,
			want:    []string{"ha.lease.grace", "ha.lease.ttl", "less than"},
		},
		{
			name:    "grace after ttl",
			lease:   "    ttl: 10s\n    renew: 3s\n    grace: 60s\n",
			wantErr: true,
			want:    []string{"ha.lease.grace", "ha.lease.ttl", "less than"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(leaseConfigBody(tc.lease)))
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("ParseConfig: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected validation error")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want substring %q", err, want)
				}
			}
		})
	}
}

// TestNodeModeSharedRedisValidation 回归 #536：node 模式共享 Redis 地址必须
// 一致；lease 与共享 Redis 使用不同地址时必须显式配置 ha.spool 凭据。
func TestNodeModeSharedRedisValidation(t *testing.T) {
	base := func(extra string) string {
		return `
version: 1
state: {backend: redis}
ha:
  mode: node
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"], username: etcd-user, password: etcd-pass}
  spool: {backend: redis, addr: "redis-a.internal:6379"}
  outbox: {backend: redis}
` + extra + `
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	}
	if _, err := ParseConfig([]byte(base(""))); err != nil {
		t.Fatalf("shared defaults should pass: %v", err)
	}
	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "state address mismatch",
			body: strings.Replace(base(""), "state: {backend: redis}", "state: {backend: redis, addr: \"redis-b.internal:6379\"}", 1),
			want: []string{"state.addr", "ha.spool.addr"},
		},
		{
			name: "outbox address mismatch",
			body: strings.Replace(base(""), "outbox: {backend: redis}", "outbox: {backend: redis, addr: \"redis-b.internal:6379\"}", 1),
			want: []string{"ha.outbox.addr", "ha.spool.addr"},
		},
		{
			name: "identity address mismatch",
			body: base("identity: {enabled: true, backend: redis, addr: \"redis-b.internal:6379\"}\n"),
			want: []string{"identity.addr", "ha.spool.addr"},
		},
		{
			name: "identity loopback rejected",
			body: base("identity: {enabled: true, backend: redis, addr: \"127.0.0.1:6379\"}\n"),
			want: []string{"identity.addr", "loopback"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.body))
			if err == nil {
				t.Fatal("expected validation error")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want substring %q", err, want)
				}
			}
		})
	}

	separateLease := func(spoolCreds string) string {
		return `
version: 1
state: {backend: redis}
ha:
  mode: node
  profile: standard
  lease:
    backend: redis
    addr: lease-redis.internal:6379
    username: lease-user
    password: lease-pass
    allow_unsafe_redis: true
  spool:
    backend: redis
    addr: redis-a.internal:6379
` + spoolCreds + `  outbox: {backend: redis}
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	}
	if _, err := ParseConfig([]byte(separateLease(""))); err == nil {
		t.Fatal("separate lease Redis without explicit shared credentials should fail")
	} else if !strings.Contains(err.Error(), "ha.lease.addr") || !strings.Contains(err.Error(), "ha.spool.username/password") {
		t.Fatalf("separate lease error = %q, want path and explicit credential hint", err)
	}
	cfg, err := ParseConfig([]byte(separateLease("    username: spool-user\n    password: spool-pass\n")))
	if err != nil {
		t.Fatalf("separate lease Redis with explicit spool credentials: %v", err)
	}
	if user, pass := cfg.RedisCredentials(); user != "spool-user" || pass != "spool-pass" {
		t.Fatalf("shared credentials = %q/%q, want spool-user/spool-pass", user, pass)
	}
	if cfg.HA.Lease.Username != "lease-user" || cfg.HA.Lease.Password != "lease-pass" {
		t.Fatalf("lease credentials changed: %q/%q", cfg.HA.Lease.Username, cfg.HA.Lease.Password)
	}
}

func nodeRedisConfig(addr, leaseBackend string, sharedCreds bool) *Config {
	lease := LeaseConfig{
		Backend:  leaseBackend,
		Username: leaseBackend + "-user",
		Password: leaseBackend + "-pass",
	}
	switch leaseBackend {
	case "etcd":
		lease.Endpoints = []string{"etcd.internal:2379"}
	case "k8s":
		lease.Namespace = "default"
	}
	cfg := &Config{
		Version: 1,
		HA: HAConfig{
			Mode:    "node",
			Profile: "strict",
			Lease:   lease,
			Spool:   SpoolConfig{Backend: "redis", Addr: addr},
			Outbox:  OutboxConfig{Backend: "redis", Addr: addr},
		},
		State:    StateConfig{Backend: "redis", Addr: addr},
		Identity: IdentityConfig{Enabled: true, Backend: "redis", Addr: addr},
	}
	if sharedCreds {
		cfg.HA.Spool.Username = "shared-user"
		cfg.HA.Spool.Password = "shared-pass"
	}
	return cfg
}

type redisConsumerCase struct {
	name string
	open func(t *testing.T, cfg *Config, ac AccountConfig, dir string) (func() error, error)
}

func redisConsumerCases() []redisConsumerCase {
	return []redisConsumerCase{
		{
			name: "spool",
			open: func(_ *testing.T, cfg *Config, ac AccountConfig, _ string) (func() error, error) {
				_, closeFn, err := BuildSpool(context.Background(), cfg, ac)
				return closeFn, err
			},
		},
		{
			name: "state",
			open: func(_ *testing.T, cfg *Config, ac AccountConfig, _ string) (func() error, error) {
				_, closeFn, err := OpenStateStore(context.Background(), cfg, ac, StateBackendSpec{})
				return closeFn, err
			},
		},
		{
			name: "dedup",
			open: func(_ *testing.T, cfg *Config, _ AccountConfig, _ string) (func() error, error) {
				_, closeFn, err := BuildDedup(context.Background(), cfg)
				return closeFn, err
			},
		},
		{
			name: "sent",
			open: func(_ *testing.T, cfg *Config, _ AccountConfig, _ string) (func() error, error) {
				_, closeFn, err := BuildSentStore(context.Background(), cfg)
				return closeFn, err
			},
		},
		{
			name: "identity",
			open: func(_ *testing.T, cfg *Config, _ AccountConfig, _ string) (func() error, error) {
				_, closeFn, err := BuildIdentity(context.Background(), cfg)
				return closeFn, err
			},
		},
		{
			name: "historian",
			open: func(_ *testing.T, cfg *Config, ac AccountConfig, _ string) (func() error, error) {
				_, closeFn, err := OpenHistorian(context.Background(), cfg, ac)
				return closeFn, err
			},
		},
		{
			name: "outbox",
			open: func(t *testing.T, cfg *Config, ac AccountConfig, dir string) (func() error, error) {
				cfg.HA.Outbox.Backend = "redis"
				rt, err := BuildRuntimeWithOptions(context.Background(), cfg, ac, Deps{
					Registry: testRegistry(t),
					Logger:   slog.Default(),
				}, RuntimeOptions{State: state.NewMemory()})
				if err != nil {
					return nil, err
				}
				return func() error { return rt.Stop(context.Background()) }, nil
			},
		},
	}
}

// TestNodeModeRedisCredentialsConsistent 回归 #536：node 模式仅配置
// ha.spool.username/password 时，spool/state/outbox/dedup/sent/identity/
// historian 全部用同一份共享凭据认证 Redis；lease 凭据只属于 etcd/k8s。
func TestNodeModeRedisCredentialsConsistent(t *testing.T) {
	for _, leaseBackend := range []string{"etcd", "k8s"} {
		for _, consumer := range redisConsumerCases() {
			t.Run(leaseBackend+"/"+consumer.name, func(t *testing.T) {
				srv := newSpoolRedisServer(t, "shared-user", "shared-pass")
				dir := t.TempDir()
				cfg, ac := baseConfig(dir)
				nodeCfg := nodeRedisConfig(srv.addr(), leaseBackend, true)
				cfg.HA = nodeCfg.HA
				cfg.State = nodeCfg.State
				cfg.Identity = nodeCfg.Identity
				closeFn, err := consumer.open(t, cfg, ac, dir)
				if err != nil {
					t.Fatalf("%s with shared credentials: %v", consumer.name, err)
				}
				t.Cleanup(func() {
					if err := closeFn(); err != nil {
						t.Errorf("close %s: %v", consumer.name, err)
					}
				})
				user, pass, seen := srv.credentials()
				if !seen || user != "shared-user" || pass != "shared-pass" {
					t.Fatalf("%s credentials = %q/%q seen=%t, want shared-user/shared-pass", consumer.name, user, pass, seen)
				}
			})
		}
	}
}

// TestNodeModeLeaseCredentialsNeverSentToRedis 回归 #536：etcd/k8s 租约凭据
// 绝不能作为 Redis AUTH 发送给任何共享 Redis 消费方。
func TestNodeModeLeaseCredentialsNeverSentToRedis(t *testing.T) {
	for _, leaseBackend := range []string{"etcd", "k8s"} {
		for _, consumer := range redisConsumerCases() {
			t.Run(leaseBackend+"/"+consumer.name, func(t *testing.T) {
				srv := newSpoolRedisServer(t, "", "")
				dir := t.TempDir()
				cfg, ac := baseConfig(dir)
				nodeCfg := nodeRedisConfig(srv.addr(), leaseBackend, false)
				cfg.HA = nodeCfg.HA
				cfg.State = nodeCfg.State
				cfg.Identity = nodeCfg.Identity
				closeFn, err := consumer.open(t, cfg, ac, dir)
				if err != nil {
					t.Fatalf("%s without Redis credentials: %v", consumer.name, err)
				}
				t.Cleanup(func() {
					if err := closeFn(); err != nil {
						t.Errorf("close %s: %v", consumer.name, err)
					}
				})
				if user, pass, seen := srv.credentials(); seen {
					t.Fatalf("%s sent lease credentials %q/%q to Redis", consumer.name, user, pass)
				}
			})
		}
	}
}
