package control

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type integration430Codec struct{}

func (integration430Codec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID: string(d.Receipt), DedupKey: string(d.Receipt),
		Kind: event.KindGroupMessage, Chat: event.Chat{ID: "chat-1"},
	}, nil
}

func (integration430Codec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

func TestControlIntegrationRealAccountManagerDrainResumeDrainAll(t *testing.T) {
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	accounts := []identity.AccountRef{
		{Tenant: "default", Platform: "onebot", Account: "a"},
		{Tenant: "default", Platform: "onebot", Account: "b"},
	}
	factory := func(ref identity.AccountRef) (*runtime.Runtime, error) {
		return runtime.New(runtime.Config{
			Account: ref,
			Sources: []transport.Source{mock.NewSource(ref)},
			Codec:   integration430Codec{},
			Spool:   spool.NewMemory(),
			Handler: runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases: leases, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second,
		NewRuntime: factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Stop(ctx)
	})
	if err := mgr.Start(context.Background(), accounts); err != nil {
		t.Fatalf("Start: %v", err)
	}
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	auditLog, err := OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })
	config := Config{
		Node: "node-it", Addr: "127.0.0.1:0", Now: func() time.Time { return fixedReadNow },
		Tokens: []TokenRule{
			{Name: "viewer", Token: "viewer-it-token", Role: RoleViewer},
			{Name: "operator", Token: "operator-it-token", Role: RoleOperator},
		},
		Secrets:            []string{readTestSecret},
		Accounts:           func() []runtime.AccountStatus { return mgr.Status() },
		Drains:             mgr.DrainMetrics,
		Drain:              mgr.Drain,
		DrainAll:           mgr.DrainAll,
		Resume:             mgr.ResumeAccount,
		AuditStore:         auditLog,
		PlacementReport:    mgr.PlacementReport,
		PlacementRebalance: mgr.RebalancePlacement,
		LogSource:          nil,
	}
	_, base := startServer(t, config)
	viewer, operator := "viewer-it-token", "operator-it-token"

	// 初始快照：两个账号均 owned/ready。
	got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/accounts", Token: viewer})
	if got.Status != http.StatusOK {
		t.Fatalf("accounts = %d %s", got.Status, got.Body)
	}
	var accountsResp struct {
		Node        string                  `json:"node"`
		GeneratedAt time.Time               `json:"generated_at"`
		Accounts    []runtime.AccountStatus `json:"accounts"`
	}
	if err := jsonx.Unmarshal(got.Body, &accountsResp); err != nil {
		t.Fatalf("decode accounts: %v", err)
	}
	if len(accountsResp.Accounts) != 2 || !accountsResp.Accounts[0].Owned || !accountsResp.Accounts[0].Ready ||
		!accountsResp.Accounts[1].Owned || !accountsResp.Accounts[1].Ready {
		t.Fatalf("initial accounts = %+v", accountsResp.Accounts)
	}
	// 只读新增端点也基于真实 manager 状态。
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/spool", Token: viewer}); got.Status != http.StatusOK {
		t.Fatalf("spool = %d %s", got.Status, got.Body)
	}
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/placement", Token: viewer}); got.Status != http.StatusOK {
		t.Fatalf("placement = %d %s", got.Status, got.Body)
	}

	// drain a（幂等）：b 不受影响。
	aURL := base + "/api/v1/accounts/default/onebot/a/drain"
	firstDrain := do(t, requestSpec{
		Method: http.MethodPost, URL: aURL, Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "it-drain-a"},
	})
	if firstDrain.Status != http.StatusOK {
		t.Fatalf("drain a = %d %s", firstDrain.Status, firstDrain.Body)
	}
	var drainResp DrainResponse
	if err := jsonx.Unmarshal(firstDrain.Body, &drainResp); err != nil || drainResp.Result.Phase != runtime.DrainPhaseStopped {
		t.Fatalf("drain a resp = %+v err=%v", drainResp, err)
	}
	replayDrain := do(t, requestSpec{
		Method: http.MethodPost, URL: aURL, Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "it-drain-a"},
	})
	if replayDrain.Status != http.StatusOK || replayDrain.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("drain replay = %d headers=%v", replayDrain.Status, replayDrain.Header)
	}
	status := mgr.Status()
	if len(status) != 2 || status[0].Owned || !status[1].Owned || status[1].Epoch != 1 {
		t.Fatalf("status after drain a = %+v", status)
	}

	// resume a（幂等）：重新获取租约，epoch 递增；b 的 epoch 不变。
	aResumeURL := base + "/api/v1/accounts/default/onebot/a/resume"
	resume := do(t, requestSpec{
		Method: http.MethodPost, URL: aResumeURL, Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "it-resume-a"},
	})
	if resume.Status != http.StatusOK {
		t.Fatalf("resume a = %d %s", resume.Status, resume.Body)
	}
	var resumeResp ResumeResponse
	if err := jsonx.Unmarshal(resume.Body, &resumeResp); err != nil || !resumeResp.Result.Resumed || !resumeResp.Result.Owned || resumeResp.Result.Epoch < 2 {
		t.Fatalf("resume a resp = %+v err=%v", resumeResp, err)
	}
	resumeReplay := do(t, requestSpec{
		Method: http.MethodPost, URL: aResumeURL, Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "it-resume-a"},
	})
	if resumeReplay.Status != http.StatusOK || resumeReplay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("resume replay = %d headers=%v", resumeReplay.Status, resumeReplay.Header)
	}
	status = mgr.Status()
	if len(status) != 2 || !status[0].Owned || status[0].Epoch < 2 || !status[1].Owned || status[1].Epoch != 1 {
		t.Fatalf("status after resume a = %+v", status)
	}

	// 无效转换/未知账号失败且不影响其他账号。
	if got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/accounts/default/onebot/b/resume", Token: operator}); got.Status != http.StatusConflict {
		t.Fatalf("resume running account = %d %s", got.Status, got.Body)
	}
	if got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/accounts/default/onebot/missing/resume", Token: operator}); got.Status != http.StatusNotFound {
		t.Fatalf("resume unknown account = %d %s", got.Status, got.Body)
	}
	status = mgr.Status()
	if !status[0].Owned || !status[1].Owned {
		t.Fatalf("invalid operations affected accounts: %+v", status)
	}

	// 节点级 drain-all（幂等），审计落盘且已脱敏。
	all := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/accounts/drain-all", Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "it-drain-all"},
	})
	if all.Status != http.StatusOK {
		t.Fatalf("drain-all = %d %s", all.Status, all.Body)
	}
	var allResp DrainAllResponse
	if err := jsonx.Unmarshal(all.Body, &allResp); err != nil || allResp.Count != 2 || len(allResp.Results) != 2 {
		t.Fatalf("drain-all resp = %+v err=%v", allResp, err)
	}
	if got := mgr.Accounts(); len(got) != 0 {
		t.Fatalf("accounts after drain-all = %+v", got)
	}
	allReplay := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/accounts/drain-all", Token: operator,
		Headers: map[string]string{HeaderIdempotencyKey: "it-drain-all"},
	})
	if allReplay.Status != http.StatusOK || allReplay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("drain-all replay = %d headers=%v", allReplay.Status, allReplay.Header)
	}

	// 审计查询：viewer 可读，动作/结果完整且不含 token。
	logs := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/logs?limit=100", Token: viewer})
	if logs.Status != http.StatusOK {
		t.Fatalf("logs = %d %s", logs.Status, logs.Body)
	}
	body := string(logs.Body)
	for _, action := range []string{`"action":"drain"`, `"action":"resume"`, `"action":"drain_all"`} {
		if !strings.Contains(body, action) {
			t.Fatalf("audit missing %s: %s", action, body)
		}
	}
	if strings.Contains(body, viewer) || strings.Contains(body, operator) {
		t.Fatalf("audit logs leaked token: %s", body)
	}
	if !strings.Contains(body, string(AuditResultReplayed)) {
		t.Fatalf("audit logs missing replayed events: %s", body)
	}

	// 兼容性：health/ready/metrics 保持可用且包含新旧指标。
	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		got := do(t, requestSpec{Method: http.MethodGet, URL: base + path, Token: viewer})
		if got.Status != http.StatusOK {
			t.Fatalf("%s = %d %s", path, got.Status, got.Body)
		}
		if path == "/metrics" {
			metrics := string(got.Body)
			for _, want := range []string{
				"remilia_v2_build_info", "remilia_v2_account_owned", "remilia_v2_drain_duration_seconds",
				"remilia_v2_admin_sse_subscribers", "remilia_v2_placement_watch_enabled",
			} {
				if !strings.Contains(metrics, want) {
					t.Fatalf("metrics missing %q", want)
				}
			}
		}
	}
	// 放置策略重载回调在真实 manager 上工作：更新为空策略成功。
	if got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/placement/reload", Token: operator}); got.Status != http.StatusForbidden {
		t.Fatalf("operator placement reload = %d, want 403", got.Status)
	}
	_ = errors.Is
}
