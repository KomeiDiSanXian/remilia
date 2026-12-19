package k8slease

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/leasetest"
)

type fakeRequest struct {
	method        string
	path          string
	authorization string
	contentType   string
}

type fakeAPI struct {
	mu              sync.Mutex
	nextRV          int
	objs            map[string]*leaseObject
	failGet         atomic.Bool
	failPut         atomic.Bool
	failPost        atomic.Bool
	conflictNextPut atomic.Int32
	conflicts       int
	requests        []fakeRequest
	hook            func(w http.ResponseWriter, r *http.Request, body []byte) bool
}

func newFakeAPI(t *testing.T) (*fakeAPI, *httptest.Server) {
	t.Helper()
	return newFakeAPIWithHandler(t, false)
}

func newFakeAPIWithHandler(t *testing.T, tlsServer bool) (*fakeAPI, *httptest.Server) {
	t.Helper()
	f := &fakeAPI{objs: make(map[string]*leaseObject)}
	var srv *httptest.Server
	if tlsServer {
		srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	} else {
		srv = httptest.NewServer(http.HandlerFunc(f.serve))
	}
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeAPI) setHook(hook func(w http.ResponseWriter, r *http.Request, body []byte) bool) {
	f.mu.Lock()
	f.hook = hook
	f.mu.Unlock()
}

func (f *fakeAPI) requestSnapshot() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

func (f *fakeAPI) conflictCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conflicts
}

func (f *fakeAPI) object(key string) (*leaseObject, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objs[leaseName(key)]
	if !ok {
		return nil, false
	}
	cp := *obj
	if obj.Metadata.Labels != nil {
		cp.Metadata.Labels = make(map[string]string, len(obj.Metadata.Labels))
		maps.Copy(cp.Metadata.Labels, obj.Metadata.Labels)
	}
	return &cp, true
}

func (f *fakeAPI) backdateRenew(t *testing.T, key string, age time.Duration) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objs[leaseName(key)]
	if !ok {
		t.Fatalf("backdateRenew: object for %q not found", key)
	}
	obj.Spec.RenewTime = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Add(-age).Format(time.RFC3339)
}

func (f *fakeAPI) seed(t *testing.T, key, holder string, transitions int32, renewAgo time.Duration) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextRV++
	obj := &leaseObject{}
	obj.Metadata.Name = leaseName(key)
	obj.Metadata.Namespace = "default"
	obj.Metadata.ResourceVersion = "rv-" + strconv.Itoa(f.nextRV)
	obj.Spec.HolderIdentity = holder
	obj.Spec.LeaseDurationSeconds = 60
	now := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	obj.Spec.AcquireTime = now.Add(-renewAgo).Format(time.RFC3339)
	obj.Spec.RenewTime = now.Add(-renewAgo).Format(time.RFC3339)
	obj.Spec.LeaseTransitions = transitions
	f.objs[obj.Metadata.Name] = obj
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{
		method:        r.Method,
		path:          r.URL.Path,
		authorization: r.Header.Get("Authorization"),
		contentType:   r.Header.Get("Content-Type"),
	})
	hook := f.hook
	f.mu.Unlock()
	if hook != nil && hook(w, r, body) {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// apis/coordination.k8s.io/v1/namespaces/{ns}/leases[/{name}]
	if len(parts) < 6 || len(parts) > 7 || parts[0] != "apis" || parts[3] != "namespaces" || parts[5] != "leases" {
		http.NotFound(w, r)
		return
	}
	name := ""
	if len(parts) == 7 {
		name = parts[6]
	}
	switch {
	case r.Method == http.MethodGet && name != "":
		if f.failGet.Load() {
			http.Error(w, "injected GET failure", http.StatusServiceUnavailable)
			return
		}
		obj, ok := f.objs[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = writeJSON(w, obj)
	case r.Method == http.MethodPost && name == "":
		if f.failPost.Load() {
			http.Error(w, "injected POST failure", http.StatusServiceUnavailable)
			return
		}
		var obj leaseObject
		if err := jsonx.Unmarshal(body, &obj); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, exists := f.objs[obj.Metadata.Name]; exists {
			f.conflicts++
			http.Error(w, "already exists", http.StatusConflict)
			return
		}
		f.nextRV++
		obj.Metadata.ResourceVersion = "rv-" + strconv.Itoa(f.nextRV)
		f.objs[obj.Metadata.Name] = &obj
		w.WriteHeader(http.StatusCreated)
		_ = writeJSON(w, obj)
	case r.Method == http.MethodPut && name != "":
		if f.failPut.Load() {
			http.Error(w, "injected PUT failure", http.StatusServiceUnavailable)
			return
		}
		obj, ok := f.objs[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if f.conflictNextPut.Add(-1) >= 0 {
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		var next leaseObject
		if err := jsonx.Unmarshal(body, &next); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if next.Metadata.ResourceVersion != obj.Metadata.ResourceVersion {
			f.conflicts++
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		f.nextRV++
		next.Metadata.ResourceVersion = "rv-" + strconv.Itoa(f.nextRV)
		*obj = next
		_ = writeJSON(w, obj)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) error {
	data, err := jsonx.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func testAssigner(t *testing.T) (*Assigner, *fakeAPI) {
	t.Helper()
	fake, srv := newFakeAPI(t)
	a, err := New(Config{
		Namespace:  "default",
		Owner:      "me",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a, fake
}

type k8sTestBackend struct {
	fake *fakeAPI
	srv  *httptest.Server
}

func newK8sTestBackend(t *testing.T) *k8sTestBackend {
	t.Helper()
	fake, srv := newFakeAPI(t)
	return &k8sTestBackend{fake: fake, srv: srv}
}

func (b *k8sTestBackend) Open(t *testing.T, owner string) lease.Assigner {
	t.Helper()
	a, err := New(Config{
		Namespace:  "default",
		Owner:      owner,
		BaseURL:    b.srv.URL,
		HTTPClient: b.srv.Client(),
	})
	if err != nil {
		t.Fatalf("New(%s): %v", owner, err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func (b *k8sTestBackend) Expire(t *testing.T, key string) {
	t.Helper()
	b.fake.backdateRenew(t, key, 2*time.Minute)
}

// TestK8sLeaseContract 运行跨后端契约套件（#397）。
func TestK8sLeaseContract(t *testing.T) {
	leasetest.Run(t, leasetest.Suite{
		New:                    func(t *testing.T) leasetest.Backend { return newK8sTestBackend(t) },
		SupportsExpiryTakeover: true,
		WatchEvents:            false,
		WatchClosesOnCancel:    true,
	})
}

func TestAcquireRenewReleaseEpoch(t *testing.T) {
	ctx := context.Background()
	a, _ := testAssigner(t)
	l1, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if l1.Epoch != 1 || l1.Owner != "me" {
		t.Fatalf("unexpected lease: %+v", l1)
	}
	if _, err := a.Acquire(ctx, "account/a", time.Minute); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("second Acquire = %v, want ErrHeld", err)
	}
	if err := a.Renew(ctx, l1); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := a.Release(ctx, l1); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old Renew = %v, want ErrStale", err)
	}
}

func TestExpiredLeaseTakeover(t *testing.T) {
	ctx := context.Background()
	a, fake := testAssigner(t)
	l1, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	fake.backdateRenew(t, "account/a", 2*time.Minute)
	l2, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after expiry: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
}

// TestFakeAPIDuplicateCreateReturnsConflict 确认测试 fake API 在重复创建时返回 409，
// 而不是覆盖已有对象（#397）。
func TestFakeAPIDuplicateCreateReturnsConflict(t *testing.T) {
	fake, srv := newFakeAPI(t)
	obj := leaseObject{}
	obj.Metadata.Name = "dup"
	obj.Metadata.Namespace = "default"
	obj.Spec.HolderIdentity = "me"
	obj.Spec.LeaseDurationSeconds = 60
	body, err := jsonx.Marshal(obj)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	url := srv.URL + "/apis/coordination.k8s.io/v1/namespaces/default/leases"
	post := func() int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(); code != http.StatusCreated {
		t.Fatalf("first POST status = %d, want 201", code)
	}
	if code := post(); code != http.StatusConflict {
		t.Fatalf("second POST status = %d, want 409", code)
	}
	if got := fake.conflictCount(); got != 1 {
		t.Fatalf("conflict count = %d, want 1", got)
	}
}

// TestAcquireConflictRetryPaths 覆盖 POST 创建冲突重试成功、持续冲突返回 ErrHeld
// 以及 PUT 更新冲突后的重试（#397）。
func TestAcquireConflictRetryPaths(t *testing.T) {
	ctx := context.Background()
	t.Run("create-conflict-once", func(t *testing.T) {
		fake, srv := newFakeAPI(t)
		var posts atomic.Int32
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPost && posts.Add(1) == 1 {
				http.Error(w, "conflict", http.StatusConflict)
				return true
			}
			return false
		})
		a, err := New(Config{Namespace: "default", Owner: "me", BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		l, err := a.Acquire(ctx, "account/conflict", time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if l.Epoch != 1 || posts.Load() != 2 {
			t.Fatalf("lease=%+v posts=%d, want epoch=1 posts=2", l, posts.Load())
		}
	})
	t.Run("create-conflict-persistent", func(t *testing.T) {
		fake, srv := newFakeAPI(t)
		var posts atomic.Int32
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPost {
				posts.Add(1)
				http.Error(w, "conflict", http.StatusConflict)
				return true
			}
			return false
		})
		a, err := New(Config{Namespace: "default", Owner: "me", BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := a.Acquire(ctx, "account/conflict", time.Minute); !errors.Is(err, lease.ErrHeld) {
			t.Fatalf("Acquire persistent conflict = %v, want ErrHeld", err)
		}
		if got := posts.Load(); got != 5 {
			t.Fatalf("POST attempts = %d, want 5", got)
		}
	})
	t.Run("update-conflict-retry", func(t *testing.T) {
		fake, srv := newFakeAPI(t)
		fake.seed(t, "account/conflict", "old-owner", 1, 2*time.Minute)
		var puts atomic.Int32
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPut && puts.Add(1) == 1 {
				http.Error(w, "conflict", http.StatusConflict)
				return true
			}
			return false
		})
		a, err := New(Config{Namespace: "default", Owner: "me", BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		l, err := a.Acquire(ctx, "account/conflict", time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if l.Epoch != 2 || puts.Load() != 2 {
			t.Fatalf("lease=%+v puts=%d, want epoch=2 puts=2", l, puts.Load())
		}
	})
}

// TestConcurrentAcquireSingleWinnerConflictPath 通过 hook 让两个 owner 的首个 GET
// 都返回 404 后再竞争 POST，确定性地覆盖 409 冲突路径且只产生一个赢家（#397）。
func TestConcurrentAcquireSingleWinnerConflictPath(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeAPI(t)
	var gets atomic.Int32
	var firstGETs sync.WaitGroup
	firstGETs.Add(2)
	fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.Method == http.MethodGet {
			if gets.Add(1) <= 2 {
				firstGETs.Done()
				firstGETs.Wait()
				// 两个首个 GET 必须都返回 404 后再竞争 POST（#519）；若放行后由服务端重查，
				// 先完成 POST 的一方会让另一方 GET 看到已有 lease，从而不触发 409。
				http.NotFound(w, r)
				return true
			}
		}
		return false
	})
	open := func(owner string) *Assigner {
		t.Helper()
		a, err := New(Config{Namespace: "default", Owner: owner, BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("New(%s): %v", owner, err)
		}
		return a
	}
	a, b := open("owner-a"), open("owner-b")
	start := make(chan struct{})
	type result struct {
		l   lease.Lease
		err error
	}
	res := make(chan result, 2)
	for _, assigner := range []*Assigner{a, b} {
		go func(assigner *Assigner) {
			<-start
			l, err := assigner.Acquire(ctx, "account/race", time.Minute)
			res <- result{l: l, err: err}
		}(assigner)
	}
	close(start)
	successes := 0
	held := 0
	for range 2 {
		got := <-res
		switch {
		case got.err == nil:
			successes++
			if got.l.Epoch != 1 {
				t.Fatalf("winner epoch = %d, want 1", got.l.Epoch)
			}
		case errors.Is(got.err, lease.ErrHeld):
			held++
		default:
			t.Fatalf("unexpected Acquire error: %v", got.err)
		}
	}
	if successes != 1 || held != 1 {
		t.Fatalf("successes=%d held=%d, want 1/1", successes, held)
	}
	if got := fake.conflictCount(); got != 1 {
		t.Fatalf("conflict count = %d, want 1", got)
	}
}

func TestRenewErrorPaths(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*Assigner, *fakeAPI, lease.Lease) {
		t.Helper()
		a, fake := testAssigner(t)
		l, err := a.Acquire(ctx, "account/renew", time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		return a, fake, l
	}
	t.Run("stale-owner", func(t *testing.T) {
		a, _, l := setup(t)
		bad := l
		bad.Owner = "intruder"
		if err := a.Renew(ctx, bad); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("Renew stale owner = %v, want ErrStale", err)
		}
	})
	t.Run("stale-epoch", func(t *testing.T) {
		a, _, l := setup(t)
		bad := l
		bad.Epoch++
		if err := a.Renew(ctx, bad); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("Renew stale epoch = %v, want ErrStale", err)
		}
	})
	t.Run("expired", func(t *testing.T) {
		a, fake, l := setup(t)
		fake.backdateRenew(t, "account/renew", 2*time.Minute)
		if err := a.Renew(ctx, l); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("Renew expired = %v, want ErrStale", err)
		}
	})
	t.Run("not-found", func(t *testing.T) {
		a, _, _ := setup(t)
		l := lease.Lease{Key: "missing", Owner: "me", Epoch: 1, Expires: time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)}
		if err := a.Renew(ctx, l); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("Renew missing = %v, want ErrStale", err)
		}
	})
	t.Run("put-conflict", func(t *testing.T) {
		a, fake, l := setup(t)
		var puts atomic.Int32
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPut {
				puts.Add(1)
				http.Error(w, "conflict", http.StatusConflict)
				return true
			}
			return false
		})
		err := a.Renew(ctx, l)
		if err == nil || errors.Is(err, lease.ErrStale) {
			t.Fatalf("Renew persistent conflict = %v, want retryable conflict error", err)
		}
		if got := puts.Load(); got != maxLeaseUpdateAttempts {
			t.Fatalf("Renew PUT attempts = %d, want %d", got, maxLeaseUpdateAttempts)
		}
		// 清除冲突后可恢复续约。
		fake.setHook(nil)
		if err := a.Renew(ctx, l); err != nil {
			t.Fatalf("Renew after conflict cleared: %v", err)
		}
	})
	t.Run("non-200-get", func(t *testing.T) {
		a, fake, l := setup(t)
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodGet {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return true
			}
			return false
		})
		err := a.Renew(ctx, l)
		if err == nil || !strings.Contains(err.Error(), "renew get status 401") {
			t.Fatalf("Renew non-200 GET = %v, want status 401 error", err)
		}
	})
	t.Run("non-200-put", func(t *testing.T) {
		a, fake, l := setup(t)
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPut {
				http.Error(w, "boom", http.StatusInternalServerError)
				return true
			}
			return false
		})
		err := a.Renew(ctx, l)
		if err == nil || !strings.Contains(err.Error(), "renew status 500") {
			t.Fatalf("Renew non-200 PUT = %v, want status 500 error", err)
		}
	})
}

func TestReleaseErrorPaths(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*Assigner, *fakeAPI, lease.Lease) {
		t.Helper()
		a, fake := testAssigner(t)
		l, err := a.Acquire(ctx, "account/release", time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		return a, fake, l
	}
	t.Run("stale-owner", func(t *testing.T) {
		a, fake, l := setup(t)
		bad := l
		bad.Owner = "intruder"
		if err := a.Release(ctx, bad); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("Release stale owner = %v, want ErrStale", err)
		}
		obj, ok := fake.object("account/release")
		if !ok || obj.Spec.HolderIdentity != "me" {
			t.Fatalf("object after stale release = %+v ok=%v", obj, ok)
		}
	})
	t.Run("stale-epoch", func(t *testing.T) {
		a, _, l := setup(t)
		bad := l
		bad.Epoch++
		if err := a.Release(ctx, bad); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("Release stale epoch = %v, want ErrStale", err)
		}
	})
	t.Run("expired", func(t *testing.T) {
		a, fake, l := setup(t)
		fake.backdateRenew(t, "account/release", 2*time.Minute)
		if err := a.Release(ctx, l); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("Release expired = %v, want ErrStale", err)
		}
		obj, _ := fake.object("account/release")
		if obj.Spec.HolderIdentity != "me" {
			t.Fatalf("expired release modified holder: %+v", obj.Spec)
		}
	})
	t.Run("not-found", func(t *testing.T) {
		a, _, _ := setup(t)
		l := lease.Lease{Key: "missing", Owner: "me", Epoch: 1, Expires: time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)}
		if err := a.Release(ctx, l); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("Release missing = %v, want ErrStale", err)
		}
	})
	t.Run("put-conflict", func(t *testing.T) {
		a, fake, l := setup(t)
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPut {
				http.Error(w, "conflict", http.StatusConflict)
				return true
			}
			return false
		})
		err := a.Release(ctx, l)
		if err == nil || errors.Is(err, lease.ErrStale) {
			t.Fatalf("Release conflict = %v, want retryable conflict error (not ErrStale)", err)
		}
		obj, _ := fake.object("account/release")
		if obj.Spec.HolderIdentity != "me" {
			t.Fatalf("conflict release modified holder: %+v", obj.Spec)
		}
	})
	t.Run("non-200-get", func(t *testing.T) {
		a, fake, l := setup(t)
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodGet {
				http.Error(w, "boom", http.StatusInternalServerError)
				return true
			}
			return false
		})
		err := a.Release(ctx, l)
		if err == nil || !strings.Contains(err.Error(), "release get status 500") {
			t.Fatalf("Release non-200 GET = %v, want status 500 error", err)
		}
	})
	t.Run("non-200-put", func(t *testing.T) {
		a, fake, l := setup(t)
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPut {
				http.Error(w, "boom", http.StatusInternalServerError)
				return true
			}
			return false
		})
		err := a.Release(ctx, l)
		if err == nil || !strings.Contains(err.Error(), "release status 500") {
			t.Fatalf("Release non-200 PUT = %v, want status 500 error", err)
		}
	})
	t.Run("success-then-stale-after-takeover", func(t *testing.T) {
		a, fake, l := setup(t)
		if err := a.Release(ctx, l); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if err := a.Release(ctx, l); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("second Release = %v, want ErrStale", err)
		}
		fake.backdateRenew(t, "account/release", 2*time.Minute)
		other, err := New(Config{Namespace: "default", Owner: "other", BaseURL: a.baseURL, HTTPClient: a.client})
		if err != nil {
			t.Fatalf("New other: %v", err)
		}
		l2, err := other.Acquire(ctx, "account/release", time.Minute)
		if err != nil {
			t.Fatalf("Acquire other: %v", err)
		}
		if l2.Epoch != l.Epoch+1 {
			t.Fatalf("takeover epoch = %d, want %d", l2.Epoch, l.Epoch+1)
		}
		if err := a.Release(ctx, l); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("stale Release after takeover = %v, want ErrStale", err)
		}
		if err := a.Renew(ctx, l); !errors.Is(err, lease.ErrStale) {
			t.Fatalf("stale Renew after takeover = %v, want ErrStale", err)
		}
		obj, ok := fake.object("account/release")
		if !ok || obj.Spec.HolderIdentity != "other" {
			t.Fatalf("object after stale ops = %+v ok=%v", obj, ok)
		}
		if err := other.Release(ctx, l2); err != nil {
			t.Fatalf("Release other: %v", err)
		}
	})
}

func TestAcquireNon200Statuses(t *testing.T) {
	ctx := context.Background()
	t.Run("get-401", func(t *testing.T) {
		fake, srv := newFakeAPI(t)
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodGet {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return true
			}
			return false
		})
		a, err := New(Config{Namespace: "default", Owner: "me", BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := a.Acquire(ctx, "account/status", time.Minute); err == nil || !strings.Contains(err.Error(), "get status 401") {
			t.Fatalf("Acquire GET 401 = %v", err)
		}
	})
	t.Run("create-403", func(t *testing.T) {
		fake, srv := newFakeAPI(t)
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPost {
				http.Error(w, "forbidden", http.StatusForbidden)
				return true
			}
			return false
		})
		a, err := New(Config{Namespace: "default", Owner: "me", BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := a.Acquire(ctx, "account/status", time.Minute); err == nil || !strings.Contains(err.Error(), "create status 403") {
			t.Fatalf("Acquire POST 403 = %v", err)
		}
	})
	t.Run("update-500", func(t *testing.T) {
		fake, srv := newFakeAPI(t)
		fake.seed(t, "account/status", "old", 1, 2*time.Minute)
		fake.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodPut {
				http.Error(w, "boom", http.StatusInternalServerError)
				return true
			}
			return false
		})
		a, err := New(Config{Namespace: "default", Owner: "me", BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := a.Acquire(ctx, "account/status", time.Minute); err == nil || !strings.Contains(err.Error(), "update status 500") {
			t.Fatalf("Acquire PUT 500 = %v", err)
		}
	})
}

func TestNewConfigValidationAndEnv(t *testing.T) {
	t.Run("owner-required", func(t *testing.T) {
		if _, err := New(Config{}); err == nil || !strings.Contains(err.Error(), "owner is required") {
			t.Fatalf("New empty owner = %v", err)
		}
	})
	t.Run("missing-service-env", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		if _, err := New(Config{Owner: "me"}); err == nil || !strings.Contains(err.Error(), "KUBERNETES_SERVICE_HOST/PORT") {
			t.Fatalf("New without service env = %v", err)
		}
	})
	t.Run("service-env-base-url", func(t *testing.T) {
		fake, srv := newFakeAPI(t)
		_ = fake
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.1.2.3")
		t.Setenv("KUBERNETES_SERVICE_PORT", "8443")
		a, err := New(Config{Owner: "me", HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("New env: %v", err)
		}
		if a.baseURL != "https://10.1.2.3:8443" || a.namespace != "default" {
			t.Fatalf("assigner = baseURL=%q namespace=%q", a.baseURL, a.namespace)
		}
	})
	t.Run("explicit-base-url-and-injected-client", func(t *testing.T) {
		_, srv := newFakeAPI(t)
		a, err := New(Config{
			Namespace:  "custom",
			Owner:      "me",
			BaseURL:    srv.URL + "/",
			Token:      "tok",
			CAFile:     filepath.Join(t.TempDir(), "does-not-exist.crt"),
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("New injected client should ignore CAFile: %v", err)
		}
		if a.baseURL != strings.TrimRight(srv.URL, "/") || a.namespace != "custom" || a.token != "tok" {
			t.Fatalf("assigner = %+v", a)
		}
	})
	t.Run("ca-errors", func(t *testing.T) {
		_, srv := newFakeAPI(t)
		missing := filepath.Join(t.TempDir(), "missing.crt")
		if _, err := New(Config{Owner: "me", BaseURL: srv.URL, Token: "tok", CAFile: missing}); err == nil || !strings.Contains(err.Error(), "read ca") {
			t.Fatalf("New missing CA = %v", err)
		}
		badCA := filepath.Join(t.TempDir(), "bad.crt")
		if err := os.WriteFile(badCA, []byte("not a pem"), 0o600); err != nil {
			t.Fatalf("write bad CA: %v", err)
		}
		if _, err := New(Config{Owner: "me", BaseURL: srv.URL, Token: "tok", CAFile: badCA}); err == nil || !strings.Contains(err.Error(), "invalid ca") {
			t.Fatalf("New invalid CA = %v", err)
		}
	})
	t.Run("service-account-files", func(t *testing.T) {
		fake, srv := newFakeAPIWithHandler(t, true)
		saDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(saDir, "token"), []byte("file-token\n"), 0o600); err != nil {
			t.Fatalf("write token: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
		if err := os.WriteFile(filepath.Join(saDir, "ca.crt"), certPEM, 0o600); err != nil {
			t.Fatalf("write ca: %v", err)
		}
		a, err := newWithServiceAccountDir(Config{Owner: "me", BaseURL: srv.URL}, saDir)
		if err != nil {
			t.Fatalf("newWithServiceAccountDir: %v", err)
		}
		l, err := a.Acquire(context.Background(), "account/sa", time.Minute)
		if err != nil {
			t.Fatalf("Acquire with service account files: %v", err)
		}
		if err := a.Release(context.Background(), l); err != nil {
			t.Fatalf("Release: %v", err)
		}
		requests := fake.requestSnapshot()
		if len(requests) == 0 || requests[0].authorization != "Bearer file-token" {
			t.Fatalf("service account token not sent: %+v", requests)
		}

		// 缺少 token / ca 文件时给出明确的配置错误。
		missingDir := t.TempDir()
		if _, err := newWithServiceAccountDir(Config{Owner: "me", BaseURL: srv.URL}, missingDir); err == nil || !strings.Contains(err.Error(), "read token") {
			t.Fatalf("missing token file = %v", err)
		}
		if err := os.WriteFile(filepath.Join(missingDir, "token"), []byte("tok"), 0o600); err != nil {
			t.Fatalf("write token only: %v", err)
		}
		if _, err := newWithServiceAccountDir(Config{Owner: "me", BaseURL: srv.URL}, missingDir); err == nil || !strings.Contains(err.Error(), "read ca") {
			t.Fatalf("missing ca file = %v", err)
		}
	})
}

// TestTokenCAAndTLSConfig 用真实自签 TLS 测试验证 Token header、Content-Type
// 和 CA 证书接线（#397）。
func TestTokenCAAndTLSConfig(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeAPIWithHandler(t, true)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	a, err := New(Config{
		Namespace: "tls-ns",
		Owner:     "tls-owner",
		BaseURL:   srv.URL,
		Token:     "secret-token",
		CAFile:    caFile,
	})
	if err != nil {
		t.Fatalf("New TLS: %v", err)
	}
	l, err := a.Acquire(ctx, "account/tls", time.Minute)
	if err != nil {
		t.Fatalf("Acquire over TLS: %v", err)
	}
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew over TLS: %v", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release over TLS: %v", err)
	}
	requests := fake.requestSnapshot()
	if len(requests) == 0 {
		t.Fatal("server recorded no requests")
	}
	for _, req := range requests {
		if req.authorization != "Bearer secret-token" {
			t.Fatalf("%s %s authorization = %q", req.method, req.path, req.authorization)
		}
		if req.method == http.MethodPost || req.method == http.MethodPut {
			if req.contentType != "application/json" {
				t.Fatalf("%s %s content-type = %q", req.method, req.path, req.contentType)
			}
		}
	}
}

func TestCloseNoop(t *testing.T) {
	ctx := context.Background()
	a, _ := testAssigner(t)
	l, err := a.Acquire(ctx, "account/close", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew after no-op Close: %v", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release after no-op Close: %v", err)
	}
}

func TestWatchContextAndCancel(t *testing.T) {
	a, _ := testAssigner(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if ch, err := a.Watch(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch canceled ctx = %v (ch=%v), want context.Canceled", err, ch != nil)
	}
	ctx, cancel2 := context.WithCancel(context.Background())
	ch, err := a.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	cancel2()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("watch channel unexpectedly emitted event")
		}
	case <-deadline.C:
		t.Fatal("watch channel did not close after ctx cancellation")
	}
}
