// Package jobs 暴露账号级 scheduler 与后台作业管理器的检查/运维命令。
package jobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/job"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

const jobHistoryLimit = 10

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	var manager *job.Manager
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "jobs",
			Version:         "2.1.0",
			Description:     "查看/手动触发/取消账号级定时任务与后台作业",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"jobs"},
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			if pctx.Engine == nil {
				return nil, fmt.Errorf("jobs: engine is required")
			}
			sched := pctx.Scheduler
			serviceCfg, _ := plugin.OptionalService[scheduler.ServiceConfig](pctx, plugin.ServiceScheduler)
			opts := make([]job.Option, 0, 12)
			if sched != nil {
				opts = append(opts, job.WithScheduler(sched))
			}
			if pctx.State != nil {
				opts = append(opts, job.WithState(pctx.State))
			}
			if serviceCfg.MissedPolicy != "" {
				opts = append(opts, job.WithMissedPolicy(serviceCfg.MissedPolicy))
			}
			if serviceCfg.MaxBackfill > 0 {
				opts = append(opts, job.WithMaxBackfill(serviceCfg.MaxBackfill))
			}
			if serviceCfg.HistoryLimit > 0 {
				opts = append(opts, job.WithHistoryLimit(serviceCfg.HistoryLimit))
			}
			if serviceCfg.HistoryRetention > 0 {
				opts = append(opts, job.WithHistoryRetention(serviceCfg.HistoryRetention))
			}
			if serviceCfg.MaxJobs > 0 {
				opts = append(opts, job.WithMaxRetainedJobs(serviceCfg.MaxJobs))
			}
			opts = append(opts, job.WithCronDefaults(serviceCfg.CronDefaults))
			if pctx.Logger != nil {
				logger := pctx.Logger
				opts = append(opts, job.WithOnPersistError(func(err error) {
					logger.Warn("jobs: persist", "error", err)
				}))
			}
			manager = job.NewManager(opts...)
			declarativeIDs := make([]string, 0, len(serviceCfg.Jobs))
			for _, spec := range declarativeSpecs(serviceCfg.Jobs) {
				if err := manager.Register(spec, noopJob); err != nil {
					return nil, fmt.Errorf("jobs: scheduler job %s: %w", spec.ID, err)
				}
				declarativeIDs = append(declarativeIDs, spec.ID)
			}
			p := &Plugin{manager: manager, declarativeIDs: declarativeIDs}
			def := command.Definition{
				Name:        "job",
				Usage:       "/job <list|status <id>|run <id>|cancel <id>|history <id>>",
				Summary:     "查看或运维定时任务与后台作业",
				Category:    "管理",
				Permissions: []string{"admin"},
				Subcommands: []command.Subcommand{
					{Name: "list", Summary: "列出已注册任务"},
					{Name: "status", Usage: "/job status <id>", Summary: "查看任务状态"},
					{Name: "run", Usage: "/job run <id>", Summary: "立即执行任务"},
					{Name: "cancel", Usage: "/job cancel <id>", Summary: "取消任务（停止后续调度）"},
					{Name: "history", Usage: "/job history <id>", Summary: "查看最近执行历史"},
				},
			}
			handler := func(c *engine.Context) error {
				return p.handle(c, sched)
			}
			for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
				pctx.Engine.OnDefinition(kind, def).
					ID("jobs/" + string(kind)).
					OnDenied(func(c *engine.Context) error {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
					}).
					Handle(handler)
			}
			return p, nil
		},
		Activate: func(*plugin.Context) error {
			if manager == nil {
				return nil
			}
			return manager.Start()
		},
		Teardown: func(pctx *plugin.Context) error {
			if manager == nil {
				return nil
			}
			base := context.Background()
			if pctx != nil && pctx.Ctx != nil {
				base = pctx.Ctx
			}
			ctx, cancel := context.WithTimeout(base, 5*time.Second)
			defer cancel()
			return manager.Stop(ctx)
		},
	}
}

// Plugin 持有本账号的后台作业管理器（无包级可变状态）。
type Plugin struct {
	manager *job.Manager

	reloadMu       sync.Mutex
	declarativeIDs []string
}

func noopJob(context.Context) error { return nil }

func declarativeSpecs(jobs []scheduler.DeclarativeJob) []job.Spec {
	specs := make([]job.Spec, 0, len(jobs))
	for _, def := range jobs {
		specs = append(specs, job.Spec{
			ID:           def.Name,
			Schedule:     def.Schedule,
			Timezone:     def.Timezone,
			Jitter:       def.Jitter,
			Singleton:    def.Singleton,
			MissedPolicy: def.MissedPolicy,
			MaxBackfill:  def.MaxBackfill,
		})
	}
	return specs
}

// ReloadSchedulerConfig 用于配置声明式 scheduler.jobs 热替换（#554）。
//
// 只替换此前由 scheduler.jobs 注册的作业，非声明式后台作业不受影响；失败时
// job.Manager 保持旧作业集合与调度状态。重复应用相同定义是幂等 no-op。
func (p *Plugin) ReloadSchedulerConfig(cfg scheduler.ServiceConfig) error {
	if p == nil || p.manager == nil {
		return nil
	}
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()
	specs := declarativeSpecs(cfg.Jobs)
	if err := p.manager.ReplaceDeclarative(p.declarativeIDs, specs, noopJob); err != nil {
		return fmt.Errorf("jobs: reload scheduler jobs: %w", err)
	}
	ids := make([]string, 0, len(specs))
	for _, spec := range specs {
		ids = append(ids, spec.ID)
	}
	p.declarativeIDs = ids
	return nil
}

// DeclarativeJobIDs 返回当前已应用的声明式调度作业 ID（排序副本）。
func (p *Plugin) DeclarativeJobIDs() []string {
	if p == nil {
		return nil
	}
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()
	out := append([]string(nil), p.declarativeIDs...)
	slices.Sort(out)
	return out
}

// Manager 返回账号级后台作业管理器，供其他插件注册带重试/链/超时的作业。
//
// 其他插件应声明 Deps: []string{"jobs"} 并通过 Services["jobs"] 获取 *jobs.Plugin，
// 再调用 Manager().Register。管理器在 jobs 插件 Activate 时启动。
func (p *Plugin) Manager() *job.Manager {
	if p == nil {
		return nil
	}
	return p.manager
}

func (p *Plugin) handle(c *engine.Context, sched *scheduler.Scheduler) error {
	args := c.Args()
	if len(args) == 0 {
		return reply(c, "用法：/job <list|status <id>|run <id>|cancel <id>|history <id>>")
	}
	switch args[0] {
	case "list":
		return p.list(c, sched)
	case "status":
		if len(args) < 2 {
			return reply(c, "用法：/job status <id>")
		}
		if text, ok := p.statusText(args[1], sched); ok {
			return reply(c, text)
		}
		return reply(c, "任务不存在："+args[1])
	case "run":
		if len(args) < 2 {
			return reply(c, "用法：/job run <id>")
		}
		return p.run(c, sched, args[1])
	case "cancel":
		if len(args) < 2 {
			return reply(c, "用法：/job cancel <id>")
		}
		return p.cancel(c, sched, args[1])
	case "history":
		if len(args) < 2 {
			return reply(c, "用法：/job history <id>")
		}
		if text, ok := p.historyText(args[1], sched); ok {
			return reply(c, text)
		}
		return reply(c, "任务不存在："+args[1])
	default:
		return reply(c, "未知子命令："+args[0])
	}
}

func (p *Plugin) list(c *engine.Context, sched *scheduler.Scheduler) error {
	names := make([]string, 0)
	seen := make(map[string]bool)
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		names = append(names, name)
	}
	if p.manager != nil {
		for _, st := range p.manager.List() {
			if st.State == job.StateCanceled {
				continue
			}
			add(st.ID)
		}
	}
	if sched != nil {
		for _, st := range sched.Statuses() {
			add(st.Name)
		}
	}
	if len(names) == 0 {
		return reply(c, "暂无定时任务。")
	}
	return reply(c, "定时任务："+strings.Join(names, ", "))
}

func (p *Plugin) run(c *engine.Context, sched *scheduler.Scheduler, id string) error {
	if p.manager != nil {
		if _, ok := p.manager.Status(id); ok {
			return replyRunResult(c, id, p.manager.Run(c.Context(), id))
		}
	}
	if sched != nil {
		if st, ok := sched.Status(id); ok {
			if st.Canceled {
				return reply(c, "任务 "+id+" 已取消。")
			}
			if st.Removed {
				return reply(c, "任务 "+id+" 已结束。")
			}
			return replyRunResult(c, id, sched.RunNow(c.Context(), id))
		}
	}
	return reply(c, "任务不存在："+id)
}

func (p *Plugin) cancel(c *engine.Context, sched *scheduler.Scheduler, id string) error {
	if p.manager != nil {
		if _, ok := p.manager.Status(id); ok {
			if p.manager.Cancel(id) {
				return reply(c, "已取消 "+id+"。")
			}
			return reply(c, "任务 "+id+" 已取消或不存在。")
		}
	}
	if sched != nil {
		if st, ok := sched.Status(id); ok {
			if st.Canceled {
				return reply(c, "任务 "+id+" 已取消。")
			}
			if st.Removed {
				return reply(c, "任务 "+id+" 已结束。")
			}
			sched.Remove(id)
			return reply(c, "已取消 "+id+"。")
		}
	}
	return reply(c, "任务不存在："+id)
}

func (p *Plugin) statusText(id string, sched *scheduler.Scheduler) (string, bool) {
	if p.manager != nil {
		if st, ok := p.manager.Status(id); ok {
			return formatJobStatus(st), true
		}
	}
	if sched != nil {
		if st, ok := sched.Status(id); ok {
			return formatSchedulerStatus(st), true
		}
	}
	return "", false
}

func (p *Plugin) historyText(id string, sched *scheduler.Scheduler) (string, bool) {
	if p.manager != nil {
		if records, ok := p.manager.History(id, jobHistoryLimit); ok {
			return formatJobHistory(records), true
		}
	}
	if sched != nil {
		if records, ok := sched.History(id, jobHistoryLimit); ok {
			return formatSchedulerHistory(records), true
		}
	}
	return "", false
}

func replyRunResult(c *engine.Context, id string, err error) error {
	switch {
	case err == nil:
		return reply(c, "已执行 "+id+"。")
	case errors.Is(err, job.ErrOverlap), errors.Is(err, scheduler.ErrJobRunning):
		return reply(c, "任务 "+id+" 正在运行，本次已跳过。")
	case errors.Is(err, job.ErrCanceled):
		return reply(c, "任务 "+id+" 已取消。")
	default:
		return reply(c, "执行 "+id+" 失败："+err.Error())
	}
}

func formatJobStatus(st job.Status) string {
	var b strings.Builder
	fmt.Fprintf(&b, "任务 %s（后台作业）\n状态：%s", st.ID, jobStateText(st.State))
	if st.Schedule != "" {
		fmt.Fprintf(&b, "\n调度：%s", st.Schedule)
	}
	if len(st.Chain) > 0 {
		fmt.Fprintf(&b, "\n后续链：%s", strings.Join(st.Chain, " -> "))
	}
	fmt.Fprintf(&b, "\n执行：%d 次，失败 %d 次，跳过 %d 次", st.Runs, st.Failures, st.Skips)
	if st.Running {
		b.WriteString("\n运行中：是")
	}
	if st.HasRun {
		fmt.Fprintf(&b, "\n上次：%s，耗时 %s，结果 %s",
			formatTime(st.LastStart), formatDuration(st.LastDuration), resultText(st.LastSuccess))
		if st.LastError != "" {
			fmt.Fprintf(&b, "\n上次错误：%s", st.LastError)
		}
	}
	if !st.Next.IsZero() {
		fmt.Fprintf(&b, "\n下次：%s", formatTime(st.Next))
	}
	return b.String()
}

func formatSchedulerStatus(st scheduler.JobStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "任务 %s（%s）\n状态：%s", st.Name, schedulerKindText(st.Kind), schedulerStateText(st))
	switch {
	case st.Schedule != "":
		fmt.Fprintf(&b, "\n调度：%s", st.Schedule)
	case st.Interval > 0:
		fmt.Fprintf(&b, "\n间隔：%s", st.Interval)
	}
	fmt.Fprintf(&b, "\n执行：%d 次，失败 %d 次，跳过 %d 次", st.Runs, st.Failures, st.Skips)
	if st.HasRun {
		fmt.Fprintf(&b, "\n上次：%s，耗时 %s，结果 %s",
			formatTime(st.LastStart), formatDuration(st.LastDuration), resultText(st.LastSuccess))
		if st.LastError != "" {
			fmt.Fprintf(&b, "\n上次错误：%s", st.LastError)
		}
	}
	if !st.Next.IsZero() {
		fmt.Fprintf(&b, "\n下次：%s", formatTime(st.Next))
	}
	return b.String()
}

func formatJobHistory(records []job.Record) string {
	if len(records) == 0 {
		return "暂无执行历史。"
	}
	lines := make([]string, 0, len(records))
	for _, r := range slices.Backward(records) {

		if r.Skipped {
			lines = append(lines, fmt.Sprintf("%s 跳过：%s", formatTime(r.Start), r.Error))
			continue
		}
		line := fmt.Sprintf("%s %s 耗时 %s 尝试 %d",
			formatTime(r.Start), resultText(r.Success), formatDuration(r.Duration), r.Attempts)
		if r.Error != "" {
			line += " 错误：" + r.Error
		}
		lines = append(lines, line)
	}
	return "执行历史：\n" + strings.Join(lines, "\n")
}

func formatSchedulerHistory(records []scheduler.RunRecord) string {
	if len(records) == 0 {
		return "暂无执行历史。"
	}
	lines := make([]string, 0, len(records))
	for _, r := range slices.Backward(records) {

		if r.Skipped {
			lines = append(lines, fmt.Sprintf("%s 跳过：%s", formatTime(r.Start), r.Error))
			continue
		}
		line := fmt.Sprintf("%s %s 耗时 %s",
			formatTime(r.Start), resultText(r.Success), formatDuration(r.Duration))
		if r.Error != "" {
			line += " 错误：" + r.Error
		}
		lines = append(lines, line)
	}
	return "执行历史：\n" + strings.Join(lines, "\n")
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "未运行"
	}
	return t.Format("2006-01-02 15:04:05")
}

func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	return d.Round(time.Millisecond).String()
}

func resultText(ok bool) string {
	if ok {
		return "成功"
	}
	return "失败"
}

func runningText(running bool) string {
	if running {
		return "运行中"
	}
	return "空闲"
}

func schedulerStateText(st scheduler.JobStatus) string {
	switch {
	case st.Canceled:
		return "已取消"
	case st.Removed:
		return "已结束"
	default:
		return runningText(st.Running)
	}
}

func schedulerKindText(kind string) string {
	switch kind {
	case "cron":
		return "cron"
	case "after":
		return "一次性"
	default:
		return "周期"
	}
}

func jobStateText(state job.State) string {
	switch state {
	case job.StatePending:
		return "待执行"
	case job.StateRunning:
		return "运行中"
	case job.StateSucceeded:
		return "成功"
	case job.StateFailed:
		return "失败"
	case job.StateCanceled:
		return "已取消"
	default:
		return string(state)
	}
}

func reply(c *engine.Context, text string) error {
	return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
}
