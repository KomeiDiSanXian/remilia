package main

import (
	"context"
	"strings"
	"testing"
)

// 回归 #768：remilia --check 同样拒绝 node 模式省略/回环 etcd endpoints。
func TestCheckRejectsNodeModeLoopbackEtcd768(t *testing.T) {
	base := `version: 1
state: {backend: redis, addr: "redis.internal:6379"}
ha:
  mode: node
  lease: LEASE
  spool: {backend: redis, addr: "redis.internal:6379"}
  outbox: {backend: redis}
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	for name, lease := range map[string]string{
		"omitted":   `{backend: etcd}`,
		"loopback":  `{backend: etcd, endpoints: ["127.0.0.1:2379"]}`,
		"localhost": `{backend: etcd, endpoints: ["localhost:2379"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, strings.Replace(base, "LEASE", lease, 1))
			var stdout, stderr strings.Builder
			err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr)
			if err == nil {
				t.Fatalf("--check succeeded for node etcd %s; stdout=%s", name, stdout.String())
			}
			if !strings.Contains(err.Error(), "ha.lease.endpoints") && !strings.Contains(err.Error(), "loopback") {
				t.Fatalf("--check error = %v, want etcd loopback validation", err)
			}
		})
	}
	// 合法非回环 endpoints 通过 --check。
	path := writeConfig(t, strings.Replace(base, "LEASE", `{backend: etcd, endpoints: ["etcd.internal:2379"]}`, 1))
	var stdout, stderr strings.Builder
	if err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("--check valid node etcd = %v (stderr=%s)", err, stderr.String())
	}
}
