package app

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/jobs"
	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/job"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestParseConfigSchedulerValidationAndPaths(t *testing.T) {
	base := `
version: 1
accounts:
  - platform: terminal
    account: local
    state_dir: data/state
`
	withScheduler := func(section string) []byte {
		return []byte(base + "scheduler:\n" + section)
	}
	t.Run("valid defaults and explicit", func(t *testing.T) {
		cfg, err := ParseConfig(withScheduler(`  timezone: Asia/Shanghai
  jitter: 5s
  missed_policy: run-once
  max_backfill: 3
  history_limit: 7
  history_retention: 24h
  max_jobs: 12
  claim_retention: 1h
  jobs:
    - name: heartbeat
      schedule: "@daily"
      jitter: 2s
      singleton: true
      missed_policy: backfill
      max_backfill: 4
`))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		settings, err := cfg.Scheduler.Settings()
		if err != nil {
			t.Fatalf("Settings: %v", err)
		}
		if settings.CronDefaults.Timezone != "Asia/Shanghai" || settings.CronDefaults.Jitter != 5*time.Second ||
			settings.MissedPolicy != scheduler.MissedRunOnce || settings.MaxBackfill != 3 ||
			settings.HistoryLimit != 7 || settings.HistoryRetention != 24*time.Hour ||
			settings.MaxJobs != 12 || settings.ClaimRetention != time.Hour {
			t.Fatalf("settings = %+v", settings)
		}
		if len(settings.Jobs) != 1 {
			t.Fatalf("jobs = %+v", settings.Jobs)
		}
		j := settings.Jobs[0]
		if j.Name != "heartbeat" || j.Schedule != "@daily" || j.Timezone != "Asia/Shanghai" ||
			j.Jitter != 2*time.Second || !j.Singleton || j.MissedPolicy != scheduler.MissedBackfill || j.MaxBackfill != 4 {
			t.Fatalf("declarative job = %+v", j)
		}
	})

	cases := []struct {
		name    string
		section string
		want    string
	}{
		{"invalid timezone", "  timezone: Mars/Olympus\n", "scheduler.timezone"},
		{"invalid jitter", "  jitter: -1s\n", "scheduler.jitter"},
		{"invalid missed policy", "  missed_policy: replay-all\n", "scheduler.missed_policy"},
		{"negative max backfill", "  max_backfill: -1\n", "scheduler.max_backfill"},
		{"invalid bad duration", "  history_retention: nope\n", "scheduler.history_retention"},
		{"missing job name", "  jobs:\n    - schedule: '@daily'\n", "scheduler.jobs[0].name"},
		{"missing schedule", "  jobs:\n    - name: hb\n", "scheduler.jobs[0].schedule"},
		{"invalid schedule expression", "  jobs:\n    - name: hb\n      schedule: '* * *'\n", "scheduler.jobs[0].schedule"},
		{"never fires schedule", "  jobs:\n    - name: hb\n      schedule: '0 0 31 2 *'\n", "scheduler.jobs[0].schedule"},
		{"invalid job timezone", "  jobs:\n    - name: hb\n      schedule: '@daily'\n      timezone: Nope/Zone\n", "scheduler.jobs[0].timezone"},
		{"invalid job jitter", "  jobs:\n    - name: hb\n      schedule: '@daily'\n      jitter: nope\n", "scheduler.jobs[0].jitter"},
		{"oversized job jitter", "  jobs:\n    - name: hb\n      schedule: '@daily'\n      jitter: 48h\n", "scheduler.jobs[0].jitter"},
		{"invalid job missed policy", "  jobs:\n    - name: hb\n      schedule: '@daily'\n      missed_policy: unlimited\n", "scheduler.jobs[0].missed_policy"},
		{"duplicate job name", "  jobs:\n    - {name: hb, schedule: '@daily'}\n    - {name: hb, schedule: '@hourly'}\n", "scheduler.jobs[1].name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig(withScheduler(tc.section))
			if err == nil {
				t.Fatalf("ParseConfig should fail")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want path %q", err, tc.want)
			}
		})
	}
}

func TestBuildRuntimeWiresDurableSchedulerAndDeclarativeJobs(t *testing.T) {
	dir := t.TempDir()
	cfg, ac := baseConfig(dir)
	cfg.Scheduler = SchedulerConfig{
		Timezone:         "Asia/Shanghai",
		Jitter:           "2s",
		MissedPolicy:     "run-once",
		MaxBackfill:      2,
		HistoryLimit:     5,
		HistoryRetention: "24h",
		MaxJobs:          10,
		ClaimRetention:   "1h",
		Jobs: []SchedulerJobConfig{
			{Name: "heartbeat", Schedule: "@daily", Singleton: true, MissedPolicy: "run-once"},
		},
	}
	st := state.NewMemory()
	admin := NewAdmin()
	registry := testRegistry(t)
	if err := registry.Register(jobs.New); err != nil {
		t.Fatalf("Register jobs: %v", err)
	}
	// 额外插件通过 pctx.Scheduler 注册 cron，验证默认时区/jitter/持久化接线。
	if err := registry.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "schedplug", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				if pctx.Scheduler == nil || pctx.State == nil {
					return nil, context.Canceled
				}
				return nil, pctx.Scheduler.AddCron("schedplug/daily", "0 9 * * *", func(context.Context) error { return nil })
			},
		}
	}); err != nil {
		t.Fatalf("Register schedplug: %v", err)
	}
	ctx := context.Background()
	rt, err := BuildRuntimeWithOptions(ctx, cfg, ac, Deps{
		Registry: registry,
		Logger:   slog.Default(),
		Admin:    admin,
	}, RuntimeOptions{State: st})
	if err != nil {
		t.Fatalf("BuildRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })

	handle, ok := admin.Handle(ac.AccountRef())
	if !ok || handle == nil || handle.Scheduler == nil {
		t.Fatalf("admin handle missing: %+v ok=%v", handle, ok)
	}
	status, ok := handle.Scheduler.Status("schedplug/daily")
	if !ok || status.Timezone != "Asia/Shanghai" || status.Jitter != 2*time.Second || status.MissedPolicy != scheduler.MissedRunOnce {
		t.Fatalf("scheduler job status = %+v ok=%v", status, ok)
	}

	inst, ok := handle.Host.Get("jobs")
	if !ok {
		t.Fatal("jobs plugin instance missing")
	}
	provider, ok := inst.(interface{ Manager() *job.Manager })
	if !ok || provider.Manager() == nil {
		t.Fatal("jobs manager missing")
	}
	hb, ok := provider.Manager().Status("heartbeat")
	if !ok || hb.Schedule != "@daily" || hb.Timezone != "Asia/Shanghai" || hb.Jitter != 2*time.Second ||
		!hb.Singleton || hb.MissedPolicy != job.MissedRunOnce {
		t.Fatalf("declarative heartbeat status = %+v ok=%v", hb, ok)
	}

	// 账号作用域 state namespace 中同时存在 scheduler 与 jobs 持久化记录。
	scopedPrefix := ac.AccountRef().Key() + "/"
	schedItems, err := st.List(ctx, scopedPrefix+"scheduler", "job/", 0)
	if err != nil || len(schedItems) == 0 {
		t.Fatalf("scheduler persisted records = %d err=%v", len(schedItems), err)
	}
	jobItems, err := st.List(ctx, scopedPrefix+"jobs", "job/", 0)
	if err != nil || len(jobItems) != 1 {
		t.Fatalf("job persisted records = %d err=%v, want 1 (heartbeat)", len(jobItems), err)
	}

	// 管理读表面也能看到两个来源的任务与保留上界。
	listed, err := handle.Jobs(ctx, ac.AccountRef())
	if err != nil {
		t.Fatalf("handle.Jobs: %v", err)
	}
	names := make(map[string]bool)
	for _, st := range listed {
		names[st.Name] = true
	}
	if !names["heartbeat"] || !names["schedplug/daily"] {
		t.Fatalf("handle.Jobs = %+v", listed)
	}
	if _, err := handle.JobStatus(ctx, control.JobRef{Account: ac.AccountRef(), Job: "missing"}); err == nil {
		t.Fatal("missing job status should fail")
	}
	if history, err := handle.JobHistory(ctx, control.JobRef{Account: ac.AccountRef(), Job: "heartbeat"}, 10); err != nil || len(history) != 0 {
		t.Fatalf("heartbeat history = %+v err=%v", history, err)
	}
}
