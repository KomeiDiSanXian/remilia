package control

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// JobMetricStats 是单个来源（scheduler/job）的累计指标快照。
type JobMetricStats struct {
	Scheduled        uint64 `json:"scheduled"`
	Runs             uint64 `json:"runs"`
	Failures         uint64 `json:"failures"`
	Retries          uint64 `json:"retries"`
	Missed           uint64 `json:"missed"`
	LeaderSkips      uint64 `json:"leader_skips"`
	RetentionCleanup uint64 `json:"retention_cleanup"`
	Corrupt          uint64 `json:"corrupt"`
	StaleCommits     uint64 `json:"stale_commits"`
}

// JobMetric 是账号级 scheduler/job 指标行。
type JobMetric struct {
	Account identity.AccountRef `json:"account"`
	Source  string              `json:"source"`
	Stats   JobMetricStats      `json:"stats"`
}

const (
	// DefaultJobHistoryLimit 是任务历史查询默认条数。
	DefaultJobHistoryLimit = 20
	// MaxJobHistoryLimit 是 API 层硬上限（存储层仍有自己的 history_limit 约束）。
	MaxJobHistoryLimit = 500
)

type jobReadResponse struct {
	Node        string               `json:"node"`
	GeneratedAt time.Time            `json:"generated_at"`
	Account     identity.AccountRef  `json:"account"`
	Action      string               `json:"action"`
	Job         *JobState            `json:"job,omitempty"`
	Jobs        []JobState           `json:"jobs,omitempty"`
	History     []JobRecord          `json:"history,omitempty"`
	Limit       int                  `json:"limit,omitempty"`
	Retention   *JobRetentionSummary `json:"retention,omitempty"`
}

// JobRetentionSummary 描述 API 可见的保留上界，避免调用方误以为历史无限。
type JobRetentionSummary struct {
	MaxReturned int `json:"max_returned"`
}

func (s *Server) jobReadHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(HeaderRequestID, s.requestID(r))
	w.Header().Set("Cache-Control", "no-store")
	raw := strings.Trim(r.PathValue("rest"), "/")
	if raw == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "job path is required", Code: "invalid"})
		return
	}
	// 兼容 v1 尾部动作：.../jobs/<account>/list 与 .../jobs/<account>/<job>/status|history。
	if strings.HasSuffix(raw, "/list") {
		if s.cfg.JobList == nil {
			writeJSON(w, http.StatusNotFound, errorResponse{Error: "job list endpoint is not enabled", Code: "not_found"})
			return
		}
		account, err := parseJobAccountPath(strings.TrimSuffix(raw, "/list"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid"})
			return
		}
		jobs, err := s.cfg.JobList(r.Context(), account)
		if err != nil {
			status, code := statusForError(err)
			writeJSON(w, status, errorResponse{Error: err.Error(), Code: code})
			return
		}
		if jobs == nil {
			jobs = []JobState{}
		}
		writeJSON(w, http.StatusOK, jobReadResponse{
			Node: s.cfg.Node, GeneratedAt: time.Now().UTC(), Account: account, Action: "list", Jobs: jobs,
		})
		return
	}
	account, job, action := parseJobPath(raw)
	if err := account.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid"})
		return
	}
	if job == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "job name is required", Code: "invalid"})
		return
	}
	ref := JobRef{Account: account, Job: job}
	switch action {
	case "status":
		if s.cfg.JobStatus == nil {
			writeJSON(w, http.StatusNotFound, errorResponse{Error: "job status endpoint is not enabled", Code: "not_found"})
			return
		}
		state, err := s.cfg.JobStatus(r.Context(), ref)
		if err != nil {
			status, code := statusForError(err)
			writeJSON(w, status, errorResponse{Error: err.Error(), Code: code})
			return
		}
		writeJSON(w, http.StatusOK, jobReadResponse{
			Node: s.cfg.Node, GeneratedAt: time.Now().UTC(), Account: account, Action: "status", Job: &state,
		})
	case "history":
		if s.cfg.JobHistory == nil {
			writeJSON(w, http.StatusNotFound, errorResponse{Error: "job history endpoint is not enabled", Code: "not_found"})
			return
		}
		limit := parseJobHistoryLimit(r)
		records, err := s.cfg.JobHistory(r.Context(), ref, limit)
		if err != nil {
			status, code := statusForError(err)
			writeJSON(w, status, errorResponse{Error: err.Error(), Code: code})
			return
		}
		if records == nil {
			records = []JobRecord{}
		}
		writeJSON(w, http.StatusOK, jobReadResponse{
			Node: s.cfg.Node, GeneratedAt: time.Now().UTC(), Account: account, Action: "history",
			History: records, Limit: limit, Retention: &JobRetentionSummary{MaxReturned: MaxJobHistoryLimit},
		})
	default:
		writeJSON(w, http.StatusNotFound, errorResponse{
			Error: "unknown job read action (list|status|history)", Code: "not_found",
		})
	}
}

func parseJobAccountPath(body string) (identity.AccountRef, error) {
	body = strings.Trim(body, "/")
	parts := strings.Split(body, "/")
	if len(parts) >= 3 {
		if account, err := identity.ParseKey(strings.Join(parts[:3], "/")); err == nil {
			if len(parts) == 3 {
				return account, nil
			}
		}
	}
	if len(parts) == 1 {
		return identity.ParseKey(parts[0])
	}
	return identity.AccountRef{}, errors.New("job list path must be <tenant>/<platform>/<account>/list")
}

func parseJobHistoryLimit(r *http.Request) int {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return DefaultJobHistoryLimit
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return DefaultJobHistoryLimit
	}
	if n > MaxJobHistoryLimit {
		return MaxJobHistoryLimit
	}
	return n
}

// jobMetricsCollector 暴露 scheduler/job 指标（#431）。
type jobMetricsCollector struct {
	node  string
	stats func() []JobMetric

	scheduled        *prometheus.Desc
	runs             *prometheus.Desc
	failures         *prometheus.Desc
	retries          *prometheus.Desc
	missed           *prometheus.Desc
	leaderSkips      *prometheus.Desc
	retentionCleanup *prometheus.Desc
	corrupt          *prometheus.Desc
	staleCommits     *prometheus.Desc
}

func newJobMetricsCollector(node string, stats func() []JobMetric) *jobMetricsCollector {
	labels := []string{"node", "tenant", "platform", "account", "source"}
	return &jobMetricsCollector{
		node:  node,
		stats: stats,
		scheduled: prometheus.NewDesc(
			"remilia_v2_scheduler_jobs_scheduled_total",
			"Scheduled job registrations per account and source (scheduler/job)",
			labels, nil,
		),
		runs: prometheus.NewDesc(
			"remilia_v2_scheduler_jobs_runs_total",
			"Job executions per account and source",
			labels, nil,
		),
		failures: prometheus.NewDesc(
			"remilia_v2_scheduler_jobs_failures_total",
			"Failed job executions per account and source",
			labels, nil,
		),
		retries: prometheus.NewDesc(
			"remilia_v2_scheduler_jobs_retries_total",
			"Job retry attempts per account and source",
			labels, nil,
		),
		missed: prometheus.NewDesc(
			"remilia_v2_scheduler_jobs_missed_total",
			"Missed scheduled occurrences handled by skip/run-once/backfill policy",
			labels, nil,
		),
		leaderSkips: prometheus.NewDesc(
			"remilia_v2_scheduler_jobs_leader_skips_total",
			"Scheduled triggers skipped because this node is not the lease owner/leader",
			labels, nil,
		),
		retentionCleanup: prometheus.NewDesc(
			"remilia_v2_scheduler_jobs_retention_cleanup_total",
			"Persisted job/history/claim records removed by retention cleanup",
			labels, nil,
		),
		corrupt: prometheus.NewDesc(
			"remilia_v2_scheduler_jobs_corrupt_records_total",
			"Corrupt persisted scheduler/job records isolated without panic",
			labels, nil,
		),
		staleCommits: prometheus.NewDesc(
			"remilia_v2_scheduler_jobs_stale_commit_rejections_total",
			"Stale owner/epoch job result commits rejected by fencing",
			labels, nil,
		),
	}
}

func (c *jobMetricsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.scheduled
	ch <- c.runs
	ch <- c.failures
	ch <- c.retries
	ch <- c.missed
	ch <- c.leaderSkips
	ch <- c.retentionCleanup
	ch <- c.corrupt
	ch <- c.staleCommits
}

func (c *jobMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	for _, m := range c.stats() {
		labels := []string{c.node, m.Account.Tenant, m.Account.Platform, m.Account.Account, m.Source}
		s := m.Stats
		ch <- prometheus.MustNewConstMetric(c.scheduled, prometheus.CounterValue, float64(s.Scheduled), labels...)
		ch <- prometheus.MustNewConstMetric(c.runs, prometheus.CounterValue, float64(s.Runs), labels...)
		ch <- prometheus.MustNewConstMetric(c.failures, prometheus.CounterValue, float64(s.Failures), labels...)
		ch <- prometheus.MustNewConstMetric(c.retries, prometheus.CounterValue, float64(s.Retries), labels...)
		ch <- prometheus.MustNewConstMetric(c.missed, prometheus.CounterValue, float64(s.Missed), labels...)
		ch <- prometheus.MustNewConstMetric(c.leaderSkips, prometheus.CounterValue, float64(s.LeaderSkips), labels...)
		ch <- prometheus.MustNewConstMetric(c.retentionCleanup, prometheus.CounterValue, float64(s.RetentionCleanup), labels...)
		ch <- prometheus.MustNewConstMetric(c.corrupt, prometheus.CounterValue, float64(s.Corrupt), labels...)
		ch <- prometheus.MustNewConstMetric(c.staleCommits, prometheus.CounterValue, float64(s.StaleCommits), labels...)
	}
}
