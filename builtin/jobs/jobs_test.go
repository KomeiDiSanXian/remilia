package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/job"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

type captureEmitter struct {
	mu    sync.Mutex
	texts []string
}

func (c *captureEmitter) Emit(_ context.Context, e effect.Effect) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, seg := range e.Message.Segments {
		if seg.Type == event.SegmentText {
			b.WriteString(seg.Text)
		}
	}
	c.texts = append(c.texts, b.String())
	return nil
}

func (c *captureEmitter) reset() {
	c.mu.Lock()
	c.texts = nil
	c.mu.Unlock()
}

func (c *captureEmitter) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.texts, "\n")
}

type allowAdmin struct{}

func (allowAdmin) Authorize(context.Context, event.Event, ...string) bool { return true }

type testEnv struct {
	eng   *engine.Engine
	host  *plugin.Host
	sched *scheduler.Scheduler
	em    *captureEmitter
	seq   atomic.Int64
	ctx   context.Context
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	eng.SetAuthorizer(allowAdmin{})
	em := &captureEmitter{}
	sched := scheduler.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:     plugin.ScopeAccount,
		Account:   &account,
		Registry:  reg,
		Emitter:   em,
		Engine:    eng,
		Scheduler: sched,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := host.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	return &testEnv{eng: eng, host: host, sched: sched, em: em, ctx: context.Background()}
}

func (e *testEnv) plugin(t *testing.T) *Plugin {
	t.Helper()
	inst, ok := e.host.Get("jobs")
	if !ok {
		t.Fatal("jobs plugin instance missing")
	}
	p, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("jobs instance type = %T", inst)
	}
	return p
}

func (e *testEnv) command(t *testing.T, text string) string {
	t.Helper()
	e.em.reset()
	seq := e.seq.Add(1)
	ev := event.Event{
		ID:       fmt.Sprintf("e%d", seq),
		DedupKey: fmt.Sprintf("d%d", seq),
		Kind:     event.KindGroupMessage,
		Seq:      uint64(seq),
		Tenant:   "t",
		Platform: "p",
		Account:  "a",
		Chat:     event.Chat{ID: "chat", IsGroup: true},
		Sender:   event.User{ID: "admin"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
	if err := e.eng.Process(engine.WithEmitter(e.ctx, e.em), ev); err != nil {
		t.Fatalf("Process(%q): %v", text, err)
	}
	return e.em.text()
}

func TestJobCommandsInspectRunAndCancel(t *testing.T) {
	env := newTestEnv(t)
	if err := env.sched.Every("stats/flush", time.Hour, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("scheduler Every: %v", err)
	}
	p := env.plugin(t)
	if p.Manager() == nil {
		t.Fatal("manager missing")
	}
	var runs atomic.Int32
	if err := p.Manager().Register(job.Spec{ID: "good"}, func(context.Context) error {
		runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if got := env.command(t, "/job list"); !strings.Contains(got, "good") || !strings.Contains(got, "stats/flush") {
		t.Fatalf("list = %q", got)
	}
	if got := env.command(t, "/job run good"); !strings.Contains(got, "已执行 good") {
		t.Fatalf("run = %q", got)
	}
	if runs.Load() != 1 {
		t.Fatalf("runs = %d", runs.Load())
	}
	if got := env.command(t, "/job status good"); !strings.Contains(got, "good") || !strings.Contains(got, "成功") || !strings.Contains(got, "执行：1 次") {
		t.Fatalf("status = %q", got)
	}
	if got := env.command(t, "/job history good"); !strings.Contains(got, "执行历史") || !strings.Contains(got, "成功") {
		t.Fatalf("history = %q", got)
	}
	if got := env.command(t, "/job run stats/flush"); !strings.Contains(got, "已执行 stats/flush") {
		t.Fatalf("scheduler run = %q", got)
	}
	if got := env.command(t, "/job status stats/flush"); !strings.Contains(got, "周期") || !strings.Contains(got, "执行：1 次") {
		t.Fatalf("scheduler status = %q", got)
	}
	if got := env.command(t, "/job history stats/flush"); !strings.Contains(got, "执行历史") || !strings.Contains(got, "成功") {
		t.Fatalf("scheduler history = %q", got)
	}
	if got := env.command(t, "/job cancel stats/flush"); !strings.Contains(got, "已取消 stats/flush") {
		t.Fatalf("scheduler cancel = %q", got)
	}
	if got := env.command(t, "/job status stats/flush"); !strings.Contains(got, "已取消") {
		t.Fatalf("scheduler status after cancel = %q", got)
	}
	if got := env.command(t, "/job history stats/flush"); !strings.Contains(got, "执行历史") {
		t.Fatalf("scheduler history after cancel = %q", got)
	}
	if got := env.command(t, "/job run stats/flush"); !strings.Contains(got, "已取消") {
		t.Fatalf("scheduler run after cancel = %q", got)
	}
	if got := env.command(t, "/job cancel stats/flush"); !strings.Contains(got, "已取消") {
		t.Fatalf("scheduler second cancel = %q", got)
	}
	if got := env.command(t, "/job list"); strings.Contains(got, "stats/flush") {
		t.Fatalf("canceled scheduler job still listed: %q", got)
	}
	if got := env.command(t, "/job cancel good"); !strings.Contains(got, "已取消 good") {
		t.Fatalf("cancel = %q", got)
	}
	if got := env.command(t, "/job run good"); !strings.Contains(got, "已取消") {
		t.Fatalf("run canceled = %q", got)
	}
	if got := env.command(t, "/job list"); strings.Contains(got, "good") || strings.Contains(got, "stats/flush") {
		t.Fatalf("canceled jobs still listed: %q", got)
	}
	if got := env.command(t, "/job status missing"); !strings.Contains(got, "任务不存在") {
		t.Fatalf("missing status = %q", got)
	}
	if got := env.command(t, "/job history missing"); !strings.Contains(got, "任务不存在") {
		t.Fatalf("missing history = %q", got)
	}
	if got := env.command(t, "/job"); !strings.Contains(got, "用法") {
		t.Fatalf("usage = %q", got)
	}
	if got := env.command(t, "/job unknown"); !strings.Contains(got, "未知子命令") {
		t.Fatalf("unknown = %q", got)
	}
	if got := env.command(t, "/job run"); !strings.Contains(got, "用法") {
		t.Fatalf("run usage = %q", got)
	}
	if got := env.command(t, "/job status"); !strings.Contains(got, "用法") {
		t.Fatalf("status usage = %q", got)
	}
	if got := env.command(t, "/job cancel"); !strings.Contains(got, "用法") {
		t.Fatalf("cancel usage = %q", got)
	}
	if got := env.command(t, "/job history"); !strings.Contains(got, "用法") {
		t.Fatalf("history usage = %q", got)
	}
}

func TestJobRunOverlapIsReported(t *testing.T) {
	env := newTestEnv(t)
	p := env.plugin(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	if err := p.Manager().Register(job.Spec{ID: "slow"}, func(context.Context) error {
		started <- struct{}{}
		<-release
		return nil
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- p.Manager().Run(env.ctx, "slow") }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("job did not start")
	}
	if got := env.command(t, "/job run slow"); !strings.Contains(got, "正在运行，本次已跳过") {
		t.Fatalf("overlap = %q", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first Run: %v", err)
	}
	st, _ := p.Manager().Status("slow")
	if st.Skips != 1 {
		t.Fatalf("skips = %d", st.Skips)
	}
}

func TestJobCancelRemovesCronSchedule(t *testing.T) {
	env := newTestEnv(t)
	p := env.plugin(t)
	if err := p.Manager().Register(job.Spec{ID: "scheduled", Schedule: "* * * * *"}, func(context.Context) error {
		return nil
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	found := false
	for _, name := range env.sched.Jobs() {
		if name == "jobs/scheduled" {
			found = true
		}
	}
	if !found {
		t.Fatalf("scheduler jobs = %v", env.sched.Jobs())
	}
	if got := env.command(t, "/job cancel scheduled"); !strings.Contains(got, "已取消 scheduled") {
		t.Fatalf("cancel = %q", got)
	}
	for _, name := range env.sched.Jobs() {
		if name == "jobs/scheduled" {
			t.Fatalf("schedule still present: %v", env.sched.Jobs())
		}
	}
	if got := env.command(t, "/job status scheduled"); !strings.Contains(got, "已取消") {
		t.Fatalf("status = %q", got)
	}
}

func TestJobPluginTeardownStopsManager(t *testing.T) {
	env := newTestEnv(t)
	p := env.plugin(t)
	if err := p.Manager().Register(job.Spec{ID: "manual"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := env.host.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	err := p.Manager().Run(context.Background(), "manual")
	if !errors.Is(err, job.ErrStopped) {
		t.Fatalf("Run after teardown = %v", err)
	}
}
