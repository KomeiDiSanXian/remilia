package etcdlease

import (
	"context"
	"errors"
	"testing"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// TestEtcdRenewReleaseTransientErrorsNotStale635 回归 #635：KeepAlive/Revoke
// 的传输/leader/context 错误不得映射为 ErrStale；只有 lease 明确不存在或
// owner/epoch 不匹配才是 ErrStale。
func TestEtcdRenewReleaseTransientErrorsNotStale635(t *testing.T) {
	transient := errors.New("etcd transport: no leader")
	newAssigner := func(keepErr, revokeErr error, found bool, owner string, rev uint64) (*Assigner, *int, *int) {
		kaCalls, revCalls := 0, 0
		a := &Assigner{
			owner: "node-a", prefix: "test:",
			lookup: func(context.Context, string) (string, clientv3.LeaseID, uint64, bool, error) {
				return owner, 7, rev, found, nil
			},
			keepAliveOnce: func(context.Context, clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error) {
				kaCalls++
				if keepErr != nil {
					return nil, keepErr
				}
				return &clientv3.LeaseKeepAliveResponse{TTL: 10}, nil
			},
			revokeLease: func(context.Context, clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error) {
				revCalls++
				if revokeErr != nil {
					return nil, revokeErr
				}
				return &clientv3.LeaseRevokeResponse{}, nil
			},
		}
		return a, &kaCalls, &revCalls
	}
	l := lease.Lease{Key: "account/a", Owner: "node-a", Epoch: 5}
	ctx := context.Background()

	a, ka, _ := newAssigner(transient, nil, true, "node-a", 5)
	err := a.Renew(ctx, l)
	if err == nil || errors.Is(err, lease.ErrStale) || !errors.Is(err, transient) {
		t.Fatalf("Renew transient error = %v, want wrapped transport (not ErrStale)", err)
	}
	if *ka != 1 {
		t.Fatalf("keepalive calls = %d, want 1", *ka)
	}

	a, _, _ = newAssigner(rpctypes.ErrLeaseNotFound, nil, true, "node-a", 5)
	if err := a.Renew(ctx, l); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew lease-not-found = %v, want ErrStale", err)
	}

	a, _, rev := newAssigner(nil, transient, true, "node-a", 5)
	err = a.Release(ctx, l)
	if err == nil || errors.Is(err, lease.ErrStale) || !errors.Is(err, transient) {
		t.Fatalf("Release transient error = %v, want wrapped transport (not ErrStale)", err)
	}
	if *rev != 1 {
		t.Fatalf("revoke calls = %d, want 1", *rev)
	}

	a, _, _ = newAssigner(nil, rpctypes.ErrLeaseNotFound, true, "node-a", 5)
	if err := a.Release(ctx, l); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release lease-not-found = %v, want ErrStale", err)
	}

	// owner/epoch 不匹配仍是 ErrStale，且不调用 KeepAlive/Revoke。
	a, ka, rev = newAssigner(nil, nil, true, "node-b", 5)
	if err := a.Renew(ctx, l); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew wrong owner = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release wrong owner = %v, want ErrStale", err)
	}
	if *ka != 0 || *rev != 0 {
		t.Fatalf("stale ownership invoked keepalive/revoke: %d/%d", *ka, *rev)
	}

	a, _, _ = newAssigner(nil, nil, true, "node-a", 5)
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew success path: %v", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release success path: %v", err)
	}
}
