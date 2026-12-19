package jobs

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

func TestJobsHostReloadSchedulerJobsAtomicReplacementAndRollback(t *testing.T) {
	env := newTestEnv(t)
	p := env.plugin(t)
	ctx := context.Background()

	first := scheduler.ServiceConfig{Jobs: []scheduler.DeclarativeJob{
		{Name: "hb", Schedule: "@hourly"},
		{Name: "old", Schedule: "@daily"},
	}}
	if err := env.host.ReloadSchedulerJobs(ctx, first); err != nil {
		t.Fatalf("ReloadSchedulerJobs first: %v", err)
	}
	if got := p.DeclarativeJobIDs(); !slices.Equal(got, []string{"hb", "old"}) {
		t.Fatalf("declarative ids = %v", got)
	}
	for _, id := range []string{"hb", "old"} {
		if _, ok := p.Manager().Status(id); !ok {
			t.Fatalf("job %s missing after first reload", id)
		}
		if !slices.Contains(env.sched.Jobs(), "jobs/"+id) {
			t.Fatalf("scheduler missing jobs/%s: %v", id, env.sched.Jobs())
		}
	}

	second := scheduler.ServiceConfig{Jobs: []scheduler.DeclarativeJob{
		{Name: "hb", Schedule: "@daily"},
		{Name: "fresh", Schedule: "@hourly"},
	}}
	if err := env.host.ReloadSchedulerJobs(ctx, second); err != nil {
		t.Fatalf("ReloadSchedulerJobs second: %v", err)
	}
	if got := p.DeclarativeJobIDs(); !slices.Equal(got, []string{"fresh", "hb"}) {
		t.Fatalf("declarative ids after replace = %v", got)
	}
	if st, ok := p.Manager().Status("hb"); !ok || st.Schedule != "@daily" {
		t.Fatalf("hb after replace = %+v ok=%v", st, ok)
	}
	if _, ok := p.Manager().Status("old"); ok {
		t.Fatal("removed scheduler job old still present")
	}
	if slices.Contains(env.sched.Jobs(), "jobs/old") {
		t.Fatalf("scheduler still has jobs/old: %v", env.sched.Jobs())
	}
	if !slices.Contains(env.sched.Jobs(), "jobs/hb") || !slices.Contains(env.sched.Jobs(), "jobs/fresh") {
		t.Fatalf("scheduler jobs after replace = %v", env.sched.Jobs())
	}

	// 非法定义原子拒绝：旧作业与调度保持不变。
	invalid := scheduler.ServiceConfig{Jobs: []scheduler.DeclarativeJob{
		{Name: "bad", Schedule: "* * *"},
	}}
	err := env.host.ReloadSchedulerJobs(ctx, invalid)
	if err == nil || !strings.Contains(err.Error(), "jobs: reload scheduler jobs") {
		t.Fatalf("invalid ReloadSchedulerJobs err = %v", err)
	}
	if got := p.DeclarativeJobIDs(); !slices.Equal(got, []string{"fresh", "hb"}) {
		t.Fatalf("declarative ids changed after rejected reload = %v", got)
	}
	if st, ok := p.Manager().Status("hb"); !ok || st.Schedule != "@daily" {
		t.Fatalf("hb lost after rejected reload = %+v ok=%v", st, ok)
	}
	if _, ok := p.Manager().Status("fresh"); !ok {
		t.Fatal("fresh lost after rejected reload")
	}

	// 已取消上下文直接拒绝，不进行替换。
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := env.host.ReloadSchedulerJobs(canceled, scheduler.ServiceConfig{}); err == nil {
		t.Fatal("canceled context should fail")
	}
	if _, ok := p.Manager().Status("hb"); !ok {
		t.Fatal("canceled reload removed hb")
	}
}
