package etcdlease

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func testAssigner(t *testing.T) (*Assigner, *clientv3.Client, string) {
	t.Helper()
	raw := os.Getenv("ETCD_ENDPOINTS")
	if raw == "" {
		t.Skip("ETCD_ENDPOINTS not set; skipping etcd lease integration test")
	}
	endpoints := strings.Split(raw, ",")
	prefix := fmt.Sprintf("testlease:%d:", time.Now().UnixNano())
	client, err := clientv3.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("clientv3.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// 等待 service 就绪。
	for {
		if _, err := client.Get(ctx, prefix); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("etcd not ready: %v", ctx.Err())
		}
		time.Sleep(100 * time.Millisecond)
	}
	a, err := Open(context.Background(), Config{Client: client, Owner: "test-owner", Prefix: prefix})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = client.Delete(ctx, prefix, clientv3.WithPrefix())
		_ = client.Close()
	})
	return a, client, prefix
}

func TestAcquireRenewReleaseEpoch(t *testing.T) {
	ctx := context.Background()
	a, _, _ := testAssigner(t)
	defer a.Close()
	l1, err := a.Acquire(ctx, "account/a", 5*time.Second)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if l1.Epoch == 0 || l1.Owner != "test-owner" {
		t.Fatalf("unexpected lease: %+v", l1)
	}
	if _, err := a.Acquire(ctx, "account/a", 5*time.Second); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("second Acquire = %v, want ErrHeld", err)
	}
	if err := a.Renew(ctx, l1); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := a.Release(ctx, l1); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := a.Acquire(ctx, "account/a", 5*time.Second)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	if l2.Epoch <= l1.Epoch {
		t.Fatalf("epoch did not advance: %d <= %d", l2.Epoch, l1.Epoch)
	}
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old Renew = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old Release = %v, want ErrStale", err)
	}
}

func TestExpiryTakeover(t *testing.T) {
	ctx := context.Background()
	a, _, _ := testAssigner(t)
	defer a.Close()
	l1, err := a.Acquire(ctx, "account/b", time.Second)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	l2, err := a.Acquire(ctx, "account/b", 5*time.Second)
	if err != nil {
		t.Fatalf("Acquire after expiry: %v", err)
	}
	if l2.Epoch <= l1.Epoch {
		t.Fatalf("epoch did not advance: %d <= %d", l2.Epoch, l1.Epoch)
	}
}
