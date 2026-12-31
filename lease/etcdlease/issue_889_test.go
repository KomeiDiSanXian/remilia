package etcdlease

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// TestOpenRejectsOwnerWithSeparator889 回归 #889：owner 不能包含 '|'，
// 否则 value 编码 "owner|leaseID" 会让 Acquire 成功但 Renew/Release/lookup
// 因解析歧义失败。校验必须在连接 etcd 前拒绝。
func TestOpenRejectsOwnerWithSeparator889(t *testing.T) {
	ctx := context.Background()
	for _, owner := range []string{"node|a", "a|b|c", "|node", "node|"} {
		_, err := Open(ctx, Config{Owner: owner})
		if err == nil || !strings.Contains(err.Error(), "owner must not contain '|'") {
			t.Fatalf("Open(owner=%q) = %v, want owner separator rejection", owner, err)
		}
	}
	// 既有校验保持不变。
	if _, err := Open(ctx, Config{}); err == nil || !strings.Contains(err.Error(), "owner is required") {
		t.Fatalf("Open(empty owner) = %v, want owner is required", err)
	}
}

// TestOwnerEncodingReadableAndAmbiguousStoredValueRejected889 验证保留既有
// "owner|leaseID" 可读编码（兼容旧数据），同时明确拒绝含分隔符的歧义值。
func TestOwnerEncodingReadableAndAmbiguousStoredValueRejected889(t *testing.T) {
	a := &Assigner{owner: "node-889"}
	raw := a.value(clientv3.LeaseID(123))
	if raw != "node-889|123" {
		t.Fatalf("value encoding = %q, want node-889|123", raw)
	}
	owner, id, err := parseValue(raw)
	if err != nil || owner != "node-889" || id != clientv3.LeaseID(123) {
		t.Fatalf("parseValue(%q) = %q/%d/%v", raw, owner, id, err)
	}
	for _, ambiguous := range []string{"node|bad|123", "|123", "node|", "node|not-a-number"} {
		if _, _, err := parseValue(ambiguous); err == nil {
			t.Fatalf("parseValue(%q) succeeded, want rejection of ambiguous value", ambiguous)
		}
	}
}

// TestEtcdOwnerSeparatorRestrictionAndEncodingService889 是 #889 的 etcd
// 服务测试：未设置 ETCD_ENDPOINTS 时显式跳过，由 CI etcd service 执行。
func TestEtcdOwnerSeparatorRestrictionAndEncodingService889(t *testing.T) {
	if os.Getenv("ETCD_ENDPOINTS") == "" {
		t.Skip("ETCD_ENDPOINTS not set; skipping #889 etcd lease owner service test (env-gated)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, _ := testClient(t)
	prefix := uniqueEtcdPrefix()
	cleanupEtcdPrefix(t, client, prefix)

	if _, err := Open(ctx, Config{Client: client, Owner: "bad|owner", Prefix: prefix}); err == nil ||
		!strings.Contains(err.Error(), "owner must not contain '|'") {
		t.Fatalf("Open with separator owner = %v, want rejection", err)
	}
	a, err := Open(ctx, Config{Client: client, Owner: "node-889", Prefix: prefix})
	if err != nil {
		t.Fatalf("Open valid owner: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	const key = "account/owner-889"
	l, err := a.Acquire(ctx, key, 10*time.Second)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	resp, err := client.Get(ctx, prefix+key)
	if err != nil {
		t.Fatalf("Get stored lease value: %v", err)
	}
	if len(resp.Kvs) != 1 {
		t.Fatalf("stored kvs = %d, want 1", len(resp.Kvs))
	}
	owner, id, err := parseValue(string(resp.Kvs[0].Value))
	if err != nil || owner != "node-889" || id == 0 {
		t.Fatalf("stored value parse = %q/%d/%v; want node-889/non-zero", owner, id, err)
	}
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release: %v", err)
	}
}
