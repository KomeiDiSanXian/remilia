package etcdlease

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func expireEtcdKey(t *testing.T, client *clientv3.Client, prefix, key string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.Get(ctx, prefix+key)
	if err != nil {
		t.Fatalf("expire get: %v", err)
	}
	if len(resp.Kvs) != 1 {
		t.Fatalf("expire %s: found %d keys, want 1", key, len(resp.Kvs))
	}
	_, id, err := parseValue(string(resp.Kvs[0].Value))
	if err != nil {
		t.Fatalf("expire parse value: %v", err)
	}
	if _, err := client.Revoke(ctx, id); err != nil {
		t.Fatalf("expire revoke %d: %v", id, err)
	}
}

func cleanupEtcdPrefixWithEndpoints(t *testing.T, endpoints []string, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		client, err := clientv3.New(clientv3.Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
		if err != nil {
			return
		}
		defer func() { _ = client.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = client.Delete(ctx, prefix, clientv3.WithPrefix())
	})
}

// TestStaleOwnerRejectedAfterExpiryAndTakeover 覆盖 etcd lease 过期后新 owner
// 接管、epoch 递增，旧 owner 的 Renew/Release 被 ErrStale 拒绝。
func TestStaleOwnerRejectedAfterExpiryAndTakeover(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, client, prefix := testAssigner(t)
	defer a.Close()
	b, err := Open(ctx, Config{Client: client, Owner: "other-owner", Prefix: prefix})
	if err != nil {
		t.Fatalf("Open other owner: %v", err)
	}
	defer b.Close()
	l1, err := a.Acquire(ctx, "account/ha", time.Minute)
	if err != nil {
		t.Fatalf("A Acquire: %v", err)
	}
	expireEtcdKey(t, client, prefix, "account/ha")
	l2, err := b.Acquire(ctx, "account/ha", 5*time.Second)
	if err != nil {
		t.Fatalf("B Acquire after expiry: %v", err)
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
	if err := b.Renew(ctx, l2); err != nil {
		t.Fatalf("B Renew: %v", err)
	}
	if err := b.Release(ctx, l2); err != nil {
		t.Fatalf("B Release: %v", err)
	}
}

// TestEtcdUnavailableErrorsAndRecovery 覆盖 etcd client 不可用（连接断开）时
// Renew/Release 返回存储错误而非 ErrStale；重新连接后同一 lease 可继续续约/释放。
func TestEtcdUnavailableErrorsAndRecovery(t *testing.T) {
	raw := os.Getenv("ETCD_ENDPOINTS")
	if raw == "" {
		t.Skip("ETCD_ENDPOINTS not set; skipping etcd unavailability test")
	}
	endpoints := strings.Split(raw, ",")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	prefix := testutil.UniqueName(t, "testlease:unavail-") + ":"
	cleanupEtcdPrefixWithEndpoints(t, endpoints, prefix)

	client1, err := clientv3.New(clientv3.Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("clientv3.New: %v", err)
	}
	t.Cleanup(func() { _ = client1.Close() })
	// 等待 etcd 就绪。
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := client1.Get(ctx, prefix); err == nil {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("etcd not ready: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	a1, err := Open(ctx, Config{Client: client1, Owner: "node-a", Prefix: prefix})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	l1, err := a1.Acquire(ctx, "account/unavail", 10*time.Second)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	// 关闭底层 client 模拟 etcd 连接不可用。
	if err := client1.Close(); err != nil {
		t.Fatalf("close client1: %v", err)
	}
	if err := a1.Renew(ctx, l1); err == nil || errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew while unavailable = %v, want storage error", err)
	}
	if err := a1.Release(ctx, l1); err == nil || errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release while unavailable = %v, want storage error", err)
	}

	// 重新连接同一 etcd，服务器端 lease 仍有效，可恢复续约并释放。
	client2, err := clientv3.New(clientv3.Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("clientv3.New 2: %v", err)
	}
	t.Cleanup(func() { _ = client2.Close() })
	a2, err := Open(ctx, Config{Client: client2, Owner: "node-a", Prefix: prefix})
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	if err := a2.Renew(ctx, l1); err != nil {
		t.Fatalf("Renew after reconnect: %v", err)
	}
	if err := a2.Release(ctx, l1); err != nil {
		t.Fatalf("Release after reconnect: %v", err)
	}
	l2, err := a2.Acquire(ctx, "account/unavail", 5*time.Second)
	if err != nil || l2.Epoch <= l1.Epoch {
		t.Fatalf("Acquire after reconnect = %+v, %v; want epoch > %d", l2, err, l1.Epoch)
	}
	if err := a2.Release(ctx, l2); err != nil {
		t.Fatalf("Release l2: %v", err)
	}
}
