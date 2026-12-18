package etcdlease

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/leasetest"
)

func testClient(t *testing.T) (*clientv3.Client, []string) {
	t.Helper()
	raw := os.Getenv("ETCD_ENDPOINTS")
	if raw == "" {
		t.Skip("ETCD_ENDPOINTS not set; skipping etcd lease integration test")
	}
	endpoints := strings.Split(raw, ",")
	for i := range endpoints {
		endpoints[i] = strings.TrimSpace(endpoints[i])
	}
	client, err := clientv3.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("clientv3.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, err = client.Get(ctx, "testlease:ping")
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			_ = client.Close()
			t.Fatalf("etcd not ready: %v (last error: %v)", ctx.Err(), err)
		}
		select {
		case <-ctx.Done():
			_ = client.Close()
			t.Fatalf("etcd not ready: %v (last error: %v)", ctx.Err(), err)
		case <-ticker.C:
		}
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, endpoints
}

func uniqueEtcdPrefix() string {
	return fmt.Sprintf("testlease:%d:%s:", os.Getpid(), rand.Text())
}

func cleanupEtcdPrefix(t *testing.T, client *clientv3.Client, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = client.Delete(ctx, prefix, clientv3.WithPrefix())
	})
}

type etcdTestBackend struct {
	client *clientv3.Client
	prefix string
}

// testAssigner 兼容故障测试辅助：返回默认 owner 的 assigner、客户端与唯一前缀。
func testAssigner(t *testing.T) (*Assigner, *clientv3.Client, string) {
	t.Helper()
	client, _ := testClient(t)
	prefix := uniqueEtcdPrefix()
	cleanupEtcdPrefix(t, client, prefix)
	a, err := Open(context.Background(), Config{Client: client, Owner: "test-owner", Prefix: prefix})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, client, prefix
}

func newEtcdTestBackend(t *testing.T) *etcdTestBackend {
	t.Helper()
	client, _ := testClient(t)
	prefix := uniqueEtcdPrefix()
	cleanupEtcdPrefix(t, client, prefix)
	return &etcdTestBackend{client: client, prefix: prefix}
}

func (b *etcdTestBackend) Open(t *testing.T, owner string) lease.Assigner {
	t.Helper()
	a, err := Open(context.Background(), Config{
		Client: b.client,
		Owner:  owner,
		Prefix: b.prefix,
	})
	if err != nil {
		t.Fatalf("Open(%s): %v", owner, err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func (b *etcdTestBackend) Expire(t *testing.T, key string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := b.client.Get(ctx, b.prefix+key)
	if err != nil {
		t.Fatalf("Expire get: %v", err)
	}
	if len(resp.Kvs) != 1 {
		t.Fatalf("Expire %s: found %d keys, want 1", key, len(resp.Kvs))
	}
	_, id, err := parseValue(string(resp.Kvs[0].Value))
	if err != nil {
		t.Fatalf("Expire parse value: %v", err)
	}
	if _, err := b.client.Revoke(ctx, id); err != nil {
		t.Fatalf("Expire revoke lease %d: %v", id, err)
	}
}

// TestEtcdLeaseContract 运行跨后端契约套件（#397）。
func TestEtcdLeaseContract(t *testing.T) {
	leasetest.Run(t, leasetest.Suite{
		New:                    func(t *testing.T) leasetest.Backend { return newEtcdTestBackend(t) },
		SupportsExpiryTakeover: true,
		WatchEvents:            true,
		WatchClosesOnCancel:    true,
	})
}

// TestOpenValidationOwnerRequired 是不依赖 etcd 服务的配置校验测试（#397）。
func TestOpenValidationOwnerRequired(t *testing.T) {
	if _, err := Open(context.Background(), Config{}); err == nil || !strings.Contains(err.Error(), "owner is required") {
		t.Fatalf("Open empty owner = %v, want owner is required", err)
	}
}

// TestNormalizeConfig 验证默认值与显式配置保留（#397）。
func TestNormalizeConfig(t *testing.T) {
	got := normalizeConfig(Config{})
	if got.Prefix != "lease:" || got.DialTimeout != 5*time.Second {
		t.Fatalf("defaults = %+v, want prefix=lease: dial=5s", got)
	}
	custom := normalizeConfig(Config{Prefix: "custom:", DialTimeout: 2 * time.Second})
	if custom.Prefix != "custom:" || custom.DialTimeout != 2*time.Second {
		t.Fatalf("explicit config changed: %+v", custom)
	}
}

// TestParseValue 覆盖 value 编解码的合法与损坏输入（#397）。
func TestParseValue(t *testing.T) {
	owner, id, err := parseValue("node-a|123")
	if err != nil || owner != "node-a" || id != clientv3.LeaseID(123) {
		t.Fatalf("parseValue valid = %q/%d/%v", owner, id, err)
	}
	for _, raw := range []string{"missing-separator", "owner|", "owner|not-a-number", ""} {
		if _, _, err := parseValue(raw); err == nil {
			t.Fatalf("parseValue(%q) returned nil error", raw)
		}
	}
}

// TestAssignerValidationAndCanceledContext 在没有 etcd client 的情况下验证
// 输入校验和取消路径不会触碰 nil client（#397）。
func TestAssignerValidationAndCanceledContext(t *testing.T) {
	a := &Assigner{prefix: "test:", owner: "owner"}
	ctx := context.Background()
	if _, err := a.Acquire(ctx, "", time.Minute); err == nil || !strings.Contains(err.Error(), "empty key") {
		t.Fatalf("Acquire empty key = %v, want empty key error", err)
	}
	if _, err := a.Acquire(ctx, "k", 0); err == nil || !strings.Contains(err.Error(), "ttl must be positive") {
		t.Fatalf("Acquire zero ttl = %v, want ttl error", err)
	}
	if _, err := a.Acquire(ctx, "k", -time.Second); err == nil || !strings.Contains(err.Error(), "ttl must be positive") {
		t.Fatalf("Acquire negative ttl = %v, want ttl error", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Acquire(canceled, "k", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire canceled = %v, want context.Canceled", err)
	}
	if err := a.Renew(canceled, lease.Lease{Key: "k", Owner: "owner", Epoch: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Renew canceled = %v, want context.Canceled", err)
	}
	if err := a.Release(canceled, lease.Lease{Key: "k", Owner: "owner", Epoch: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Release canceled = %v, want context.Canceled", err)
	}
	if _, err := a.Watch(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch canceled = %v, want context.Canceled", err)
	}
}

// TestEpochUsesCreateRevisionAndRevocationAdvances 验证 epoch 等于 key 的
// CreateRevision，lease 被撤销/过期后新 owner 获得更大 epoch，旧 holder 被 fencing（#397）。
func TestEpochUsesCreateRevisionAndRevocationAdvances(t *testing.T) {
	ctx := context.Background()
	b := newEtcdTestBackend(t)
	a := b.Open(t, "owner-a")
	other := b.Open(t, "owner-b")
	const key = "account/revoke"
	l1, err := a.Acquire(ctx, key, 5*time.Second)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	resp, err := b.client.Get(ctx, b.prefix+key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(resp.Kvs) != 1 || uint64(resp.Kvs[0].CreateRevision) != l1.Epoch {
		t.Fatalf("lease epoch = %d, key create revision = %v", l1.Epoch, resp.Kvs)
	}
	b.Expire(t, key)
	l2, err := other.Acquire(ctx, key, 5*time.Second)
	if err != nil {
		t.Fatalf("Acquire after revocation: %v", err)
	}
	if l2.Epoch <= l1.Epoch {
		t.Fatalf("epoch after takeover = %d, want > %d", l2.Epoch, l1.Epoch)
	}
	resp, err = b.client.Get(ctx, b.prefix+key)
	if err != nil {
		t.Fatalf("Get after takeover: %v", err)
	}
	if len(resp.Kvs) != 1 || uint64(resp.Kvs[0].CreateRevision) != l2.Epoch {
		t.Fatalf("takeover epoch = %d, key create revision = %v", l2.Epoch, resp.Kvs)
	}
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Renew = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Release = %v, want ErrStale", err)
	}
	if err := other.Release(ctx, l2); err != nil {
		t.Fatalf("new owner Release: %v", err)
	}
}

// TestWatchOwnershipAndDeleteEvents 验证 Watch 发送 acquire 事件、
// Release 对应 delete 事件，并在 ctx 取消后关闭（#397）。
func TestWatchOwnershipAndDeleteEvents(t *testing.T) {
	ctx := context.Background()
	b := newEtcdTestBackend(t)
	watcher := b.Open(t, "watcher")
	holder := b.Open(t, "holder")
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := watcher.Watch(watchCtx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	const key = "account/watch"
	l1, err := holder.Acquire(ctx, key, 5*time.Second)
	if err != nil {
		t.Fatalf("Acquire l1: %v", err)
	}
	got := waitEtcdAssignment(t, ch)
	if got.Key != key || got.Owner != "holder" || got.Epoch != l1.Epoch {
		t.Fatalf("acquire assignment = %+v", got)
	}
	if err := holder.Release(ctx, l1); err != nil {
		t.Fatalf("Release l1: %v", err)
	}
	got = waitEtcdAssignment(t, ch)
	if got.Key != key || got.Owner != "" || got.Epoch != 0 {
		t.Fatalf("delete assignment = %+v, want empty owner/epoch", got)
	}
	l2, err := holder.Acquire(ctx, key, 5*time.Second)
	if err != nil {
		t.Fatalf("Acquire l2: %v", err)
	}
	if l2.Epoch <= l1.Epoch {
		t.Fatalf("epoch after reacquire = %d, want > %d", l2.Epoch, l1.Epoch)
	}
	got = waitEtcdAssignment(t, ch)
	if got.Key != key || got.Owner != "holder" || got.Epoch != l2.Epoch {
		t.Fatalf("reacquire assignment = %+v", got)
	}
	cancel()
	waitEtcdClosed(t, ch)
	if err := holder.Release(ctx, l2); err != nil {
		t.Fatalf("Release l2: %v", err)
	}
}

// TestExpiryAllowsTakeoverByPolling 用条件轮询（显式 deadline）等待真实 1s TTL
// 过期，不使用固定 sleep（#397）。
func TestExpiryAllowsTakeoverByPolling(t *testing.T) {
	ctx := context.Background()
	b := newEtcdTestBackend(t)
	a := b.Open(t, "owner-a")
	other := b.Open(t, "owner-b")
	const key = "account/ttl"
	l1, err := a.Acquire(ctx, key, time.Second)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var l2 lease.Lease
	for l2.Key == "" {
		got, err := other.Acquire(waitCtx, key, time.Second)
		if err == nil {
			l2 = got
			break
		}
		if !errors.Is(err, lease.ErrHeld) {
			t.Fatalf("Acquire while waiting for expiry: %v", err)
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("lease did not expire before deadline: %v", waitCtx.Err())
		case <-ticker.C:
		}
	}
	if l2.Epoch <= l1.Epoch {
		t.Fatalf("takeover epoch = %d, want > %d", l2.Epoch, l1.Epoch)
	}
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Renew = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Release = %v, want ErrStale", err)
	}
	if err := other.Release(ctx, l2); err != nil {
		t.Fatalf("new owner Release: %v", err)
	}
}

// TestCloseOwnership 区分注入 client 与自建 client（#397）。
func TestCloseOwnership(t *testing.T) {
	ctx := context.Background()
	client, endpoints := testClient(t)
	prefix := uniqueEtcdPrefix()
	cleanupEtcdPrefix(t, client, prefix)

	injected, err := Open(ctx, Config{Client: client, Owner: "injected", Prefix: prefix})
	if err != nil {
		t.Fatalf("Open injected: %v", err)
	}
	if err := injected.Close(); err != nil {
		t.Fatalf("Close injected: %v", err)
	}
	if _, err := client.Get(ctx, prefix+"still-open"); err != nil {
		t.Fatalf("Close closed injected client: %v", err)
	}
	l, err := injected.Acquire(ctx, "injected-key", time.Second)
	if err != nil {
		t.Fatalf("Acquire after no-op Close on injected client: %v", err)
	}
	if err := injected.Release(ctx, l); err != nil {
		t.Fatalf("Release injected: %v", err)
	}

	owned, err := Open(ctx, Config{Endpoints: endpoints, Owner: "owned", Prefix: prefix})
	if err != nil {
		t.Fatalf("Open owned: %v", err)
	}
	l, err = owned.Acquire(ctx, "owned-key", time.Second)
	if err != nil {
		t.Fatalf("Acquire owned: %v", err)
	}
	if err := owned.Release(ctx, l); err != nil {
		t.Fatalf("Release owned: %v", err)
	}
	if err := owned.Close(); err != nil {
		t.Fatalf("Close owned: %v", err)
	}
	if _, err := owned.Acquire(ctx, "owned-after-close", time.Second); err == nil {
		t.Fatal("owned client should be closed after Close")
	}
}

func waitEtcdAssignment(t *testing.T, ch <-chan lease.Assignment) lease.Assignment {
	t.Helper()
	select {
	case got, ok := <-ch:
		if !ok {
			t.Fatal("watch channel closed before assignment")
		}
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for watch assignment")
		return lease.Assignment{}
	}
}

func waitEtcdClosed(t *testing.T, ch <-chan lease.Assignment) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline.C:
			t.Fatal("watch channel did not close")
		}
	}
}
