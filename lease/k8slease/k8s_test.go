package k8slease

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

type fakeAPI struct {
	mu              sync.Mutex
	nextRV          int
	objs            map[string]*leaseObject
	failGet         atomic.Bool
	failPut         atomic.Bool
	failPost        atomic.Bool
	conflictNextPut atomic.Int32
}

func newFakeAPI(t *testing.T) (*fakeAPI, *httptest.Server) {
	t.Helper()
	f := &fakeAPI{objs: make(map[string]*leaseObject)}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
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
	body, _ := io.ReadAll(r.Body)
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
			http.Error(w, err.Error(), 400)
			return
		}
		if _, exists := f.objs[obj.Metadata.Name]; exists {
			http.Error(w, "already exists", http.StatusConflict)
			return
		}
		obj.Metadata.ResourceVersion = "rv-1"
		f.nextRV = 1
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
			http.Error(w, err.Error(), 400)
			return
		}
		if next.Metadata.ResourceVersion != obj.Metadata.ResourceVersion {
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

func TestAcquireRenewReleaseEpoch(t *testing.T) {
	ctx := context.Background()
	a, fake := testAssigner(t)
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
	_ = fake
}

func TestExpiredLeaseTakeover(t *testing.T) {
	ctx := context.Background()
	a, fake := testAssigner(t)
	l1, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	fake.mu.Lock()
	obj := fake.objs[leaseName("account/a")]
	obj.Spec.RenewTime = time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	fake.mu.Unlock()
	l2, err := a.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after expiry: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
}
