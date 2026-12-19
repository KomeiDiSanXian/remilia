package app

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// TestBuildRuntimeQoSPersistsAcrossDrainAndResume630 回归 #630：真实
// BuildRuntimeWithOptions + AccountManager 在 file state 后端下 drain/resume
// 重建 Runtime/Limiter 后 DailyUsed 不重置，超配额请求继续被拒绝。
func TestBuildRuntimeQoSPersistsAcrossDrainAndResume630(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	cfg, ac := quotaOneBotConfig(dir, "reject")
	cfg.State = StateConfig{Backend: "file", Dir: filepath.Join(dir, "state")}
	ac.StateDir = filepath.Join(dir, "account-state")
	cfg.QoS.PerSecond = 100
	cfg.QoS.Burst = 5
	cfg.QoS.DailyQuota = 2

	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	handled := make(chan struct{}, 8)
	var mu sync.Mutex
	var capture quotaPlatformCapture
	var runtimes []*runtime.Runtime
	factory := func(ref identity.AccountRef) (*runtime.Runtime, error) {
		local := &quotaPlatformCapture{}
		reg := newQuotaProbeRegistry(t, local, handled)
		rt, err := BuildRuntimeWithOptions(ctx, cfg, ac, Deps{Registry: reg, Logger: slog.Default()}, RuntimeOptions{})
		if err != nil {
			return nil, err
		}
		mu.Lock()
		capture = *local
		runtimes = append(runtimes, rt)
		mu.Unlock()
		return rt, nil
	}
	mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases: leases, LeaseTTL: time.Minute, RenewInterval: 100 * time.Millisecond, NewRuntime: factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	account := ac.AccountRef()
	if err := mgr.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Stop(context.Background()) })
	mu.Lock()
	src := capture.source
	mu.Unlock()
	addressed, ok := src.(interface{ Addr() string })
	if !ok || addressed.Addr() == "" {
		t.Fatalf("source %T missing listen addr", src)
	}
	url := "http://" + addressed.Addr() + "/"
	for i := range 2 {
		if status := postQuotaWebhook(t, ctx, url, oneBotPingBody(100+i)); status != http.StatusNoContent {
			t.Fatalf("request %d status = %d, want 204", i, status)
		}
		select {
		case <-handled:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for handled event (deadlock guard)")
		}
	}
	if statuses := mgr.Status(); len(statuses) != 1 || statuses[0].QoS.DailyUsed != 2 {
		t.Fatalf("status before drain = %+v, want DailyUsed=2", statuses)
	}
	if _, err := mgr.Drain(ctx, account); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	resumed, err := mgr.ResumeAccount(ctx, account)
	if err != nil || !resumed.Resumed {
		t.Fatalf("ResumeAccount = (%+v, %v)", resumed, err)
	}
	statuses := mgr.Status()
	if len(statuses) != 1 || statuses[0].QoS.DailyUsed != 2 || statuses[0].QoS.Throttled != 0 {
		t.Fatalf("status after resume = %+v, want persisted DailyUsed=2", statuses)
	}
	mu.Lock()
	src2 := capture.source
	mu.Unlock()
	addressed2, ok := src2.(interface{ Addr() string })
	if !ok || addressed2.Addr() == "" {
		t.Fatalf("resumed source %T missing listen addr", src2)
	}
	url2 := "http://" + addressed2.Addr() + "/"
	if status := postQuotaWebhook(t, ctx, url2, oneBotPingBody(102)); status != http.StatusServiceUnavailable {
		t.Fatalf("post-resume over-quota status = %d, want 503", status)
	}
	select {
	case <-handled:
		t.Fatal("over-quota event after resume was handled")
	default:
	}
	mu.Lock()
	rt := runtimes[len(runtimes)-1]
	mu.Unlock()
	if got := rt.QoSStatus(); got.DailyUsed != 2 || got.Throttled != 1 || got.ThrottledByReason["daily_quota"] != 1 {
		t.Fatalf("resumed runtime QoSStatus = %+v, want persisted daily quota state", got)
	}
}
