package app

import (
	"strings"
	"testing"
)

func nodeEtcdConfig768(lease string) string {
	return `version: 1
state: {backend: redis, addr: "redis.internal:6379"}
ha:
  mode: node
  lease: ` + lease + `
  spool: {backend: redis, addr: "redis.internal:6379"}
  outbox: {backend: redis}
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
}

// 回归 #768：node 模式 etcd 租约必须显式、非回环 endpoints；省略时不再静默
// 落到 127.0.0.1:2379 导致每节点各自持租约。
func TestNodeModeEtcdEndpointsValidation768(t *testing.T) {
	cases := []struct {
		name  string
		lease string
		ok    bool
		want  string
	}{
		{"omitted-defaults-loopback", `{backend: etcd}`, false, "ha.lease.endpoints"},
		{"empty-array", `{backend: etcd, endpoints: []}`, false, "ha.lease.endpoints"},
		{"loopback-ipv4", `{backend: etcd, endpoints: ["127.0.0.1:2379"]}`, false, "loopback"},
		{"loopback-localhost", `{backend: etcd, endpoints: ["localhost:2379"]}`, false, "loopback"},
		{"loopback-localhost-case", `{backend: etcd, endpoints: ["LOCALHOST:2379"]}`, false, "loopback"},
		{"loopback-ipv6", `{backend: etcd, endpoints: ["[::1]:2379"]}`, false, "loopback"},
		{"unspecified-ipv4", `{backend: etcd, endpoints: ["0.0.0.0:2379"]}`, false, "loopback"},
		{"url-loopback", `{backend: etcd, endpoints: ["http://127.0.0.1:2379"]}`, false, "loopback"},
		{"empty-item", `{backend: etcd, endpoints: [""]}`, false, "empty"},
		{"invalid-endpoint", `{backend: etcd, endpoints: ["not-an-endpoint"]}`, false, "invalid etcd endpoint"},
		{"valid-single", `{backend: etcd, endpoints: ["etcd.internal:2379"]}`, true, ""},
		{"valid-multiple", `{backend: etcd, endpoints: ["etcd-1.internal:2379", "etcd-2.internal:2379"]}`, true, ""},
		{"valid-url", `{backend: etcd, endpoints: ["https://etcd.internal:2379"]}`, true, ""},
		{"valid-ipv6", `{backend: etcd, endpoints: ["[2001:db8::1]:2379"]}`, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(nodeEtcdConfig768(tc.lease)))
			if tc.ok {
				if err != nil {
					t.Fatalf("ParseConfig = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ParseConfig succeeded, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

// 非 node 调用方的 validateNodeEtcdEndpoints 不改变默认/回环语义。
func TestNodeEtcdValidationIgnoredOutsideNodeMode768(t *testing.T) {
	c := &Config{HA: HAConfig{
		Mode:  "process",
		Lease: LeaseConfig{Backend: "etcd", Endpoints: []string{"127.0.0.1:2379"}},
	}}
	if err := c.validateNodeEtcdEndpoints(); err != nil {
		t.Fatalf("validateNodeEtcdEndpoints outside node = %v, want nil", err)
	}
}
