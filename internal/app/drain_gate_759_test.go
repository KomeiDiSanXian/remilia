package app

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// 回归 #759：BuildRuntimeWithOptions 把 DrainGate 包在 spool 外层并交给适配器；
// Runtime.Drain 后端口仍由 sourceHost 保留，但直接 webhook append 返回 503。
func TestBuildRuntimeWebhookRejectsDirectAppendAfterDrain759(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	cfg, ac := quotaOneBotConfig(dir, "reject")
	cfg.QoS = QoSConfig{}
	handled := make(chan struct{}, 4)
	var capture quotaPlatformCapture
	rt, err := BuildRuntimeWithOptions(ctx, cfg, ac, Deps{
		Registry: newQuotaProbeRegistry(t, &capture, handled),
		Logger:   slog.Default(),
	}, RuntimeOptions{Outbox: &noopOutbox{}, State: state.NewMemory()})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	})
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	addressed, ok := capture.source.(interface{ Addr() string })
	if !ok || addressed.Addr() == "" {
		t.Fatalf("source %T has no listen address", capture.source)
	}
	url := "http://" + addressed.Addr() + "/"
	drainCtx, drainCancel := context.WithTimeout(ctx, 5*time.Second)
	res, err := rt.Drain(drainCtx)
	drainCancel()
	if err != nil || res.Phase != "drained" {
		t.Fatalf("Drain = %+v/%v, want drained", res, err)
	}
	if status := postQuotaWebhook(t, ctx, url, oneBotPingBody(42)); status != http.StatusServiceUnavailable {
		t.Fatalf("direct webhook after Drain status = %d, want 503", status)
	}
	select {
	case <-handled:
		t.Fatal("handler ran for post-drain direct append")
	default:
	}
	if stats := rt.SpoolStats(); stats.Appended != 0 || stats.Pending != 0 {
		t.Fatalf("spool stats after rejected append = %+v, want appended=0 pending=0", stats)
	}
}
