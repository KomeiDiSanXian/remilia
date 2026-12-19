package main

import (
	"context"
	"strings"
	"testing"
)

func leaseCheckConfig(lease string) string {
	return `
version: 1
ha:
  lease:
    backend: memory
` + lease + `
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
}

// TestCheckRejectsInvalidLeaseTimings 回归 #536：--check 必须拒绝非法租约
// 时序并报告具体字段路径；合法默认值继续通过。
func TestCheckRejectsInvalidLeaseTimings(t *testing.T) {
	valid := writeConfig(t, leaseCheckConfig(""))
	var stdout, stderr strings.Builder
	if err := runWith(context.Background(), []string{"--check", "--config", valid}, &stdout, &stderr); err != nil {
		t.Fatalf("--check default lease config: %v (stderr=%s)", err, stderr.String())
	}

	cases := []struct {
		name  string
		lease string
		want  []string
	}{
		{name: "zero ttl", lease: "    ttl: 0s\n", want: []string{"ha.lease.ttl"}},
		{name: "negative ttl", lease: "    ttl: -2s\n", want: []string{"ha.lease.ttl"}},
		{name: "zero renew", lease: "    ttl: 10s\n    renew: 0s\n", want: []string{"ha.lease.renew"}},
		{name: "negative renew", lease: "    ttl: 10s\n    renew: -1s\n", want: []string{"ha.lease.renew"}},
		{name: "renew equals ttl", lease: "    ttl: 10s\n    renew: 10s\n", want: []string{"ha.lease.renew", "ha.lease.ttl"}},
		{name: "renew after ttl", lease: "    ttl: 10s\n    renew: 30s\n    grace: 60s\n", want: []string{"ha.lease.renew", "ha.lease.ttl"}},
		{name: "negative grace", lease: "    ttl: 10s\n    renew: 3s\n    grace: -5s\n", want: []string{"ha.lease.grace"}},
		{name: "grace after ttl", lease: "    ttl: 10s\n    renew: 3s\n    grace: 60s\n", want: []string{"ha.lease.grace", "ha.lease.ttl"}},
		{name: "invalid ttl duration", lease: "    ttl: soon\n", want: []string{"ha.lease.ttl", "invalid duration"}},
		{name: "invalid renew duration", lease: "    ttl: 10s\n    renew: nope\n", want: []string{"ha.lease.renew", "invalid duration"}},
		{name: "invalid grace duration", lease: "    ttl: 10s\n    renew: 3s\n    grace: bad\n", want: []string{"ha.lease.grace", "invalid duration"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, leaseCheckConfig(tc.lease))
			var out, errOut strings.Builder
			err := runWith(context.Background(), []string{"--check", "--config", path}, &out, &errOut)
			if err == nil {
				t.Fatal("--check should reject invalid lease timing")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("--check error = %q, want substring %q", err, want)
				}
			}
			if out.Len() != 0 {
				t.Fatalf("--check invalid config wrote stdout=%q", out.String())
			}
		})
	}
}

// TestCheckRejectsNodeModeInconsistentSharedRedis 回归 #536：node 模式共享
// Redis 地址/凭据不一致必须由 --check 拒绝。
func TestCheckRejectsNodeModeInconsistentSharedRedis(t *testing.T) {
	body := func(extra string) string {
		return `
version: 1
state: {backend: redis}
ha:
  mode: node
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"], username: etcd-user, password: etcd-pass}
  spool: {backend: redis, addr: "redis-a.internal:6379"}
  outbox: {backend: redis, addr: "redis-b.internal:6379"}
` + extra + `
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	}
	path := writeConfig(t, body(""))
	var out, errOut strings.Builder
	err := runWith(context.Background(), []string{"--check", "--config", path}, &out, &errOut)
	if err == nil {
		t.Fatal("--check should reject mismatched shared Redis addresses")
	}
	if !strings.Contains(err.Error(), "ha.outbox.addr") || !strings.Contains(err.Error(), "ha.spool.addr") {
		t.Fatalf("--check error = %q, want shared Redis address mismatch", err)
	}
}
