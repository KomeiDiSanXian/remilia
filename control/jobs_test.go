package control

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestJobReadEndpointsListStatusHistoryAndRetentionBounds(t *testing.T) {
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	next := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var historyLimits []int
	var statusRef JobRef
	var listAccount identity.AccountRef
	fake := &fakeWrites{}
	cfg := writeTestConfig()
	fake.install(&cfg)
	cfg.Tokens = []TokenRule{
		{Name: "viewer", Token: "viewer-token", Role: RoleViewer},
		{Name: "operator", Token: "operator-token", Role: RoleOperator},
	}
	cfg.JobList = func(_ context.Context, ref identity.AccountRef) ([]JobState, error) {
		mu.Lock()
		listAccount = ref
		mu.Unlock()
		return []JobState{
			{Name: "plugin/job", Kind: "job", State: "succeeded", Runs: 2, Next: next},
			{Name: "scheduler/cron", Kind: "cron", Schedule: "0 9 * * *", Timezone: "Asia/Shanghai", Singleton: true, MissedPolicy: "run-once"},
		}, nil
	}
	cfg.JobStatus = func(_ context.Context, ref JobRef) (JobState, error) {
		mu.Lock()
		statusRef = ref
		mu.Unlock()
		if ref.Job == "missing" {
			return JobState{}, NotFoundf("unknown job %q", ref.Job)
		}
		return JobState{Name: ref.Job, Kind: "job", State: "succeeded", Runs: 3, Next: next, Singleton: true}, nil
	}
	cfg.JobHistory = func(_ context.Context, ref JobRef, limit int) ([]JobRecord, error) {
		mu.Lock()
		historyLimits = append(historyLimits, limit)
		mu.Unlock()
		if ref.Job == "missing" {
			return nil, NotFoundf("unknown job %q", ref.Job)
		}
		return []JobRecord{{
			Run: 1, Start: next.Add(-time.Minute), End: next, ScheduledAt: next,
			Duration: time.Second, Attempts: 2, Success: true,
		}}, nil
	}
	cfg.JobMetrics = func() []JobMetric {
		return []JobMetric{
			{
				Account: account, Source: "scheduler",
				Stats: JobMetricStats{
					Scheduled: 2, Runs: 5, Failures: 1, Retries: 3, Missed: 4,
					LeaderSkips: 6, RetentionCleanup: 7, Corrupt: 1, StaleCommits: 2,
				},
			},
			{
				Account: account, Source: "job",
				Stats: JobMetricStats{Scheduled: 1, Runs: 1, Retries: 2},
			},
		}
	}
	server, err := New(cfg)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
	})
	base := "http://" + server.Addr()

	// viewer 允许只读查询。
	res := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/jobs/default/onebot/10001/list", Token: "viewer-token"})
	if res.Status != http.StatusOK {
		t.Fatalf("list = %d %s", res.Status, res.Body)
	}
	var list jobReadResponse
	if err := jsonx.Unmarshal(res.Body, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if list.Account != account || len(list.Jobs) != 2 || list.Jobs[0].Name != "plugin/job" || list.Jobs[1].Timezone != "Asia/Shanghai" {
		t.Fatalf("list response = %+v", list)
	}
	mu.Lock()
	if listAccount != account {
		t.Fatalf("list account = %+v", listAccount)
	}
	mu.Unlock()

	// status 支持包含 '/' 的 job 名。
	res = do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/jobs/default/onebot/10001/plugin/job/status", Token: "viewer-token"})
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d %s", res.Status, res.Body)
	}
	var statusResp jobReadResponse
	if err := jsonx.Unmarshal(res.Body, &statusResp); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if statusResp.Job == nil || statusResp.Job.Name != "plugin/job" || statusResp.Job.Runs != 3 || !statusResp.Job.Singleton {
		t.Fatalf("status response = %+v", statusResp)
	}
	mu.Lock()
	if statusRef.Job != "plugin/job" {
		t.Fatalf("status ref = %+v", statusRef)
	}
	mu.Unlock()

	// history 默认 20，超界 limit 被钳制到 500，非正数回落默认值。
	res = do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/jobs/default/onebot/10001/plugin/job/history?limit=9999", Token: "viewer-token"})
	if res.Status != http.StatusOK {
		t.Fatalf("history = %d %s", res.Status, res.Body)
	}
	var historyResp jobReadResponse
	if err := jsonx.Unmarshal(res.Body, &historyResp); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if historyResp.Limit != MaxJobHistoryLimit || historyResp.Retention == nil || historyResp.Retention.MaxReturned != MaxJobHistoryLimit || len(historyResp.History) != 1 {
		t.Fatalf("history response = %+v", historyResp)
	}
	if historyResp.History[0].Attempts != 2 || !historyResp.History[0].Success || historyResp.History[0].ScheduledAt != next {
		t.Fatalf("history record = %+v", historyResp.History[0])
	}
	res = do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/jobs/default/onebot/10001/plugin/job/history?limit=bad", Token: "viewer-token"})
	if res.Status != http.StatusOK {
		t.Fatalf("history bad limit = %d %s", res.Status, res.Body)
	}
	mu.Lock()
	if len(historyLimits) != 2 || historyLimits[0] != MaxJobHistoryLimit || historyLimits[1] != DefaultJobHistoryLimit {
		t.Fatalf("history limits = %v", historyLimits)
	}
	mu.Unlock()

	// 未授权只读请求被拒绝；未知 job 404；未知动作 404；无 token 写仍拒绝。
	if res := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/jobs/default/onebot/10001/list"}); res.Status != http.StatusUnauthorized {
		t.Fatalf("unauth list = %d", res.Status)
	}
	if res := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/jobs/default/onebot/10001/missing/status", Token: "viewer-token"}); res.Status != http.StatusNotFound {
		t.Fatalf("missing status = %d %s", res.Status, res.Body)
	}
	if res := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/jobs/default/onebot/10001/plugin/job/pause", Token: "viewer-token"}); res.Status != http.StatusNotFound {
		t.Fatalf("unknown action = %d %s", res.Status, res.Body)
	}
	if res := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/jobs/bad/list", Token: "viewer-token"}); res.Status != http.StatusBadRequest {
		t.Fatalf("bad list path = %d %s", res.Status, res.Body)
	}

	// Prometheus metrics 暴露文档化的 scheduler/job 指标名与 source 标签。
	res = do(t, requestSpec{Method: http.MethodGet, URL: base + "/metrics", Token: "viewer-token"})
	if res.Status != http.StatusOK {
		t.Fatalf("metrics = %d", res.Status)
	}
	body := string(res.Body)
	for _, name := range []string{
		"remilia_v2_scheduler_jobs_scheduled_total",
		"remilia_v2_scheduler_jobs_runs_total",
		"remilia_v2_scheduler_jobs_failures_total",
		"remilia_v2_scheduler_jobs_retries_total",
		"remilia_v2_scheduler_jobs_missed_total",
		"remilia_v2_scheduler_jobs_leader_skips_total",
		"remilia_v2_scheduler_jobs_retention_cleanup_total",
		"remilia_v2_scheduler_jobs_corrupt_records_total",
		"remilia_v2_scheduler_jobs_stale_commit_rejections_total",
	} {
		if !strings.Contains(body, name) {
			t.Fatalf("metrics missing %s", name)
		}
	}
	if !strings.Contains(body, `source="scheduler"`) || !strings.Contains(body, `source="job"`) {
		t.Fatalf("metrics missing source labels: %s", body)
	}
}
