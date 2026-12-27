// Package workflow 是 v2 分发版的内置声明式工作流插件（#440）。
//
// 插件把框架 workflow 执行器接入账号级 engine、middleware/dedup、scheduler、
// state、FSM、AI 服务、出站 egress、审计与 Prometheus 指标，并提供：
//   - 严格的 plugins.workflow 配置校验（ConfigSchema + ValidateConfig，--check 复用）；
//   - 事件/命令/定时器/连接器触发器，按正常 engine 路由与 middlewares 执行；
//   - 原子热替换：先完整校验与同步定时器，失败时保留旧规则；
//   - 停用/卸载时取消在途规则与定时器并等待 goroutine 退出，无孤儿 matcher/任务；
//   - 离线回放/显式 dry_run 自动进入无副作用预览模式并输出计划报告。
//
// 规则文档结构、安全边界与运维说明见 docs/04-operations/WORKFLOW.md 与
// config.example.yaml 的 plugins.workflow 示例。
package workflow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/middleware"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

const (
	pluginName     = "workflow"
	configPrefix   = "plugins.workflow"
	timerJobPrefix = "workflow/"
)

// ErrClosed 表示工作流插件已停用/卸载。
var ErrClosed = errors.New("workflow: plugin is closed")

// Plugin 是工作流插件实例。
type Plugin struct {
	lifeMu sync.Mutex // 串行化规则替换、停用与 WaitGroup.Add
	closed bool
	root   context.Context
	cancel context.CancelFunc

	engine     *engine.Engine
	state      state.Store
	scheduler  *scheduler.Scheduler
	fsm        *fsm.Manager
	emitter    effect.Emitter
	audit      func(plugin.AuditRecord)
	metrics    *plugin.MetricsRegistrar
	health     *plugin.HealthRegistrar
	logger     *slog.Logger
	account    identity.AccountRef
	primitives clock.Source
	offline    bool

	exec *coreworkflow.Executor

	matcherInstalled bool
	commandInstalled bool
	metricsInstalled bool
	inflight         sync.WaitGroup
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            pluginName,
			Version:         "2.10.0",
			Description:     "声明式工作流规则引擎（trigger/condition/action + 审计/指标/dry-run/热重载）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"workflow", "workflow-dedup"},
			OptionalDeps:    []string{"ai"},
		},
		ConfigSchema: []plugin.ConfigField{
			{Key: "version", Type: plugin.ConfigTypeInt, Description: "规则文档版本（当前为 1）"},
			{Key: "dry_run", Type: plugin.ConfigTypeBool, Description: "只规划不产生副作用"},
			{Key: "priority", Type: plugin.ConfigTypeInt, Description: "事件 matcher 优先级（升序）"},
			{Key: "dead_letter", Type: plugin.ConfigTypeBool, Description: "动作失败写入有界死信诊断"},
			{Key: "limits", Type: plugin.ConfigTypeAny, Description: "文档/规则/动作/模板/超时/并发上限"},
			{Key: "secrets", Type: plugin.ConfigTypeAny, Description: "命名秘密值（仅 secret:// 引用解析）"},
			{Key: "machines", Type: plugin.ConfigTypeAny, Description: "工作流可用的 FSM 会话机声明（name/initial/states 必填，可选 transitions）"},
			{Key: "exposed_commands", Type: plugin.ConfigTypeAny, Description: "显式暴露给 command 动作的命令及附加权限"},
			{Key: "rules", Type: plugin.ConfigTypeAny, Description: "版本化规则列表"},
		},
		ValidateConfig: func(cfg map[string]any) error {
			_, err := coreworkflow.ParseConfig(cfg, configPrefix)
			return coreworkflow.RedactConfigError(cfg, err)
		},
		Setup:  setup,
		Reload: reload,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx == nil || pctx.Engine == nil {
		return nil, errors.New("workflow: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	logger := pctx.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clockSource := clock.Normalize(clock.Source{
		Clock:       pctx.Clock,
		Random:      pctx.Random,
		IDGenerator: pctx.IDGenerator,
	})
	account := identity.AccountRef{}
	if pctx.Account != nil {
		account = *pctx.Account
	}
	offline, _ := plugin.OptionalService[bool](pctx, plugin.ServiceOffline)
	root, cancel := context.WithCancel(context.Background())
	p := &Plugin{
		root:       root,
		cancel:     cancel,
		engine:     pctx.Engine,
		state:      st,
		scheduler:  pctx.Scheduler,
		fsm:        pctx.FSM,
		emitter:    pctx.Emitter,
		audit:      pctx.Audit,
		metrics:    pctx.Metrics,
		health:     pctx.Health,
		logger:     logger,
		account:    account,
		primitives: clockSource,
		offline:    offline,
	}
	httpClient := func(service string) *http.Client { return pctx.HTTPClient(service) }
	exec := coreworkflow.NewExecutor(coreworkflow.ExecutorConfig{
		Store:       st,
		FSM:         pctx.FSM,
		Engine:      pctx.Engine,
		Emitter:     pctx.Emitter,
		AIResolver:  aiResolver(pctx),
		Egress:      egressFromContext(pctx),
		HTTPClient:  httpClient,
		Clock:       clockSource.Clock,
		Random:      clockSource.Random,
		IDGenerator: clockSource.IDGenerator,
		Account:     account,
		Audit:       pctx.Audit,
		Logger:      logger,
		Offline:     offline,
		Lifetime:    root,
	})
	p.exec = exec
	if err := p.applyConfig(pctx.Config, pctx); err != nil {
		cancel()
		return nil, err
	}
	return p, nil
}

func reload(prev any, pctx *plugin.Context) (any, error) {
	p, ok := prev.(*Plugin)
	if !ok || p == nil {
		return nil, errors.New("workflow: reload requires previous plugin instance")
	}
	if pctx == nil {
		return nil, errors.New("workflow: reload context is nil")
	}
	if err := p.applyConfig(pctx.Config, pctx); err != nil {
		return nil, err
	}
	return p, nil
}

// Close 实现 io.Closer；Host 在 Teardown 阶段调用，幂等。
// 停用/卸载/重载替换失败回滚时取消定时器与在途规则并等待 goroutine 退出。
func (p *Plugin) Close() error {
	if p == nil {
		return nil
	}
	return p.shutdown()
}

// shutdown 取消根上下文、定时器与在途动作并等待全部 goroutine 退出。
func (p *Plugin) shutdown() error {
	if p == nil {
		return nil
	}
	p.lifeMu.Lock()
	if p.closed {
		p.lifeMu.Unlock()
		return nil
	}
	p.closed = true
	if p.scheduler != nil {
		p.scheduler.RemoveByPrefix(timerJobPrefix)
	}
	p.cancel()
	p.lifeMu.Unlock()

	p.inflight.Wait()
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.exec.Wait(waitCtx); err != nil {
		return fmt.Errorf("workflow: wait in-flight actions: %w", err)
	}
	return nil
}

// DryRunReport 返回当前 dry-run/离线计划报告快照。
func (p *Plugin) DryRunReport() coreworkflow.Report {
	if p == nil || p.exec == nil {
		return coreworkflow.Report{Schema: coreworkflow.ReportSchema, Plans: []coreworkflow.PlanRecord{}}
	}
	return p.exec.Report()
}

// ResetReport 清空计划、预览状态与拒绝错误。
func (p *Plugin) ResetReport() {
	if p != nil && p.exec != nil {
		p.exec.ResetReport()
	}
}

// DeadLetters 返回有界动作死信诊断副本。
func (p *Plugin) DeadLetters() []coreworkflow.DeadLetter {
	if p == nil || p.exec == nil {
		return nil
	}
	return p.exec.DeadLetters()
}

// Stats 返回运行计数快照。
func (p *Plugin) Stats() coreworkflow.Stats {
	if p == nil || p.exec == nil {
		return coreworkflow.Stats{}
	}
	return p.exec.Stats()
}

// LastValidationErrors 返回最近一次被拒绝热重载的校验错误（已脱敏）。
func (p *Plugin) LastValidationErrors() []string {
	if p == nil || p.exec == nil {
		return nil
	}
	return p.exec.Report().ValidationErrors
}

// Rules 返回当前生效规则的只读副本。
func (p *Plugin) Rules() []coreworkflow.Rule {
	if p == nil || p.exec == nil {
		return nil
	}
	doc := p.exec.Document()
	if doc == nil {
		return nil
	}
	out := make([]coreworkflow.Rule, len(doc.Rules))
	copy(out, doc.Rules)
	return out
}

// ApplyConfig 校验并原子替换规则；失败时保留旧规则与定时器。
func (p *Plugin) ApplyConfig(raw map[string]any) error {
	if p == nil {
		return ErrClosed
	}
	return p.applyConfig(raw, nil)
}

func (p *Plugin) applyConfig(raw map[string]any, regCtx *plugin.Context) error {
	if p == nil {
		return ErrClosed
	}
	doc, err := coreworkflow.ParseConfig(raw, configPrefix)
	if err != nil {
		redacted := coreworkflow.RedactConfigError(raw, err)
		p.recordValidationErrors(redacted)
		return redacted
	}
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()
	if p.closed {
		return ErrClosed
	}
	oldDoc := p.exec.Document()
	if err := p.ensureMachinesLocked(doc); err != nil {
		return err
	}
	if err := p.syncTimersLocked(doc, oldDoc); err != nil {
		p.recordValidationErrors(err)
		return err
	}
	if err := p.exec.Install(doc); err != nil {
		p.restoreTimersLocked(oldDoc)
		return err
	}
	if err := p.ensureRuntimeLocked(regCtx, doc); err != nil {
		if oldDoc != nil {
			_ = p.exec.Install(oldDoc)
		}
		p.restoreTimersLocked(oldDoc)
		return err
	}
	p.exec.SetLastValidationErrors(nil)
	return nil
}

func (p *Plugin) ensureMachinesLocked(doc *coreworkflow.Document) error {
	if p.fsm == nil || len(doc.Machines) == 0 {
		return nil
	}
	existing := make(map[string]struct{})
	for _, name := range p.fsm.Machines() {
		existing[name] = struct{}{}
	}
	for _, machine := range doc.Machines {
		if _, ok := existing[machine.Name]; ok {
			continue
		}
		err := p.fsm.Register(fsm.Definition{
			Name:    machine.Name,
			Initial: machine.Initial,
			Handler: func(*engine.Context, *fsm.Session) error { return nil },
		})
		if err != nil {
			return fmt.Errorf("workflow: register fsm machine %q: %w", machine.Name, err)
		}
		existing[machine.Name] = struct{}{}
	}
	return nil
}

func (p *Plugin) recordValidationErrors(err error) {
	if err == nil {
		p.exec.SetLastValidationErrors(nil)
		return
	}
	var list []string
	if validations, ok := errors.AsType[coreworkflow.ValidationErrors](err); ok {
		for _, item := range validations {
			list = append(list, p.exec.Redactor().Redact(item.Error()))
		}
	} else {
		list = append(list, p.exec.Redactor().Redact(err.Error()))
	}
	p.exec.SetLastValidationErrors(list)
}

func (p *Plugin) ensureRuntimeLocked(regCtx *plugin.Context, doc *coreworkflow.Document) error {
	if len(doc.Rules) == 0 {
		return nil
	}
	regEngine := p.engine
	metrics := p.metrics
	health := p.health
	if regCtx != nil {
		if regCtx.Engine != nil {
			regEngine = regCtx.Engine
		}
		if regCtx.Metrics != nil {
			metrics = regCtx.Metrics
		}
		if regCtx.Health != nil {
			health = regCtx.Health
		}
	}
	if regEngine == nil {
		return errors.New("workflow: engine is required")
	}
	if !p.matcherInstalled {
		regEngine.On("", func(*engine.Context) bool { return true }).
			ID("workflow/events").
			Priority(doc.Priority).
			Use(middleware.Dedup(p.exec.DedupStore(), doc.Limits.DedupTTL, middleware.WithDedupNamespace(coreworkflow.DedupNamespace))).
			Handle(p.handleEvent)
		p.matcherInstalled = true
	}
	if !p.commandInstalled {
		if err := p.registerCommand(regEngine); err != nil {
			return err
		}
		p.commandInstalled = true
	}
	if !p.metricsInstalled && metrics != nil {
		if err := p.registerMetrics(metrics); err != nil {
			return err
		}
		p.metricsInstalled = true
	}
	if health != nil {
		if err := health.Set(plugin.HealthHealthy, "workflow rules active"); err != nil && p.logger != nil {
			p.logger.Warn("workflow: health report rejected", "error", err)
		}
	}
	return nil
}

func (p *Plugin) handleEvent(c *engine.Context) error {
	p.lifeMu.Lock()
	if p.closed {
		p.lifeMu.Unlock()
		return nil
	}
	p.inflight.Add(1)
	p.lifeMu.Unlock()
	defer p.inflight.Done()
	return p.exec.ExecuteEvent(c)
}

func (p *Plugin) registerCommand(regEngine *engine.Engine) error {
	def := commandDefinition()
	handler := func(c *engine.Context) error { return p.handleCommand(c) }
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		regEngine.OnDefinition(kind, def).
			ID("workflow/command/" + string(kind)).
			OnDenied(func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
			}).
			Handle(handler)
	}
	return nil
}

func (p *Plugin) handleCommand(c *engine.Context) error {
	args := c.Args()
	if len(args) > 0 {
		switch args[0] {
		case "status", "help":
			return c.Reply(event.Segment{Type: event.SegmentText, Text: p.statusText()})
		case "report":
			report := p.DryRunReport()
			raw, err := jsonx.Marshal(report)
			if err != nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "生成报告失败。"})
			}
			text := string(raw)
			if len(text) > 3500 {
				text = text[:3500] + "…"
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
		default:
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
		}
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: p.statusText()})
}

func (p *Plugin) statusText() string {
	doc := p.exec.Document()
	stats := p.Stats()
	ruleCount := 0
	dryRun := false
	if doc != nil {
		ruleCount = len(doc.Rules)
		dryRun = doc.DryRun
	}
	var b strings.Builder
	fmt.Fprintf(&b, "工作流状态：规则=%d dry_run=%t offline=%t\n", ruleCount, dryRun || p.offline, p.offline)
	fmt.Fprintf(&b, "死信=%d 计划=%d 执行=%d\n", stats.DeadLetters, stats.Planned, stats.Executed)
	return strings.TrimSpace(b.String())
}

func (p *Plugin) registerMetrics(metrics *plugin.MetricsRegistrar) error {
	if metrics == nil {
		return nil
	}
	families := []plugin.MetricFamily{
		{
			Name: "runs_total", Help: "工作流规则执行次数", Type: plugin.MetricCounter,
			Labels: []string{"rule"},
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return metricSamples(p.Stats().Runs, "rule"), nil
			},
		},
		{
			Name: "failures_total", Help: "工作流动作失败/拒绝次数", Type: plugin.MetricCounter,
			Labels: []string{"rule"},
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return metricSamples(p.Stats().Failures, "rule"), nil
			},
		},
		{
			Name: "limits_total", Help: "工作流限制触发次数", Type: plugin.MetricCounter,
			Labels: []string{"kind"},
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return metricSamples(p.Stats().Limits, "kind"), nil
			},
		},
		{
			Name: "actions_total", Help: "工作流动作尝试次数", Type: plugin.MetricCounter,
			Labels: []string{"action"},
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return metricSamples(p.Stats().Actions, "action"), nil
			},
		},
		{
			Name: "dead_letters_total", Help: "工作流动作死信记录数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.Stats().DeadLetters)}}, nil
			},
		},
	}
	for _, family := range families {
		if err := metrics.Add(family); err != nil {
			return fmt.Errorf("workflow: register metric %s: %w", family.Name, err)
		}
	}
	return nil
}

func metricSamples(values map[string]int64, label string) []plugin.MetricSample {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]plugin.MetricSample, 0, len(keys))
	for _, key := range keys {
		out = append(out, plugin.MetricSample{
			Labels: map[string]string{label: key},
			Value:  float64(values[key]),
		})
	}
	return out
}

func aiResolver(pctx *plugin.Context) func() coreworkflow.AIService {
	handle, handleErr := plugin.WatchDependency[coreworkflow.AIService](pctx, "ai")
	initialLive := false
	if handleErr == nil {
		_, initialLive = handle.Current()
	}
	return func() coreworkflow.AIService {
		if handleErr == nil {
			if svc, ok := handle.Current(); ok {
				return svc
			}
			if initialLive {
				// 依赖曾被 Host 注入：disable 后必须回到不可用，不能回退到 Setup 快照。
				return nil
			}
		}
		if svc, ok := plugin.OptionalService[coreworkflow.AIService](pctx, coreworkflow.ServiceAIService); ok {
			return svc
		}
		if pctx == nil {
			return nil
		}
		if inst, ok := pctx.ResolveDep("ai"); ok {
			if svc, ok := inst.Value.(coreworkflow.AIService); ok {
				return svc
			}
		}
		return nil
	}
}

func egressFromContext(pctx *plugin.Context) coreworkflow.EgressPublisher {
	pub, _ := plugin.OptionalService[coreworkflow.EgressPublisher](pctx, coreworkflow.ServiceEgress)
	return pub
}
