package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type contextKey int

const (
	bypassKey contextKey = iota + 1
	timerRuleKey
	depthKey
	stackKey
	scopeKey
)

// WithInvocationBypass 标记由工作流 command 动作产生的合成事件上下文；
// 工作流 matcher 收到该标记时不再再次触发规则（循环防护）。
func WithInvocationBypass(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, bypassKey, true)
}

// IsInvocationBypass 报告上下文是否带有工作流调用旁路标记。
func IsInvocationBypass(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(bypassKey).(bool)
	return v
}

// WithTimerRule 标记一个由定时器触发、只应执行指定规则的合成事件。
func WithTimerRule(ctx context.Context, ruleID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, timerRuleKey, ruleID)
}

// TimerRuleFromContext 返回定时器规则标识。
func TimerRuleFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	id, ok := ctx.Value(timerRuleKey).(string)
	return id, ok && id != ""
}

func withWorkflowDepth(ctx context.Context, depth int, stack []string) context.Context {
	ctx = context.WithValue(ctx, depthKey, depth)
	copied := append([]string(nil), stack...)
	return context.WithValue(ctx, stackKey, copied)
}

func workflowDepth(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	depth, _ := ctx.Value(depthKey).(int)
	return depth
}

func workflowStack(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	stack, _ := ctx.Value(stackKey).([]string)
	return stack
}

// Scope 是动作调用外部服务时携带的账号/会话作用域。
type Scope struct {
	Account identity.AccountRef `json:"account"`
	ChatID  string              `json:"chat_id"`
	UserID  string              `json:"user_id"`
	EventID string              `json:"event_id,omitempty"`
	RuleID  string              `json:"rule_id,omitempty"`
}

// WithScope 把账号/会话作用域写入 context。
func WithScope(ctx context.Context, scope Scope) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, scopeKey, scope)
}

// ScopeFromContext 读取账号/会话作用域。
func ScopeFromContext(ctx context.Context) (Scope, bool) {
	if ctx == nil {
		return Scope{}, false
	}
	scope, ok := ctx.Value(scopeKey).(Scope)
	return scope, ok
}

// ExecutorConfig 是执行器依赖；所有外部边界都可注入以便确定性测试/离线回放。
type ExecutorConfig struct {
	Store       state.Store
	StoreSwitch *SwitchStore
	FSM         *fsm.Manager
	Engine      *engine.Engine
	Emitter     effect.Emitter
	AI          AIService
	AIResolver  func() AIService
	Egress      EgressPublisher
	HTTPClient  func(service string) *http.Client
	Clock       clock.Clock
	Random      clock.Random
	IDGenerator clock.IDGenerator
	Account     identity.AccountRef
	Audit       func(plugin.AuditRecord)
	Logger      *slog.Logger
	Offline     bool
	// Lifetime 是插件生命周期 context；取消时在途规则/动作与模板求值停止。
	Lifetime context.Context
	// OnConcurrencyWait 是并发上限触发的可观测/测试钩子；在容量已满、调用方
	// 即将等待时同步调用一次（不得阻塞或重入执行器）。
	OnConcurrencyWait func()
}

// Executor 是编译后规则文档的并发安全执行器。
type Executor struct {
	cfg         ExecutorConfig
	lifetime    context.Context
	hasLifetime bool

	doc         atomic.Pointer[compiledDocument]
	sem         *semaphore
	storeSwitch *SwitchStore
	preview     *PreviewStore
	rate        *rateTracker
	dryRate     *rateTracker
	now         func() time.Time
	defaultHTTP *http.Client

	claimsMu sync.Mutex
	claims   map[string]eventClaim
	claimSeq uint64

	statsMu sync.Mutex
	stats   Stats

	deadMu    sync.Mutex
	dead      []DeadLetter
	deadLimit int

	plansMu  sync.Mutex
	plans    []PlanRecord
	lastErrs []string

	wg sync.WaitGroup
}

// NewExecutor 创建执行器；doc 可为 nil（空规则）。
func NewExecutor(cfg ExecutorConfig) *Executor {
	if cfg.Store == nil {
		cfg.Store = state.NewMemory()
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.System{}
	}
	if cfg.Random == nil {
		cfg.Random = clock.NewRandom()
	}
	if cfg.IDGenerator == nil {
		cfg.IDGenerator = clock.NewIDGenerator()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	hasLifetime := cfg.Lifetime != nil
	if cfg.Lifetime == nil {
		cfg.Lifetime = context.Background()
	}
	x := &Executor{
		cfg:         cfg,
		lifetime:    cfg.Lifetime,
		hasLifetime: hasLifetime,
		sem:         newSemaphore(DefaultLimits().MaxConcurrency),
		storeSwitch: cfg.StoreSwitch,
		preview:     NewPreviewStore(cfg.Store),
		rate:        newRateTracker(DefaultLimits().MaxRateKeys),
		dryRate:     newRateTracker(DefaultLimits().MaxRateKeys),
		now:         cfg.Clock.Now,
		claims:      make(map[string]eventClaim),
		deadLimit:   DefaultLimits().DeadLetterLimit,
		defaultHTTP: newDefaultWorkflowHTTPClient(),
	}
	if x.storeSwitch == nil {
		x.storeSwitch = NewSwitchStore(cfg.Store)
	}
	return x
}

// Install 原子发布新文档快照并同步并发/限流配置；失败文档不会被接受。
func (x *Executor) Install(doc *Document) error {
	if doc == nil || doc.compiled == nil {
		return errors.New("workflow: document is not compiled")
	}
	x.doc.Store(doc.compiled)
	x.sem.setLimit(doc.Limits.MaxConcurrency)
	x.rate.setMaxKeys(doc.Limits.MaxRateKeys)
	x.dryRate.setMaxKeys(doc.Limits.MaxRateKeys)
	x.deadMu.Lock()
	x.deadLimit = doc.Limits.DeadLetterLimit
	if len(x.dead) > x.deadLimit {
		x.dead = append([]DeadLetter(nil), x.dead[len(x.dead)-x.deadLimit:]...)
	}
	x.deadMu.Unlock()
	x.preview.Reset()
	x.dryRate.reset()
	x.resetClaims()
	x.plansMu.Lock()
	x.plans = nil
	x.plansMu.Unlock()
	if x.dryRunFor(doc.compiled) {
		x.storeSwitch.Set(x.preview)
	} else {
		x.storeSwitch.Set(x.cfg.Store)
	}
	return nil
}

// Redactor 返回当前文档快照的脱敏器。
func (x *Executor) Redactor() *Redactor {
	if x == nil {
		return NewRedactor()
	}
	if comp := x.doc.Load(); comp != nil && comp.redactor != nil {
		return comp.redactor
	}
	return NewRedactor()
}

// Document 返回当前已安装的文档快照（只读）。
func (x *Executor) Document() *Document {
	if x == nil {
		return nil
	}
	comp := x.doc.Load()
	if comp == nil {
		return nil
	}
	return comp.doc
}

// DryRun 报告当前是否运行在无副作用预览模式（显式 dry_run 或离线模式）。
func (x *Executor) DryRun() bool {
	if x == nil {
		return true
	}
	return x.dryRunFor(x.doc.Load())
}

// dryRunFor 根据文档快照决定无副作用预览模式，避免在途事件被并发 Install
// 改变执行模式（#890）；离线模式始终强制 dry-run。
func (x *Executor) dryRunFor(comp *compiledDocument) bool {
	if x == nil || x.cfg.Offline {
		return true
	}
	return comp == nil || comp.doc.DryRun
}

// Wait 等待全部在途规则 goroutine 结束（受 ctx 限制）。
func (x *Executor) Wait(ctx context.Context) error {
	if x == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	go func() {
		x.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Store 返回当前文档使用的状态存储（normal=基础 store，dry-run=预览 store）。
func (x *Executor) Store() state.Store {
	if x.DryRun() {
		return x.preview
	}
	return x.cfg.Store
}

// PreviewStore 返回隔离的 dry-run 状态预览层。
func (x *Executor) PreviewStore() *PreviewStore { return x.preview }

// DedupStore 返回 middleware.Dedup 使用的切换存储。
func (x *Executor) DedupStore() state.Store { return x.storeSwitch }

// SetLastValidationErrors 记录最近一次被拒绝的配置校验错误（脱敏后）。
func (x *Executor) SetLastValidationErrors(errs []string) {
	x.plansMu.Lock()
	x.lastErrs = append([]string(nil), errs...)
	x.plansMu.Unlock()
}

// ResetReport 清空 dry-run 计划、预览状态、限流、拒绝错误与事件规则去重 claim。
//
// 预览层（包含 middleware.Dedup 的 dry-run claim）与执行器内存 claim 必须同时
// 清空，否则同一事件在 ResetReport 后仍会被当成重复事件跳过（#612）。
func (x *Executor) ResetReport() {
	x.plansMu.Lock()
	x.plans = nil
	x.lastErrs = nil
	x.plansMu.Unlock()
	x.preview.Reset()
	x.dryRate.reset()
	x.resetClaims()
}

func (x *Executor) resetClaims() {
	x.claimsMu.Lock()
	clear(x.claims)
	x.claimsMu.Unlock()
}

// Report 返回 dry-run/离线回放的确定性汇总报告。
func (x *Executor) Report() Report {
	report := Report{
		Schema:  ReportSchema,
		DryRun:  x.DryRun(),
		Offline: x.cfg.Offline,
		Plans:   []PlanRecord{},
		Stats:   x.Stats(),
	}
	if comp := x.doc.Load(); comp != nil {
		report.Rules = len(comp.rules)
	}
	x.plansMu.Lock()
	if len(x.plans) > 0 {
		report.Plans = append(report.Plans, x.plans...)
	}
	if len(x.lastErrs) > 0 {
		report.ValidationErrors = append([]string(nil), x.lastErrs...)
	}
	x.plansMu.Unlock()
	return report
}

// ValidateReport 校验原始配置并返回包含路径错误的 dry-run 报告。
func ValidateReport(raw map[string]any, prefix string) Report {
	errs := ValidateConfig(raw, prefix)
	report := Report{
		Schema: ReportSchema,
		DryRun: true,
		Plans:  []PlanRecord{},
		Stats:  emptyStats(),
	}
	if len(errs) > 0 {
		redactor := NewRedactor(secretsFromRawConfig(raw)...)
		for _, item := range errs {
			report.ValidationErrors = append(report.ValidationErrors, redactor.Redact(item.Error()))
		}
		return report
	}
	doc, err := ParseConfig(raw, prefix)
	if err != nil {
		redactor := NewRedactor(secretsFromRawConfig(raw)...)
		report.ValidationErrors = append(report.ValidationErrors, redactor.Redact(err.Error()))
		return report
	}
	report.Rules = len(doc.Rules)
	return report
}

func (x *Executor) appendPlan(plan PlanRecord) {
	x.plansMu.Lock()
	x.plans = append(x.plans, plan)
	x.plansMu.Unlock()
}

// mergeLifetime 返回同时响应调用方 ctx 与插件生命周期取消的上下文。
func (x *Executor) mergeLifetime(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	if x == nil || !x.hasLifetime {
		return ctx, func() {}
	}
	merged, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(x.lifetime, cancel)
	return merged, func() {
		stop()
		cancel()
	}
}

func (x *Executor) recordPlanError(plan *PlanRecord, err error, redactor *Redactor) {
	text := redactor.ErrorText(err)
	if text != "" {
		plan.Errors = append(plan.Errors, text)
	}
}

// ExecuteEvent 是工作流 matcher 的入口：处理普通事件、定时器合成事件、
// 命令动作旁路与递归/循环防护。所有动作失败均被吸收，不向 engine 返回错误。
func (x *Executor) ExecuteEvent(c *engine.Context) error {
	if x == nil || c == nil {
		return nil
	}
	comp := x.doc.Load()
	if comp == nil {
		return nil
	}
	ctx := c.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if x.hasLifetime && x.lifetime != nil && x.lifetime.Err() != nil {
		return nil
	}
	mergedCtx, cleanup := x.mergeLifetime(ctx)
	defer cleanup()
	ctx = mergedCtx
	limits := comp.doc.Limits
	if IsInvocationBypass(ctx) {
		return nil
	}
	if depth := workflowDepth(ctx); depth >= limits.MaxDepth {
		x.recordLimit(comp, "", "recursion")
		return nil
	}
	dry := x.dryRunFor(comp)
	if ruleID, ok := TimerRuleFromContext(ctx); ok {
		return x.executeTimerRule(ctx, c, comp, ruleID, dry)
	}
	ev := c.Event()
	stack := workflowStack(ctx)
	budget := &actionBudget{remaining: limits.MaxActionsPerEvent}
	redactor := comp.redactor
	for _, cr := range comp.rules {
		if !cr.rule.Enabled {
			continue
		}
		if !triggerMatchesEvent(cr, ev) {
			continue
		}
		if containsString(stack, cr.rule.ID) {
			if dry {
				x.appendPlan(PlanRecord{
					Schema: PlanSchema, EventID: ev.ID, DedupKey: ev.DedupKey,
					EventKind: string(ev.Kind), RuleID: cr.rule.ID, RuleOrder: cr.order,
					Priority: cr.rule.Priority, Trigger: cr.trigger.kind, Matched: true,
					Status: "limited", Errors: []string{"recursive rule invocation blocked"},
					At: x.now().UTC(),
				})
			} else {
				x.recordLimit(comp, cr.rule.ID, "loop")
			}
			continue
		}
		if dry {
			stop := x.planRule(ctx, c, comp, cr, ev, budget, stack)
			if stop {
				break
			}
			continue
		}
		stop := x.runRule(ctx, c, comp, cr, ev, stack, budget, redactor, dry)
		if stop {
			break
		}
	}
	return nil
}

func (x *Executor) executeTimerRule(ctx context.Context, c *engine.Context, comp *compiledDocument, ruleID string, dry bool) error {
	cr, ok := comp.byID[ruleID]
	if !ok || !cr.rule.Enabled || cr.rule.Trigger.Type != TriggerTimer {
		return nil
	}
	if depth := workflowDepth(ctx); depth >= comp.doc.Limits.MaxDepth {
		x.recordLimit(comp, ruleID, "recursion")
		return nil
	}
	ev := c.Event()
	budget := &actionBudget{remaining: comp.doc.Limits.MaxActionsPerEvent}
	stack := workflowStack(ctx)
	if containsString(stack, ruleID) {
		if dry {
			x.appendPlan(PlanRecord{
				Schema: PlanSchema, EventID: ev.ID, DedupKey: ev.DedupKey,
				EventKind: string(ev.Kind), RuleID: ruleID, RuleOrder: cr.order,
				Priority: cr.rule.Priority, Trigger: cr.trigger.kind, Matched: true,
				Status: "limited", Errors: []string{"recursive rule invocation blocked"},
				At: x.now().UTC(),
			})
		} else {
			x.recordLimit(comp, ruleID, "loop")
		}
		return nil
	}
	if dry {
		x.planRule(ctx, c, comp, cr, ev, budget, stack)
		return nil
	}
	x.runRule(ctx, c, comp, cr, ev, stack, budget, comp.redactor, dry)
	return nil
}

func triggerMatchesEvent(cr *compiledRule, ev event.Event) bool {
	ct := cr.trigger
	switch ct.kind {
	case TriggerEvent:
		_, ok := ct.kinds[string(ev.Kind)]
		return ok
	case TriggerCommand:
		if len(ct.kinds) > 0 {
			if _, ok := ct.kinds[string(ev.Kind)]; !ok {
				return false
			}
		}
		parsed, ok := command.Parse(event.Content(ev), ct.prefix)
		return ok && parsed.Name == ct.command
	case TriggerConnector:
		if ct.connector == "" || !strings.HasPrefix(ev.ID, "connector:"+ct.connector+":") {
			return false
		}
		if len(ct.kinds) > 0 {
			if _, ok := ct.kinds[string(ev.Kind)]; !ok {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func containsString(list []string, target string) bool {
	return slices.Contains(list, target)
}

func (x *Executor) evalLimits(ctx context.Context, comp *compiledDocument) EvalLimits {
	now := x.now()
	return EvalLimits{
		MaxSteps:       comp.doc.Limits.MaxExpressionSteps,
		MaxOutputBytes: comp.doc.Limits.MaxOutputBytes,
		Deadline:       now.Add(comp.doc.Limits.RuleTimeout),
		Now:            x.now,
		Ctx:            ctx,
	}
}

func (x *Executor) eventKey(ev event.Event) string {
	if ev.DedupKey != "" {
		return ev.DedupKey
	}
	if ev.ID != "" {
		return "id:" + ev.ID
	}
	sum := sha256.Sum256([]byte(event.Content(ev)))
	return "content:" + hex.EncodeToString(sum[:])
}

type eventClaim struct {
	expires time.Time
	token   uint64
}

func (x *Executor) claimEventRule(ruleID, eventKey string, ttl time.Duration) (uint64, bool) {
	if ttl <= 0 {
		ttl = DefaultLimits().DedupTTL
	}
	now := x.now()
	key := ruleID + "\x00" + eventKey
	x.claimsMu.Lock()
	defer x.claimsMu.Unlock()
	if claim, ok := x.claims[key]; ok {
		if now.Before(claim.expires) {
			return 0, false
		}
		delete(x.claims, key)
	}
	if len(x.claims) > 4096 {
		for k, claim := range x.claims {
			if !now.Before(claim.expires) {
				delete(x.claims, k)
			}
		}
		if len(x.claims) > 4096 {
			keys := make([]string, 0, len(x.claims))
			for k := range x.claims {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool {
				a, b := x.claims[keys[i]], x.claims[keys[j]]
				if a.expires.Equal(b.expires) {
					return keys[i] < keys[j]
				}
				return a.expires.Before(b.expires)
			})
			for _, k := range keys[:len(keys)-4096] {
				delete(x.claims, k)
			}
		}
	}
	x.claimSeq++
	token := x.claimSeq
	x.claims[key] = eventClaim{expires: now.Add(ttl), token: token}
	return token, true
}

// releaseEventRule 仅释放本次 claim 持有的条目，避免并发重装/重新 claim 后误删新 claim。
func (x *Executor) releaseEventRule(ruleID, eventKey string, token uint64) {
	if token == 0 {
		return
	}
	key := ruleID + "\x00" + eventKey
	x.claimsMu.Lock()
	if claim, ok := x.claims[key]; ok && claim.token == token {
		delete(x.claims, key)
	}
	x.claimsMu.Unlock()
}

// evaluateConditions 在给定上下文中按顺序求值条件；返回是否满足与逐项结果。
func (x *Executor) evaluateConditions(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, ev event.Event, dry bool, data map[string]any) (bool, []ConditionPlan, []error) {
	if len(cr.conditions) == 0 {
		return true, nil, nil
	}
	results := make([]ConditionPlan, 0, len(cr.conditions))
	var errs []error
	modeAny := cr.rule.ConditionMode == ConditionModeAny
	overall := !modeAny
	for i := range cr.conditions {
		cc := &cr.conditions[i]
		passed, err := x.evalCondition(ctx, c, comp, cr, cc, ev, dry, data)
		if err != nil {
			errs = append(errs, err)
			results = append(results, ConditionPlan{
				Index: i, Type: cc.condition.Type, Result: false,
				Error: comp.redactor.ErrorText(err),
			})
			if !modeAny {
				return false, results, errs
			}
			continue
		}
		results = append(results, ConditionPlan{Index: i, Type: cc.condition.Type, Result: passed})
		if modeAny {
			if passed {
				return true, results, errs
			}
		} else if !passed {
			return false, results, errs
		}
	}
	return overall, results, errs
}

func (x *Executor) evalCondition(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, cc *compiledCondition, ev event.Event, dry bool, data map[string]any) (bool, error) {
	cond := cc.condition
	result := false
	var err error
	switch cond.Type {
	case ConditionPlatform:
		_, result = cc.values[ev.Platform]
	case ConditionChat:
		result = true
		if len(cc.ids) > 0 {
			if _, ok := cc.ids[ev.Chat.ID]; !ok {
				result = false
			}
		}
		if result && cond.IsGroup != nil && ev.Chat.IsGroup != *cond.IsGroup {
			result = false
		}
		if result && cond.IsDM != nil && ev.Chat.IsDM != *cond.IsDM {
			result = false
		}
	case ConditionUser:
		_, result = cc.ids[ev.Sender.ID]
	case ConditionRole:
		_, result = cc.values[string(ev.Sender.GroupRole)]
	case ConditionPermission:
		result = true
		if len(cc.permissionsAny) > 0 && !x.authorize(ctx, ev, cc.permissionsAny...) {
			result = false
		}
		if result && len(cc.permissionsAll) > 0 {
			for _, perm := range cc.permissionsAll {
				if !x.authorize(ctx, ev, perm) {
					result = false
					break
				}
			}
		}
	case ConditionState:
		key, renderErr := x.renderTemplate(ctx, comp, cc.key, data)
		if renderErr != nil {
			err = renderErr
			break
		}
		if keyErr := validateStateKey(key); keyErr != nil {
			err = fmt.Errorf("workflow: state condition: %w", keyErr)
			break
		}
		fullKey := StateKey(cond.Scope, x.cfg.Account, ev.Chat.ID, key)
		store := x.cfg.Store
		if dry {
			store = x.preview
		}
		raw, getErr := store.Get(ctx, DefaultNamespace, fullKey)
		exists := getErr == nil
		if getErr != nil && !errors.Is(getErr, state.ErrNotFound) {
			err = getErr
			break
		}
		result = true
		if cond.Exists != nil && exists != *cond.Exists {
			result = false
		}
		if result && cc.equals != nil {
			expected, renderErr := x.renderTemplate(ctx, comp, cc.equals, data)
			if renderErr != nil {
				err = renderErr
				break
			}
			result = exists && string(raw) == expected
		}
		if result && cc.notEquals != nil {
			expected, renderErr := x.renderTemplate(ctx, comp, cc.notEquals, data)
			if renderErr != nil {
				err = renderErr
				break
			}
			result = !exists || string(raw) != expected
		}
	case ConditionTime:
		now := x.now().UTC()
		minute := now.Hour()*60 + now.Minute()
		after, before := cc.afterMin, cc.beforeMin
		if after >= 0 && before >= 0 {
			if after <= before {
				result = minute >= after && minute < before
			} else {
				result = minute >= after || minute < before
			}
		} else if after >= 0 {
			result = minute >= after
		} else if before >= 0 {
			result = minute < before
		}
	case ConditionRate:
		ruleID := ""
		if cr != nil {
			ruleID = cr.rule.ID
		}
		rateKey := buildRateKey(cond.RateKey, ruleID, ev, x.cfg.Account)
		tracker := x.rate
		if dry {
			tracker = x.dryRate
		}
		allowed := tracker.allow(rateKey, cond.Limit, cc.window, x.now())
		if !allowed && !dry {
			x.incLimit("rate")
		}
		result = allowed
	case ConditionText:
		value := event.Content(ev)
		if cc.value != nil {
			rendered, renderErr := x.renderTemplate(ctx, comp, cc.value, data)
			if renderErr != nil {
				err = renderErr
				break
			}
			value = rendered
		}
		pattern := cc.pattern
		caseSensitive := true
		if cond.CaseSensitive != nil {
			caseSensitive = *cond.CaseSensitive
		}
		switch cond.Op {
		case "regex":
			if cc.regex == nil {
				err = errors.New("workflow: invalid compiled regex")
			} else {
				result = cc.regex.MatchString(value)
			}
		default:
			if !caseSensitive {
				value = strings.ToLower(value)
				pattern = strings.ToLower(pattern)
			}
			switch cond.Op {
			case "equals":
				result = value == pattern
			case "not_equals":
				result = value != pattern
			case "contains":
				result = strings.Contains(value, pattern)
			case "not_contains":
				result = !strings.Contains(value, pattern)
			case "prefix":
				result = strings.HasPrefix(value, pattern)
			case "suffix":
				result = strings.HasSuffix(value, pattern)
			}
		}
	case ConditionExpression:
		if cc.expr == nil {
			err = errors.New("workflow: expression not compiled")
			break
		}
		truth, evalErr := x.evalExpressionNode(ctx, comp, cc.expr, data)
		if evalErr != nil {
			err = evalErr
			break
		}
		result = truth
	default:
		err = fmt.Errorf("workflow: unsupported condition type %q", cond.Type)
	}
	if err == nil && cond.Negate {
		result = !result
	}
	return result, err
}

func (x *Executor) evalExpressionNode(ctx context.Context, comp *compiledDocument, node exprNode, data map[string]any) (bool, error) {
	state := &evalState{limits: x.evalLimits(ctx, comp).normalize()}
	if err := state.tick(); err != nil {
		return false, err
	}
	value, err := node.eval(state, data)
	if err != nil {
		return false, err
	}
	return isTruthy(value), nil
}

func (x *Executor) renderTemplate(ctx context.Context, comp *compiledDocument, tmpl *compiledTemplate, data map[string]any) (string, error) {
	if tmpl == nil {
		return "", errors.New("workflow: template is not compiled")
	}
	return tmpl.render(data, x.evalLimits(ctx, comp))
}

func (x *Executor) authorize(ctx context.Context, ev event.Event, permissions ...string) bool {
	if len(permissions) == 0 {
		return true
	}
	if x.cfg.Engine == nil {
		return false
	}
	return x.cfg.Engine.Authorize(ctx, ev, permissions...)
}

func buildRateKey(kind, ruleID string, ev event.Event, account identity.AccountRef) string {
	switch kind {
	case "rule":
		return ruleID
	case "chat":
		return ruleID + "\x00chat:" + ev.Chat.ID
	case "user":
		return ruleID + "\x00user:" + ev.Sender.ID
	case "account":
		return ruleID + "\x00account:" + account.Key()
	default:
		return ruleID + "\x00chat_user:" + ev.Chat.ID + "\x00" + ev.Sender.ID
	}
}

// templateData 构造只含纯 map/切片/标量的模板数据；绝不包含配置秘密或可调用对象。
func (x *Executor) templateData(ev event.Event, ruleID string) map[string]any {
	now := x.now().UTC()
	chat := map[string]any{
		"id":        ev.Chat.ID,
		"name":      ev.Chat.Name,
		"parent_id": ev.Chat.ParentID,
		"is_group":  ev.Chat.IsGroup,
		"is_dm":     ev.Chat.IsDM,
		"union_id":  ev.Chat.UnionID,
	}
	sender := map[string]any{
		"id":           ev.Sender.ID,
		"display_name": ev.Sender.DisplayName,
		"group_role":   string(ev.Sender.GroupRole),
		"is_bot":       ev.Sender.IsBot,
		"is_self":      ev.Sender.IsSelf,
	}
	account := map[string]any{
		"tenant":   ev.Tenant,
		"platform": ev.Platform,
		"account":  ev.Account,
	}
	if account["tenant"] == "" {
		account["tenant"] = x.cfg.Account.Tenant
	}
	if account["platform"] == "" {
		account["platform"] = x.cfg.Account.Platform
	}
	if account["account"] == "" {
		account["account"] = x.cfg.Account.Account
	}
	root := map[string]any{
		"event": map[string]any{
			"id":          ev.ID,
			"dedup_key":   ev.DedupKey,
			"native_id":   ev.NativeID,
			"kind":        string(ev.Kind),
			"tenant":      ev.Tenant,
			"platform":    ev.Platform,
			"account":     ev.Account,
			"occurred_at": ev.OccurredAt.UTC().Format(time.RFC3339Nano),
			"received_at": ev.ReceivedAt.UTC().Format(time.RFC3339Nano),
			"chat":        chat,
			"sender":      sender,
			"content":     event.Content(ev),
		},
		"content":     event.Content(ev),
		"kind":        string(ev.Kind),
		"platform":    ev.Platform,
		"chat":        chat,
		"user":        sender,
		"sender":      sender,
		"account":     account,
		"account_key": identity.AccountRef{Tenant: fmt.Sprint(account["tenant"]), Platform: fmt.Sprint(account["platform"]), Account: fmt.Sprint(account["account"])}.Key(),
		"rule":        map[string]any{"id": ruleID},
		"now":         now.Format(time.RFC3339Nano),
		"now_unix":    now.Unix(),
		"command":     "",
		"args":        []string{},
	}
	if parsed, ok := command.Parse(event.Content(ev), "/"); ok {
		root["command"] = parsed.Name
		args := make([]string, len(parsed.Args))
		copy(args, parsed.Args)
		root["args"] = args
	}
	return root
}

func (x *Executor) recordLimit(comp *compiledDocument, ruleID, kind string) {
	if x.dryRunFor(comp) {
		x.incLimit(kind)
		return
	}
	x.incLimit(kind)
	if x.cfg.Audit != nil {
		x.cfg.Audit(plugin.AuditRecord{
			Action:  "workflow.limit",
			Content: "",
			Meta: map[string]any{
				"rule_id": ruleID,
				"kind":    kind,
				"status":  "limit",
			},
		})
	}
}

func (x *Executor) auditRule(comp *compiledDocument, ruleID, trigger, status, errText string, ev event.Event) {
	if x.cfg.Audit == nil {
		return
	}
	meta := map[string]any{
		"rule_id": ruleID,
		"trigger": trigger,
		"status":  status,
	}
	if errText != "" {
		meta["error"] = comp.redactor.Redact(errText)
	}
	x.cfg.Audit(plugin.AuditRecord{
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  "workflow.rule",
		Content: "",
		Meta:    meta,
	})
}

func (x *Executor) auditAction(comp *compiledDocument, ruleID string, index int, actionType, status, errText string, ev event.Event) {
	if x.cfg.Audit == nil {
		return
	}
	meta := map[string]any{
		"rule_id":      ruleID,
		"action_type":  actionType,
		"action_index": index,
		"status":       status,
	}
	if errText != "" {
		meta["error"] = comp.redactor.Redact(errText)
	}
	x.cfg.Audit(plugin.AuditRecord{
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  "workflow.action",
		Content: "",
		Meta:    meta,
	})
}

func (x *Executor) addDeadLetter(comp *compiledDocument, rec DeadLetter) {
	x.deadMu.Lock()
	defer x.deadMu.Unlock()
	limit := x.deadLimit
	if limit <= 0 {
		limit = DefaultLimits().DeadLetterLimit
	}
	if len(x.dead) >= limit {
		copy(x.dead, x.dead[len(x.dead)-limit+1:])
		x.dead = x.dead[:limit-1]
	}
	x.dead = append(x.dead, rec)
	x.statsMu.Lock()
	ensureStats(&x.stats)
	x.stats.DeadLetters++
	x.statsMu.Unlock()
}

// DeadLetters 返回有界死信记录副本（按发生顺序）。
func (x *Executor) DeadLetters() []DeadLetter {
	if x == nil {
		return nil
	}
	x.deadMu.Lock()
	defer x.deadMu.Unlock()
	out := append([]DeadLetter(nil), x.dead...)
	return out
}

// Stats 返回统计快照。
func (x *Executor) Stats() Stats {
	if x == nil {
		return emptyStats()
	}
	x.statsMu.Lock()
	defer x.statsMu.Unlock()
	return copyStats(x.stats)
}

func emptyStats() Stats {
	return Stats{
		Runs:     map[string]int64{},
		Failures: map[string]int64{},
		Timeouts: map[string]int64{},
		Limits:   map[string]int64{},
		Actions:  map[string]int64{},
		Denied:   map[string]int64{},
	}
}

func ensureStats(s *Stats) {
	if s.Runs == nil {
		s.Runs = map[string]int64{}
	}
	if s.Failures == nil {
		s.Failures = map[string]int64{}
	}
	if s.Timeouts == nil {
		s.Timeouts = map[string]int64{}
	}
	if s.Limits == nil {
		s.Limits = map[string]int64{}
	}
	if s.Actions == nil {
		s.Actions = map[string]int64{}
	}
	if s.Denied == nil {
		s.Denied = map[string]int64{}
	}
}

func copyStats(in Stats) Stats {
	out := emptyStats()
	maps.Copy(out.Runs, in.Runs)
	maps.Copy(out.Failures, in.Failures)
	maps.Copy(out.Timeouts, in.Timeouts)
	maps.Copy(out.Limits, in.Limits)
	maps.Copy(out.Actions, in.Actions)
	maps.Copy(out.Denied, in.Denied)
	out.DeadLetters = in.DeadLetters
	out.Planned = in.Planned
	out.Executed = in.Executed
	return out
}

func (x *Executor) incRun(ruleID string) {
	x.statsMu.Lock()
	ensureStats(&x.stats)
	x.stats.Runs[ruleID]++
	x.statsMu.Unlock()
}

func (x *Executor) incFailure(ruleID string) {
	x.statsMu.Lock()
	ensureStats(&x.stats)
	x.stats.Failures[ruleID]++
	x.statsMu.Unlock()
}

func (x *Executor) incDenied(ruleID string) {
	x.statsMu.Lock()
	ensureStats(&x.stats)
	x.stats.Failures[ruleID]++
	x.stats.Denied[ruleID]++
	x.statsMu.Unlock()
}

func (x *Executor) incTimeout(ruleID string) {
	x.statsMu.Lock()
	ensureStats(&x.stats)
	x.stats.Failures[ruleID]++
	x.stats.Timeouts[ruleID]++
	x.statsMu.Unlock()
}

func (x *Executor) incAction(actionType string, executed bool) {
	x.statsMu.Lock()
	ensureStats(&x.stats)
	x.stats.Actions[actionType]++
	if executed {
		x.stats.Executed++
	}
	x.statsMu.Unlock()
}

func (x *Executor) incLimit(kind string) {
	x.statsMu.Lock()
	ensureStats(&x.stats)
	x.stats.Limits[kind]++
	x.statsMu.Unlock()
}

func (x *Executor) incPlanned() {
	x.statsMu.Lock()
	ensureStats(&x.stats)
	x.stats.Planned++
	x.statsMu.Unlock()
}

type actionBudget struct {
	remaining int
}

func (b *actionBudget) take() bool {
	if b == nil {
		return true
	}
	if b.remaining <= 0 {
		return false
	}
	b.remaining--
	return true
}

// semaphore 是可动态调整容量的确定性计数信号量。
type semaphore struct {
	mu     sync.Mutex
	active int
	limit  int
	notify chan struct{}
}

func newSemaphore(limit int) *semaphore {
	if limit <= 0 {
		limit = 1
	}
	return &semaphore{limit: limit, notify: make(chan struct{})}
}

func (s *semaphore) setLimit(limit int) {
	if limit <= 0 {
		limit = 1
	}
	s.mu.Lock()
	s.limit = limit
	s.broadcastLocked()
	s.mu.Unlock()
}

func (s *semaphore) broadcastLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *semaphore) acquire(ctx context.Context, onWait func()) (bool, error) {
	waited := false
	for {
		if err := ctx.Err(); err != nil {
			return waited, err
		}
		s.mu.Lock()
		if s.active < s.limit {
			s.active++
			s.mu.Unlock()
			return waited, nil
		}
		ch := s.notify
		s.mu.Unlock()
		if !waited {
			waited = true
			if onWait != nil {
				onWait()
			}
		}
		select {
		case <-ctx.Done():
			return waited, ctx.Err()
		case <-ch:
		}
	}
}

func (s *semaphore) release() {
	s.mu.Lock()
	if s.active > 0 {
		s.active--
	}
	s.broadcastLocked()
	s.mu.Unlock()
}

// ruleOutcome 是单个规则执行结果。
type ruleOutcome struct {
	status    string
	errText   string
	stopEvent bool
}

// runRule 在并发/超时/动作预算约束下执行一条规则；失败不会返回给 engine。
func (x *Executor) runRule(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, ev event.Event, stack []string, budget *actionBudget, redactor *Redactor, dry bool) bool {
	limits := comp.doc.Limits
	data := x.templateData(ev, cr.rule.ID)
	passed, condPlans, condErrs := x.evaluateConditions(ctx, c, comp, cr, ev, dry, data)
	if dry {
		plan := PlanRecord{
			Schema: PlanSchema, EventID: ev.ID, DedupKey: ev.DedupKey,
			EventKind: string(ev.Kind), RuleID: cr.rule.ID, RuleOrder: cr.order,
			Priority: cr.rule.Priority, Trigger: cr.trigger.kind, Matched: true,
			Conditions: condPlans, Status: "planned", At: x.now().UTC(),
		}
		for _, err := range condErrs {
			x.recordPlanError(&plan, err, redactor)
		}
		if !passed {
			if len(condErrs) > 0 {
				plan.Status = "error"
			} else {
				plan.Status = "skipped"
			}
			x.appendPlan(plan)
			return false
		}
		return x.planRuleWithContext(ctx, c, comp, cr, ev, budget, &plan, data)
	}
	if !passed {
		for _, err := range condErrs {
			x.cfg.Logger.Warn("workflow: condition error", "rule", cr.rule.ID, "error", redactor.ErrorText(err))
		}
		return false
	}
	eventKey := x.eventKey(ev)
	claimToken, claimed := x.claimEventRule(cr.rule.ID, eventKey, limits.DedupTTL)
	if !claimed {
		return false
	}
	waited, err := x.sem.acquire(ctx, func() {
		x.incLimit("concurrency")
		if x.cfg.OnConcurrencyWait != nil {
			x.cfg.OnConcurrencyWait()
		}
	})
	if err != nil {
		x.releaseEventRule(cr.rule.ID, eventKey, claimToken)
		return true
	}
	_ = waited
	x.incRun(cr.rule.ID)
	ruleCtx, cancel := context.WithCancel(ctx)
	var timedOut atomic.Bool
	resultCh := make(chan ruleOutcome, 1)
	ruleCtxWithStack := withWorkflowDepth(ruleCtx, workflowDepth(ctx)+1, append(stack, cr.rule.ID))
	x.wg.Go(func() {
		defer x.sem.release()
		outcome := x.executeRuleActions(ruleCtxWithStack, c, comp, cr, ev, budget, redactor, &timedOut)
		resultCh <- outcome
	})
	timer := x.newDeadlineTimer(limits.RuleTimeout)
	var outcome ruleOutcome
	select {
	case outcome = <-resultCh:
		timer.stop()
		cancel()
	case <-timer.ch:
		timer.stop()
		timedOut.Store(true)
		cancel()
		x.incTimeout(cr.rule.ID)
		x.auditRule(comp, cr.rule.ID, cr.trigger.kind, "timeout", "rule timeout exceeded", ev)
		return true
	case <-ctx.Done():
		timer.stop()
		cancel()
		return true
	}
	if timedOut.Load() {
		x.incTimeout(cr.rule.ID)
		x.auditRule(comp, cr.rule.ID, cr.trigger.kind, "timeout", "rule timeout exceeded", ev)
		return true
	}
	status := outcome.status
	if status == "" {
		status = "ok"
	}
	x.auditRule(comp, cr.rule.ID, cr.trigger.kind, status, outcome.errText, ev)
	return outcome.stopEvent
}

func (x *Executor) executeRuleActions(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, ev event.Event, budget *actionBudget, redactor *Redactor, timedOut *atomic.Bool) ruleOutcome {
	data := x.templateData(ev, cr.rule.ID)
	outcome := ruleOutcome{status: "ok"}
	for i := range cr.actions {
		if ctx.Err() != nil {
			if timedOut != nil && timedOut.Load() {
				outcome.status = "timeout"
			} else {
				outcome.status = "canceled"
			}
			return outcome
		}
		if !budget.take() {
			x.incLimit("actions_per_event")
			x.auditAction(comp, cr.rule.ID, i, cr.actions[i].action.Type, "limit", "max actions per event exceeded", ev)
			outcome.status = "limit"
			outcome.errText = "max actions per event exceeded"
			outcome.stopEvent = true
			return outcome
		}
		ca := &cr.actions[i]
		x.incAction(ca.action.Type, true)
		status, err := x.doAction(ctx, c, comp, cr, ca, i, ev, data, false)
		if err != nil {
			errText := redactor.ErrorText(err)
			x.auditAction(comp, cr.rule.ID, i, ca.action.Type, status, errText, ev)
			switch status {
			case "denied":
				x.incDenied(cr.rule.ID)
			case "timeout":
				x.incTimeout(cr.rule.ID)
			default:
				x.incFailure(cr.rule.ID)
			}
			if comp.doc.DeadLetter && status != "denied" {
				x.addDeadLetter(comp, DeadLetter{
					Time: x.now().UTC(), RuleID: cr.rule.ID, ActionType: ca.action.Type,
					Index: i, EventID: ev.ID, DedupKey: ev.DedupKey, Status: status,
					Error: errText,
				})
			}
			if outcome.status == "ok" {
				outcome.status = status
				if outcome.status == "" {
					outcome.status = "error"
				}
				outcome.errText = errText
			}
			if timedOut != nil && timedOut.Load() {
				outcome.status = "timeout"
				return outcome
			}
			if ca.action.OnError == OnErrorStop {
				return outcome
			}
			continue
		}
		x.auditAction(comp, cr.rule.ID, i, ca.action.Type, status, "", ev)
	}
	return outcome
}

// planRule 是 dry-run 路径入口：跳过执行去重并构造计划记录。
func (x *Executor) planRule(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, ev event.Event, budget *actionBudget, stack []string) bool {
	data := x.templateData(ev, cr.rule.ID)
	plan := PlanRecord{
		Schema: PlanSchema, EventID: ev.ID, DedupKey: ev.DedupKey,
		EventKind: string(ev.Kind), RuleID: cr.rule.ID, RuleOrder: cr.order,
		Priority: cr.rule.Priority, Trigger: cr.trigger.kind, Matched: true,
		Status: "planned", At: x.now().UTC(),
	}
	passed, condPlans, condErrs := x.evaluateConditions(ctx, c, comp, cr, ev, true, data)
	plan.Conditions = condPlans
	for _, err := range condErrs {
		x.recordPlanError(&plan, err, comp.redactor)
	}
	if !passed {
		if len(condErrs) > 0 {
			plan.Status = "error"
		} else {
			plan.Status = "skipped"
		}
		x.appendPlan(plan)
		return false
	}
	eventKey := x.eventKey(ev)
	if _, claimed := x.claimEventRule(cr.rule.ID, eventKey, comp.doc.Limits.DedupTTL); !claimed {
		plan.Status = "skipped"
		plan.Errors = append(plan.Errors, "duplicate event suppressed by dedup")
		x.appendPlan(plan)
		return false
	}
	return x.planRuleWithContext(ctx, c, comp, cr, ev, budget, &plan, data)
}

func (x *Executor) planRuleWithContext(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, ev event.Event, budget *actionBudget, plan *PlanRecord, data map[string]any) bool {
	redactor := comp.redactor
	mark := x.preview.Mark()
	stop := false
	statusPriority := 0
	for i := range cr.actions {
		if !budget.take() {
			x.incLimit("actions_per_event")
			action := PlannedAction{Index: i, Type: cr.actions[i].action.Type, Status: "limit", Error: "max actions per event exceeded"}
			plan.Actions = append(plan.Actions, action)
			plan.Status = "limited"
			stop = true
			break
		}
		ca := &cr.actions[i]
		x.incPlanned()
		planned := x.planAction(ctx, c, comp, cr, ca, i, ev, data)
		plan.Actions = append(plan.Actions, planned)
		if planned.Status == "denied" && statusPriority < 1 {
			statusPriority = 1
			plan.Status = "denied"
		}
		if (planned.Status == "invalid" || planned.Status == "error") && statusPriority < 2 {
			statusPriority = 2
			plan.Status = "error"
		}
		if planned.Status == "limit" {
			plan.Status = "limited"
			stop = true
		}
		if planned.Error != "" {
			plan.Errors = append(plan.Errors, redactor.Redact(planned.Error))
		}
	}
	for _, diff := range x.preview.DiffsFrom(mark) {
		diff.Before = truncatePreviewValue(diff.Before, redactor)
		diff.After = truncatePreviewValue(diff.After, redactor)
		plan.Diffs = append(plan.Diffs, diff)
	}
	x.appendPlan(*plan)
	return stop
}

// deadlineTimer 是真实/虚拟时钟统一的一次性定时器。
type deadlineTimer struct {
	ch   <-chan time.Time
	stop func()
}

func (x *Executor) newDeadlineTimer(d time.Duration) deadlineTimer {
	if d <= 0 {
		d = time.Millisecond
	}
	if ts, ok := x.cfg.Clock.(clock.TimerSource); ok {
		timer := ts.NewTimer(d)
		var once sync.Once
		return deadlineTimer{
			ch: timer.Chan(),
			stop: func() {
				once.Do(func() { timer.Stop() })
			},
		}
	}
	timer := time.NewTimer(d)
	return deadlineTimer{
		ch: timer.C,
		stop: func() {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		},
	}
}

// contextWithTimeout 返回绑定真实/虚拟定时器的可取消 context 与清理函数。
func (x *Executor) contextWithTimeout(ctx context.Context, d time.Duration) (context.Context, func()) {
	cctx, cancel := context.WithCancel(ctx)
	if d <= 0 {
		return cctx, cancel
	}
	var once sync.Once
	cleanupFn := func() {
		once.Do(cancel)
	}
	if ts, ok := x.cfg.Clock.(clock.TimerSource); ok {
		timer := ts.NewTimer(d)
		done := make(chan struct{})
		go func() {
			select {
			case <-timer.Chan():
				cancel()
			case <-done:
			case <-cctx.Done():
			}
		}()
		return cctx, func() {
			timer.Stop()
			close(done)
			cleanupFn()
		}
	}
	timer := time.AfterFunc(d, cancel)
	return cctx, func() {
		timer.Stop()
		cleanupFn()
	}
}

func (x *Executor) scopeContext(ctx context.Context, ev event.Event, ruleID string) context.Context {
	return WithScope(ctx, Scope{
		Account: x.cfg.Account,
		ChatID:  ev.Chat.ID,
		UserID:  ev.Sender.ID,
		EventID: ev.ID,
		RuleID:  ruleID,
	})
}

func deterministicDigest(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		var sep [8]byte
		n := len(part)
		for i := range 8 {
			sep[i] = byte(n >> (8 * i))
		}
		h.Write(sep[:])
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func commandDisplay(args []string) string {
	return strings.Join(args, " ")
}

func truncateText(text string, max int) string {
	if max <= 0 || utf8.RuneCountInString(text) <= max {
		return text
	}
	runes := []rune(text)
	return string(runes[:max]) + "…"
}

var errUnsafeURL = errors.New("workflow: unsafe url")

func parseHTTPURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 2048 || strings.ContainsAny(trimmed, "\r\n\x00\t") {
		return "", fmt.Errorf("%w: invalid url", errUnsafeURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid url", errUnsafeURL)
	}
	if u.Scheme == "" || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("%w: url requires scheme/host and no credentials", errUnsafeURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !httpguard.IsLoopbackHost(u.Hostname()) {
			return "", fmt.Errorf("%w: http is only allowed for loopback hosts", errUnsafeURL)
		}
	default:
		return "", fmt.Errorf("%w: unsupported url scheme", errUnsafeURL)
	}
	// 报告只保留 scheme://host/path，避免查询参数中的临时凭据进入报告。
	safe := strings.ToLower(u.Scheme) + "://" + u.Host + u.EscapedPath()
	return safe, nil
}
