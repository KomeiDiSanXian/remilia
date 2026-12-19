package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// readinessHealthSource 模拟暴露 LastError/LastErrorAt 的平台适配器（#267）。
type readinessHealthSource struct {
	ref identity.AccountRef

	mu  sync.Mutex
	err error
	at  time.Time
}

func (s *readinessHealthSource) Identity() identity.AccountRef { return s.ref }
func (s *readinessHealthSource) Connect(context.Context) error { return nil }
func (s *readinessHealthSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (s *readinessHealthSource) Ack(context.Context, transport.Receipt) error { return nil }
func (s *readinessHealthSource) Nack(context.Context, transport.Receipt, error) error {
	return nil
}
func (s *readinessHealthSource) Shard() (int, int, bool)     { return 0, 1, false }
func (s *readinessHealthSource) Close(context.Context) error { return nil }
func (s *readinessHealthSource) LastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
func (s *readinessHealthSource) LastErrorAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at
}
func (s *readinessHealthSource) setError(err error, at time.Time) {
	s.mu.Lock()
	s.err = err
	s.at = at
	s.mu.Unlock()
}

type readinessCodec struct{}

func (readinessCodec) Decode(transport.Delivery) (event.Event, error) { return event.Event{}, nil }
func (readinessCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

// TestRuntimeReadyzReflectsSourceHealthAndRecovery 覆盖 #267：使用与
// cmd/remilia 生产相同的 readyFunc/AccountManager/control.Config.Ready 接线，
// source 健康故障时 /readyz 返回 503 且 body 暴露 reason/last_error，
// /healthz 保持 200；source 恢复后 /readyz 回到 200。
func TestRuntimeReadyzReflectsSourceHealthAndRecovery(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"}
	src := &readinessHealthSource{ref: account}
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	factory := func(account identity.AccountRef) (*runtime.Runtime, error) {
		return runtime.New(runtime.Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   readinessCodec{},
			Spool:   spool.NewMemory(),
			Handler: runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:        leases,
		LeaseTTL:      time.Minute,
		RenewInterval: 30 * time.Second,
		NewRuntime:    factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := mgr.Start(context.Background(), []identity.AccountRef{account}); err != nil {
		t.Fatalf("manager.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = mgr.Stop(stopCtx)
	})

	admin, err := control.New(control.Config{
		Node:     "node-a",
		Addr:     "127.0.0.1:0",
		Accounts: mgr.Status,
		Ready:    readyFunc(mgr),
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := admin.Start(); err != nil {
		t.Fatalf("admin.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		_ = admin.Stop(stopCtx)
	})
	base := "http://" + admin.Addr()

	if status, body := getJSON(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("initial readyz = %d %s, want 200", status, body)
	}
	if status, body := getJSON(t, base+"/healthz"); status != http.StatusOK {
		t.Fatalf("initial healthz = %d %s, want 200", status, body)
	}

	failedAt := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	src.setError(errors.New("telegram: api error 401: Unauthorized"), failedAt)
	statuses := mgr.Status()
	if len(statuses) != 1 || !statuses[0].Owned || statuses[0].Ready {
		t.Fatalf("manager statuses after source error = %+v, want owned not-ready", statuses)
	}
	if h := statuses[0].Health; h.Ready || h.Reason == "" || !strings.Contains(h.LastError, "401") {
		t.Fatalf("manager health after source error = %+v, want unready with 401", h)
	}
	status, body := getJSON(t, base+"/readyz")
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "not_ready") ||
		!strings.Contains(body, "401") || !strings.Contains(body, account.Key()) {
		t.Fatalf("readyz after source error = %d %s, want 503 with source error detail", status, body)
	}
	if status, body := getJSON(t, base+"/healthz"); status != http.StatusOK {
		t.Fatalf("healthz after source error = %d %s, want 200 liveness", status, body)
	}

	src.setError(nil, time.Time{})
	statuses = mgr.Status()
	if len(statuses) != 1 || !statuses[0].Ready || statuses[0].Health.Reason != "" || statuses[0].Health.LastError != "" {
		t.Fatalf("manager statuses after recovery = %+v, want ready and cleared", statuses)
	}
	if status, body := getJSON(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("readyz after source recovery = %d %s, want 200", status, body)
	}
}
