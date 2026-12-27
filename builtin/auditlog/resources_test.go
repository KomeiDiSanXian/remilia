package auditlog

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestRetentionResourcesDescriptorLifecycle 验证 auditlog 描述符在 Setup 只注册 worker，
// Activate 启动、Deactivate 停止并停 ticker，Teardown/Close 关闭资源与存储且幂等。
func TestRetentionResourcesDescriptorLifecycle(t *testing.T) {
	d := New()
	pctx := &plugin.Context{
		Ctx:        context.Background(),
		PluginName: "auditlog",
		Engine:     engine.New(),
		State:      state.NewMemory(),
		Config:     map[string]any{"dir": t.TempDir(), "backend": backendJSONL, "retention_interval": "1h"},
	}
	inst, err := d.Setup(pctx)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	p := inst.(*Plugin)
	if p.resources == nil {
		t.Fatal("Setup did not create plugin.Resources scope")
	}
	if got := p.resources.Running(); got != 0 {
		t.Fatalf("standby Running() = %d, want 0", got)
	}
	ticker := newManualRetentionTicker()
	p.newTicker = ticker.source
	ran := make(chan struct{}, 1)
	p.onRetention = func() { ran <- struct{}{} }

	if err := d.Activate(pctx); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if got := p.resources.Running(); got != 1 {
		t.Fatalf("active Running() = %d, want 1", got)
	}
	ticker.Tick()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("retention worker did not process tick after Activate")
	}

	if err := d.Deactivate(pctx); err != nil {
		t.Fatalf("Deactivate: %v", err)
	}
	if got := p.resources.Running(); got != 0 {
		t.Fatalf("Running() after Deactivate = %d, want 0", got)
	}
	select {
	case <-ticker.Stopped():
	case <-time.After(5 * time.Second):
		t.Fatal("ticker not stopped after Deactivate")
	}

	if err := d.Teardown(pctx); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := p.startRetention(context.Background()); !errors.Is(err, plugin.ErrResourcesClosed) {
		t.Fatalf("startRetention after Close = %v, want ErrResourcesClosed", err)
	}
}

type orderedCloseAuditStore struct {
	cleanupStarted chan struct{}
	cleanupDone    chan struct{}
	closeErr       error
}

func (s *orderedCloseAuditStore) Append(context.Context, Record) error { return nil }
func (s *orderedCloseAuditStore) Search(context.Context, Filter) ([]Record, error) {
	return nil, nil
}
func (s *orderedCloseAuditStore) Recent(context.Context, int) ([]Record, error) {
	return nil, nil
}
func (s *orderedCloseAuditStore) Stats(context.Context, time.Time) (Stats, error) {
	return Stats{}, nil
}
func (s *orderedCloseAuditStore) Cleanup(ctx context.Context, _ time.Time) (int, error) {
	close(s.cleanupStarted)
	<-ctx.Done()
	close(s.cleanupDone)
	return 0, ctx.Err()
}
func (s *orderedCloseAuditStore) Close() error {
	select {
	case <-s.cleanupDone:
		return s.closeErr
	default:
		return errors.Join(s.closeErr, errors.New("store closed before worker stopped"))
	}
}

// TestAuditRetentionCloseWaitsWorkerThenClosesStoreAndJoinsErrors 验证 Close 先取消并等待
// worker 退出，再执行存储 Close cleanup；存储 Close 错误被保留且重复 Close 幂等。
func TestAuditRetentionCloseWaitsWorkerThenClosesStoreAndJoinsErrors(t *testing.T) {
	closeErr := errors.New("audit store close failed")
	store := &orderedCloseAuditStore{
		cleanupStarted: make(chan struct{}),
		cleanupDone:    make(chan struct{}),
		closeErr:       closeErr,
	}
	ticker := newManualRetentionTicker()
	p := &Plugin{
		backend:           backendJSONL,
		retention:         1,
		retentionInterval: time.Hour,
		now:               time.Now,
		logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:             store,
		newTicker:         ticker.source,
	}
	if err := p.startRetention(context.Background()); err != nil {
		t.Fatalf("startRetention: %v", err)
	}
	ticker.Tick()
	select {
	case <-store.cleanupStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("retention worker did not enter Cleanup")
	}
	err := p.Close()
	if !errors.Is(err, closeErr) {
		t.Fatalf("Close error = %v, want wrapped %v", err, closeErr)
	}
	if strings.Contains(err.Error(), "store closed before worker stopped") {
		t.Fatalf("store closed before worker exited: %v", err)
	}
	select {
	case <-ticker.Stopped():
	case <-time.After(5 * time.Second):
		t.Fatal("ticker not stopped after Close")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
}
