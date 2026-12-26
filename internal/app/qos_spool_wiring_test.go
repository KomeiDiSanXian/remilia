package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type quotaPlatformCapture struct {
	source any
}

func newQuotaProbeRegistry(t *testing.T, capture *quotaPlatformCapture, handled chan<- struct{}) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       "quota-probe",
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceBuiltin,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				capture.source = pctx.Services["platform"]
				pctx.Engine.OnCommand(event.KindGroupMessage, "ping").ID("quota-probe/ping").Handle(func(*engine.Context) error {
					handled <- struct{}{}
					return nil
				})
				return struct{}{}, nil
			},
		}
	})
	if err != nil {
		t.Fatalf("Register quota probe: %v", err)
	}
	return reg
}

func quotaOneBotConfig(dir, mode string) (*Config, AccountConfig) {
	cfg := &Config{
		Version: 1,
		HA: HAConfig{
			Mode:    "process",
			Profile: "standard",
			Lease:   LeaseConfig{Backend: "memory"},
			Spool:   SpoolConfig{Backend: "wal", HistoryRetention: "48h"},
			Outbox:  OutboxConfig{Backend: "file"},
		},
		State: StateConfig{Backend: "memory"},
		QoS: QoSConfig{
			PerSecond: 1,
			Burst:     1,
			OverQuota: mode,
		},
	}
	ac := AccountConfig{
		Tenant:      "t",
		Platform:    "onebot",
		Account:     "a",
		SpoolDir:    filepath.Join(dir, "spool"),
		OutboxDir:   filepath.Join(dir, "outbox"),
		StateDir:    filepath.Join(dir, "state"),
		ReplyPolicy: "fail",
		OneBot: OneBotConfig{
			Mode:   "http_post",
			Listen: "127.0.0.1:0",
			APIURL: "http://127.0.0.1:1",
			Path:   "/",
		},
	}
	return cfg, ac
}

func oneBotPingBody(messageID int) string {
	return fmt.Sprintf(`{"post_type":"message","message_type":"group","sub_type":"normal","time":1700000000,"self_id":10001,"message_id":%d,"group_id":20002,"user_id":30003,"raw_message":"/ping","message":[{"type":"text","data":{"text":"/ping"}}],"sender":{"user_id":30003,"nickname":"alice","role":"member"}}`, messageID)
}

func postQuotaWebhook(t *testing.T, ctx context.Context, url, body string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST webhook: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// TestBuildRuntimeWebhookQuotaReject533 回归 #533：真实 BuildRuntimeWithOptions
// 路径下 OneBot http_post 直接 append 使用与 runtime 同一个 GuardedSpool；
// 超配额请求在返回 204 前被拒绝为可重试 503，已接受事件正常处理并提交，
// spool 不留下悬挂 pending，QoS 指标与 limiter 统计一致。
func TestBuildRuntimeWebhookQuotaReject533(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	cfg, ac := quotaOneBotConfig(dir, "reject")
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
	if !ok {
		t.Fatalf("platform source %T does not expose Addr", capture.source)
	}
	addr := addressed.Addr()
	if addr == "" {
		t.Fatal("webhook listen address is empty after Start")
	}
	url := "http://" + addr + "/"

	if status := postQuotaWebhook(t, ctx, url, oneBotPingBody(42)); status != http.StatusNoContent {
		t.Fatalf("first over-quota-free request status = %d, want 204", status)
	}
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for handler (deadlock guard)")
	}
	// #759 之后 drain 会关闭直接 append 入口；quota reject 在运行期验证。
	if status := postQuotaWebhook(t, ctx, url, oneBotPingBody(43)); status != http.StatusServiceUnavailable {
		t.Fatalf("over-quota request status = %d, want 503", status)
	}
	select {
	case <-handled:
		t.Fatal("over-quota event was handled")
	default:
	}
	if got := rt.SpoolStats(); got.Appended != 1 || got.Committed != 1 || got.Pending != 0 {
		t.Fatalf("spool stats after rejected event = %+v, want no stranded pending record", got)
	}
	status := rt.QoSStatus()
	if !status.QuotaEnabled || status.OverQuota != "reject" ||
		status.Throttled != 1 || status.ThrottledByReason["rate"] != 1 {
		t.Fatalf("QoS status = %+v, want throttled=1 rate=1", status)
	}
	drainCtx, drainCancel := context.WithTimeout(ctx, 5*time.Second)
	res, err := rt.Drain(drainCtx)
	drainCancel()
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if res.SpoolPending != 0 {
		t.Fatalf("drain result = %+v, want spool pending 0", res)
	}
	if got := rt.SpoolStats(); got.Appended != 1 || got.Committed != 1 || got.Pending != 0 {
		t.Fatalf("spool stats after drain = %+v, want appended=1 committed=1 pending=0", got)
	}
}
