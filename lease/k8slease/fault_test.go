package k8slease

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func newAssignerFor(t *testing.T, owner string, srv *httptest.Server) *Assigner {
	t.Helper()
	a, err := New(Config{
		Namespace:  "default",
		Owner:      owner,
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("New(%s): %v", owner, err)
	}
	return a
}

func serveAssignerPair(t *testing.T) (*Assigner, *Assigner, *fakeAPI, *httptest.Server) {
	t.Helper()
	fake, srv := newFakeAPI(t)
	return newAssignerFor(t, "owner-a", srv), newAssignerFor(t, "owner-b", srv), fake, srv
}

// TestK8sAPIUnavailableErrorsAndRecovery 覆盖 K8s API 503/不可用错误分类：
// Acquire/Renew/Release 返回存储错误而非 ErrHeld/ErrStale，恢复后继续工作。
func TestK8sAPIUnavailableErrorsAndRecovery(t *testing.T) {
	ctx := context.Background()
	a, _, fake, srv := serveAssignerPair(t)
	defer srv.Close()

	fake.failGet.Store(true)
	if _, err := a.Acquire(ctx, "account/a", time.Minute); err == nil || errors.Is(err, lease.ErrHeld) || errors.Is(err, lease.ErrStale) {
		t.Fatalf("Acquire during GET outage = %v, want storage error", err)
	}
	fake.failGet.Store(false)
	fake.failPost.Store(true)
	if _, err := a.Acquire(ctx, "account/a", time.Minute); err == nil || errors.Is(err, lease.ErrHeld) || errors.Is(err, lease.ErrStale) {
		t.Fatalf("Acquire during POST outage = %v, want storage error", err)
	}
	fake.failPost.Store(false)
	l, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after recovery: %v", err)
	}

	fake.failGet.Store(true)
	if err := a.Renew(ctx, l); err == nil || errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew during GET outage = %v, want storage error", err)
	}
	if err := a.Release(ctx, l); err == nil || errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release during GET outage = %v, want storage error", err)
	}
	fake.failGet.Store(false)
	fake.failPut.Store(true)
	if err := a.Renew(ctx, l); err == nil || errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew during PUT outage = %v, want storage error", err)
	}
	if err := a.Release(ctx, l); err == nil || errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release during PUT outage = %v, want storage error", err)
	}
	fake.failPut.Store(false)
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew after recovery: %v", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release after recovery: %v", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.Acquire(canceled, "account/canceled", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire with canceled ctx = %v, want context.Canceled", err)
	}
}

// TestK8sRenewConflictRetriesSameOwner635 覆盖 PUT 409（并发更新/racing renew）
// 必须重新 GET 校验同一 owner/epoch 后重试成功，而不是误报 ErrStale（#635）。
func TestK8sRenewConflictRetriesSameOwner635(t *testing.T) {
	ctx := context.Background()
	a, fake := testAssigner(t)
	l, err := a.Acquire(ctx, "account/conflict", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	fake.conflictNextPut.Store(1)
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew after transient 409 = %v, want retry success", err)
	}
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew after conflict cleared: %v", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

// TestK8sReleaseConflictRetriesAndStaleOnOwnershipLoss635 覆盖 Release 409：
// 同 owner/epoch 的并发更新冲突会重试并真正释放；所有权已被接管时返回 ErrStale。
func TestK8sReleaseConflictRetriesAndStaleOnOwnershipLoss635(t *testing.T) {
	ctx := context.Background()
	t.Run("same-owner-retry-releases", func(t *testing.T) {
		a, _, fake, srv := serveAssignerPair(t)
		defer srv.Close()
		l, err := a.Acquire(ctx, "account/release-retry", time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		fake.conflictNextPut.Store(1)
		if err := a.Release(ctx, l); err != nil {
			t.Fatalf("Release after transient 409 = %v, want retry success", err)
		}
		obj, ok := fake.object("account/release-retry")
		if !ok || obj.Spec.HolderIdentity != "" {
			t.Fatalf("object after retried release = %+v ok=%v, want holder empty", obj, ok)
		}
	})
	t.Run("takeover-owner-change-stale", func(t *testing.T) {
		a, _, fake, srv := serveAssignerPair(t)
		defer srv.Close()
		l, err := a.Acquire(ctx, "account/release-takeover", time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		var hookOnce bool
		fake.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
			if r.Method == http.MethodPut && !hookOnce {
				hookOnce = true
				fake.mu.Lock()
				obj := fake.objs[leaseName("account/release-takeover")]
				obj.Spec.HolderIdentity = "other-owner"
				obj.Spec.LeaseTransitions++
				fake.nextRV++
				obj.Metadata.ResourceVersion = "rv-" + strconv.Itoa(fake.nextRV)
				fake.mu.Unlock()
				http.Error(w, "conflict", http.StatusConflict)
				return true
			}
			return false
		})
		if err := a.Release(ctx, l); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("Release after ownership loss = %v, want ErrStale", err)
		}
		obj, _ := fake.object("account/release-takeover")
		if obj == nil || obj.Spec.HolderIdentity != "other-owner" {
			t.Fatalf("release overwrote new owner: %+v", obj)
		}
	})
	t.Run("persistent-conflict-error-not-stale", func(t *testing.T) {
		a, _, fake, srv := serveAssignerPair(t)
		defer srv.Close()
		l, err := a.Acquire(ctx, "account/release-conflict", time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		var puts atomic.Int32
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPut {
				puts.Add(1)
				http.Error(w, "conflict", http.StatusConflict)
				return true
			}
			return false
		})
		err = a.Release(ctx, l)
		if err == nil || errors.Is(err, lease.ErrStale) || !strings.Contains(err.Error(), "conflict") {
			t.Fatalf("persistent Release conflict = %v, want retryable conflict error (not ErrStale)", err)
		}
		if got := puts.Load(); got != maxLeaseUpdateAttempts {
			t.Fatalf("Release PUT attempts = %d, want bounded %d", got, maxLeaseUpdateAttempts)
		}
		obj, _ := fake.object("account/release-conflict")
		if obj == nil || obj.Spec.HolderIdentity != "owner-a" {
			t.Fatalf("persistent conflict mutated holder: %+v", obj)
		}
	})
}

// TestK8sStaleOwnerRejectedAfterTakeover 覆盖过期接管后旧 owner 不能续约/释放：
// 旧 lease 的 owner/epoch 都不匹配当前对象；新 owner 获得更高 epoch。
func TestK8sStaleOwnerRejectedAfterTakeover(t *testing.T) {
	ctx := context.Background()
	a, b, fake, srv := serveAssignerPair(t)
	defer srv.Close()
	l1, err := a.Acquire(ctx, "account/ha", time.Minute)
	if err != nil {
		t.Fatalf("A Acquire: %v", err)
	}
	fake.mu.Lock()
	obj := fake.objs[leaseName("account/ha")]
	obj.Spec.RenewTime = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Add(-2 * time.Minute).Format(time.RFC3339)
	fake.mu.Unlock()
	l2, err := b.Acquire(ctx, "account/ha", time.Minute)
	if err != nil {
		t.Fatalf("B acquire expired lease: %v", err)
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
	l3, err := a.Acquire(ctx, "account/ha", time.Minute)
	if err != nil {
		t.Fatalf("A reacquire after release: %v", err)
	}
	if l3.Epoch <= l2.Epoch {
		t.Fatalf("reacquire epoch = %d, want > %d", l3.Epoch, l2.Epoch)
	}
	if err := a.Release(ctx, l3); err != nil {
		t.Fatalf("cleanup release: %v", err)
	}
}

// TestK8sConcurrentAcquireSingleWinner 覆盖两个 owner 并发创建同一 Lease：
// 只有一方成功，另一方得到 ErrHeld，避免双 owner 写入。
func TestK8sConcurrentAcquireSingleWinner(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a, b, _, srv := serveAssignerPair(t)
	defer srv.Close()
	start := make(chan struct{})
	type result struct {
		owner string
		l     lease.Lease
		err   error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for _, item := range []struct {
		owner string
		a     *Assigner
	}{{"a", a}, {"b", b}} {
		wg.Add(1)
		go func(owner string, assigner *Assigner) {
			defer wg.Done()
			<-start
			l, err := assigner.Acquire(ctx, "account/race", time.Minute)
			results <- result{owner: owner, l: l, err: err}
		}(item.owner, item.a)
	}
	close(start)
	wg.Wait()
	close(results)
	var winners, held int
	var winner result
	for res := range results {
		if res.err == nil {
			winners++
			winner = res
			if res.l.Epoch != 1 || res.l.Owner != "owner-"+res.owner {
				t.Fatalf("winner lease = %+v", res.l)
			}
			continue
		}
		if !errors.Is(res.err, lease.ErrHeld) {
			t.Fatalf("loser %s error = %v, want ErrHeld", res.owner, res.err)
		}
		held++
	}
	if winners != 1 || held != 1 {
		t.Fatalf("winners=%d held=%d, want exactly 1/1", winners, held)
	}
	assigner := a
	if winner.owner == "b" {
		assigner = b
	}
	if err := assigner.Release(ctx, winner.l); err != nil {
		t.Fatalf("release winner: %v", err)
	}
}
