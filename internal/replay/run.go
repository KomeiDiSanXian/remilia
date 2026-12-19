package replay

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/cassette"
	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/workflow"
)

// Options 是一次离线回放的输入。
type Options struct {
	// Config/Account 必须与生产使用同一份配置。
	Config  *app.Config
	Account app.AccountConfig
	// From/To 是历史窗口；零值表示不设边界。
	From time.Time
	To   time.Time
	// Limit > 0 时只回放排序后的前 N 条（最早的 N 条）。
	Limit int
	// Deps 是插件注册表等节点级依赖。
	Deps app.Deps
	// State/Codec 可选覆盖；默认使用进程内 memory state 与账号平台 Codec。
	State state.Store
	Codec transport.Codec
	// Historian 可选覆盖历史源（测试/自定义归档）；nil 时按 spool 配置打开。
	Historian spool.Historian
	// DistributionVersion/FrameworkVersion 写入报告元数据（#345）。
	DistributionVersion string
	FrameworkVersion    string
	// Now 用于报告时间戳；默认 time.Now（测试可注入）。确定性模式忽略。
	Now func() time.Time
	// Deterministic 启用 #441 确定性模式：固定种子随机/ID、虚拟时钟、归一化
	// 报告时间与顺序敏感元数据（generated_at=虚拟时间，duration/latency=0）。
	Deterministic bool
	// Seed 是确定性模式的随机/ID 种子（显式声明在报告 determinism.seed）。
	Seed uint64
	// VirtualStart/VirtualEnd 是虚拟时钟起止时间；零值分别回落到 From/To
	// 或 Unix epoch/最后一个事件时间。
	VirtualStart time.Time
	VirtualEnd   time.Time
	// Cassette 可选外部调用录制/回放管理器；确定性模式下为 nil 时会安装
	// reject guard，阻止网络并在报告中列出未录制调用。
	Cassette *cassette.Manager
}

// mutableClock 是回放期间可逐条推进的时钟（兼容旧回放路径）。
type mutableClock struct {
	mu sync.RWMutex
	at time.Time
}

func (c *mutableClock) Set(t time.Time) {
	c.mu.Lock()
	c.at = t
	c.mu.Unlock()
}

func (c *mutableClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.at
}

type deterministicScheduler struct {
	ctx      context.Context
	acct     *app.OfflineAccount
	clock    *clock.Virtual
	recorder *Recorder
	report   *Report
	nextSeq  int
	errors   []string
}

func (d *deterministicScheduler) runUntil(until time.Time) error {
	until = until.UTC()
	var lastNext time.Time
	for {
		if err := d.ctx.Err(); err != nil {
			return err
		}
		next, ok := d.acct.Scheduler.NextDue()
		if !ok {
			break
		}
		if next.Before(d.clock.Now()) {
			next = d.clock.Now()
		}
		if next.After(until) {
			break
		}
		if !lastNext.IsZero() && !next.After(lastNext) {
			return fmt.Errorf("replay: scheduler made no progress at %s", next.UTC().Format(time.RFC3339Nano))
		}
		lastNext = next
		if err := d.clock.AdvanceTo(next); err != nil {
			return err
		}
		runErr := d.acct.Scheduler.RunDue(d.ctx)
		d.collectEffects()
		if runErr != nil {
			d.errors = append(d.errors, runErr.Error())
		}
	}
	if until.After(d.clock.Now()) {
		return d.clock.AdvanceTo(until)
	}
	return nil
}

func (d *deterministicScheduler) advanceTo(t time.Time) error {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	if t.Before(d.clock.Now()) {
		// 历史顺序不是严格递增时保持虚拟时间单调，避免回拨虚拟时钟。
		t = d.clock.Now()
	}
	return d.runUntil(t)
}

func (d *deterministicScheduler) collectEffects() {
	effects := d.recorder.DrainOrphans()
	if len(effects) == 0 {
		return
	}
	at := d.clock.Now().UTC()
	for _, eff := range effects {
		d.nextSeq++
		d.report.ScheduledEffects = append(d.report.ScheduledEffects, ScheduledEffectRecord{
			Seq:    d.nextSeq,
			At:     at,
			Effect: eff,
		})
		d.report.Summary.ScheduledEffects++
	}
}

// Run 执行一次 dry-run 回放并返回报告。
//
// 它只读取 spool 历史；效果进入 Recorder，没有 source/sink/outbox，也不会
// 触碰生产状态（默认 memory state）。插件在 Setup 注册 matcher 后即开始处理，
// scheduler 默认不启动 goroutine；确定性模式下由虚拟时间按需同步推进定时任务。
func Run(ctx context.Context, opts Options) (*Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Config == nil {
		return nil, errors.New("replay: config is required")
	}
	account := opts.Account.AccountRef()
	if err := account.Validate(); err != nil {
		return nil, err
	}
	if opts.Deps.Registry == nil {
		return nil, errors.New("replay: plugin registry is required")
	}
	deterministic := opts.Deterministic
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	start := opts.From.UTC()
	if start.IsZero() {
		start = time.Unix(0, 0).UTC()
	}

	var (
		virtual      *clock.Virtual
		legacyClock  *mutableClock
		source       clock.Source
		clockAdvance func(time.Time) error
	)
	if deterministic {
		vstart := opts.VirtualStart.UTC()
		if opts.VirtualStart.IsZero() {
			vstart = start
		}
		if !opts.VirtualEnd.IsZero() && opts.VirtualEnd.UTC().Before(vstart) {
			return nil, fmt.Errorf("replay: virtual_end %s is before virtual_start %s",
				formatWindowBound(opts.VirtualEnd), formatWindowBound(vstart))
		}
		virtual = clock.NewVirtual(vstart)
		source = clock.Deterministic(opts.Seed)
		source.Clock = virtual
	} else {
		legacyClock = &mutableClock{at: start}
		source = clock.Normalize(clock.Source{Clock: clock.Func(legacyClock.Now)})
		clockAdvance = func(t time.Time) error {
			legacyClock.Set(t)
			return nil
		}
	}

	cassetteMgr := opts.Cassette
	ownedCassette := false
	if deterministic && cassetteMgr == nil {
		mgr, err := cassette.New(cassette.Options{Mode: cassette.ModeReject})
		if err != nil {
			return nil, fmt.Errorf("replay: init external guard: %w", err)
		}
		cassetteMgr = mgr
		ownedCassette = true
	}
	if ownedCassette {
		defer func() { _ = cassetteMgr.Close() }()
	}
	if cassetteMgr != nil && opts.Deps.HTTPClient == nil {
		opts.Deps.HTTPClient = cassetteMgr
	}

	recorder := NewRecorder()
	acct, err := app.BuildOffline(ctx, opts.Config, opts.Account, opts.Deps, app.OfflineOptions{
		Emitter:    recorder,
		State:      opts.State,
		Codec:      opts.Codec,
		Clock:      source.Now,
		Primitives: source,
	})
	if err != nil {
		return nil, fmt.Errorf("replay: build account: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = acct.Close(closeCtx)
	}()

	historian := opts.Historian
	closeHistory := func() error { return nil }
	if historian == nil {
		var err error
		historian, closeHistory, err = app.OpenHistorian(ctx, opts.Config, opts.Account)
		if err != nil {
			return nil, fmt.Errorf("replay: open history: %w", err)
		}
	}
	defer func() { _ = closeHistory() }()

	deliveries, err := historian.History(ctx, opts.From, opts.To)
	if err != nil {
		return nil, fmt.Errorf("replay: read history: %w", err)
	}
	if opts.Limit > 0 && len(deliveries) > opts.Limit {
		deliveries = deliveries[:opts.Limit]
	}

	report := &Report{
		Schema:              Schema,
		Account:             account,
		From:                opts.From.UTC(),
		To:                  opts.To.UTC(),
		DistributionVersion: firstNonEmpty(opts.DistributionVersion, opts.Deps.Version.Distribution),
		FrameworkVersion:    firstNonEmpty(opts.FrameworkVersion, opts.Deps.Version.Framework),
		Events:              make([]EventRecord, 0, len(deliveries)),
	}
	if deterministic {
		report.ScheduledEffects = []ScheduledEffectRecord{}
	}
	if !deterministic {
		report.GeneratedAt = now().UTC()
	}

	var drainer *deterministicScheduler
	if deterministic {
		drainer = &deterministicScheduler{
			ctx:      ctx,
			acct:     acct,
			clock:    virtual,
			recorder: recorder,
			report:   report,
		}
		clockAdvance = drainer.advanceTo
	}

	var began time.Time
	if !deterministic {
		began = time.Now()
	}
	for _, d := range deliveries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		record, err := replayOne(ctx, acct, recorder, d, deterministic, clockAdvance, source.Now)
		if err != nil {
			return nil, err
		}
		report.Events = append(report.Events, record)
		report.Summary.Events++
		report.Summary.Effects += len(record.Effects)
		if len(record.Handlers) > 0 {
			report.Summary.Matched++
		}
		if record.Error != "" {
			report.Summary.Errors++
		} else {
			report.Summary.Handled++
		}
	}

	if deterministic {
		end, err := deterministicEnd(opts, deliveries, virtual.Now())
		if err != nil {
			return nil, err
		}
		if end.Before(virtual.Now()) {
			return nil, fmt.Errorf("replay: virtual_end %s is before last processed time %s",
				formatWindowBound(end), formatWindowBound(virtual.Now()))
		}
		if err := drainer.runUntil(end); err != nil {
			return nil, err
		}
		report.GeneratedAt = virtual.Now().UTC()
		report.Determinism = &Determinism{
			Enabled:      true,
			Seed:         strconv.FormatUint(opts.Seed, 10),
			VirtualClock: true,
			VirtualStart: virtualStart(opts, start),
			VirtualEnd:   end,
			Normalized:   true,
		}
	} else {
		report.Summary.DurationMS = time.Since(began).Milliseconds()
	}

	if deterministic || opts.Cassette != nil {
		var stats cassette.Stats
		if cassetteMgr != nil {
			stats = cassetteMgr.Stats()
		}
		report.Nondeterminism = buildNondeterminism(deterministic, opts.Cassette == nil, stats, drainer, recorder)
	}
	attachWorkflowReport(acct, report)
	return report, nil
}

type workflowReporter interface {
	DryRunReport() workflow.Report
}

func attachWorkflowReport(acct *app.OfflineAccount, report *Report) {
	if acct == nil || acct.Host == nil || report == nil {
		return
	}
	inst, ok := acct.Host.Get("workflow")
	if !ok {
		return
	}
	reporter, ok := inst.(workflowReporter)
	if !ok {
		return
	}
	wf := reporter.DryRunReport()
	if wf.Rules == 0 && len(wf.Plans) == 0 && len(wf.ValidationErrors) == 0 {
		return
	}
	report.Workflow = &wf
}

func virtualStart(opts Options, fallback time.Time) time.Time {
	if !opts.VirtualStart.IsZero() {
		return opts.VirtualStart.UTC()
	}
	return fallback.UTC()
}

func deterministicEnd(opts Options, deliveries []transport.Delivery, current time.Time) (time.Time, error) {
	if !opts.VirtualEnd.IsZero() {
		return opts.VirtualEnd.UTC(), nil
	}
	if !opts.To.IsZero() {
		return opts.To.UTC(), nil
	}
	end := current
	for _, d := range deliveries {
		if d.ReceivedAt.After(end) {
			end = d.ReceivedAt
		}
	}
	return end.UTC(), nil
}

func buildNondeterminism(deterministic, noCassette bool, stats cassette.Stats, drainer *deterministicScheduler, recorder *Recorder) []NondeterminismRecord {
	var out []NondeterminismRecord
	if deterministic {
		out = append(out,
			NondeterminismRecord{
				Kind:     "platform_service",
				Boundary: "platform",
				Detail:   "offline replay does not inject platform adapters; handlers requiring platform service use degraded paths",
			},
			NondeterminismRecord{
				Kind:     "plugin_direct_syscall",
				Boundary: "time/rand/net",
				Detail:   "plugins that call time.Now, math/rand or net/http directly instead of injected primitives/clients are not virtualized",
			},
		)
		if noCassette {
			out = append(out, NondeterminismRecord{
				Kind:     "external_http",
				Boundary: "http",
				Detail:   "no cassette configured; deterministic mode blocks external HTTP calls and reports each unrecorded attempt",
			})
		}
	}
	for _, call := range stats.UnrecordedCalls {
		out = append(out, NondeterminismRecord{Kind: "unrecorded_external_call", Detail: call})
	}
	for _, call := range stats.PassthroughCalls {
		out = append(out, NondeterminismRecord{Kind: "passthrough_external_call", Detail: call})
	}
	for _, call := range stats.FallbackCalls {
		out = append(out, NondeterminismRecord{Kind: "fallback_external_call", Detail: call})
	}
	if stats.Misses > 0 {
		out = append(out, NondeterminismRecord{Kind: "cassette_misses", Count: stats.Misses})
	}
	if drainer != nil && len(drainer.errors) > 0 {
		out = append(out, NondeterminismRecord{
			Kind:   "scheduled_job_error",
			Detail: "one or more scheduled jobs returned errors during virtual time advancement",
			Count:  len(drainer.errors),
		})
	}
	if recorder != nil {
		if orphans := recorder.Orphans(); len(orphans) > 0 {
			out = append(out, NondeterminismRecord{
				Kind:   "orphan_effect",
				Detail: "effects emitted without an event context or deterministic scheduled job boundary",
				Count:  len(orphans),
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Boundary != out[j].Boundary {
			return out[i].Boundary < out[j].Boundary
		}
		return out[i].Detail < out[j].Detail
	})
	return out
}

func replayOne(ctx context.Context, acct *app.OfflineAccount, recorder *Recorder, d transport.Delivery, deterministic bool, advance func(time.Time) error, now func() time.Time) (EventRecord, error) {
	key := string(d.Receipt)
	if key == "" {
		key = fmt.Sprintf("seq:%d", d.Seq)
	}
	rec := EventRecord{
		Seq:       d.Seq,
		Receipt:   d.Receipt,
		Handlers:  []string{},
		Effects:   []EffectRecord{},
		LatencyMS: 0,
	}
	var began time.Time
	if !deterministic {
		began = time.Now()
	}
	ev, err := acct.Codec.Decode(d)
	if err != nil {
		rec.Error = "decode: " + err.Error()
		if !deterministic {
			rec.LatencyMS = time.Since(began).Milliseconds()
		}
		return rec, nil
	}
	// 与 runtime.dispatchOne 保持一致的兜底；不重新生成 ID/去重键。
	if ev.Seq == 0 {
		ev.Seq = d.Seq
	}
	if ev.DedupKey == "" {
		ev.DedupKey = string(d.Receipt)
	}
	if ev.ID == "" {
		ev.ID = string(d.Receipt)
	}
	// #231：事件时间来自入口记录，保证离线运行的 TTL/窗口判定可复现。
	if !d.ReceivedAt.IsZero() {
		ev.ReceivedAt = d.ReceivedAt
		ev.OccurredAt = d.ReceivedAt
	}
	if deterministic {
		if !ev.ReceivedAt.IsZero() {
			ev.ReceivedAt = ev.ReceivedAt.UTC()
		}
		if !ev.OccurredAt.IsZero() {
			ev.OccurredAt = ev.OccurredAt.UTC()
		}
	}
	eventAt := d.ReceivedAt
	if eventAt.IsZero() {
		eventAt = ev.ReceivedAt
	}
	if eventAt.IsZero() {
		eventAt = ev.OccurredAt
	}
	if eventAt.IsZero() {
		eventAt = now()
	}
	if advance != nil {
		if err := advance(eventAt); err != nil {
			return rec, err
		}
	}

	matches := make([]string, 0, 4)
	evCtx := engine.WithEmitter(ctx, recorder)
	evCtx = WithEvent(evCtx, key)
	evCtx = engine.WithMatchObserver(evCtx, func(info engine.MatchInfo) {
		matches = append(matches, info.MatcherID)
	})
	processErr := acct.Engine.Process(evCtx, ev)
	rec.Seq = ev.Seq
	rec.EventID = ev.ID
	rec.DedupKey = ev.DedupKey
	rec.Kind = ev.Kind
	rec.ChatID = ev.Chat.ID
	rec.UserID = ev.Sender.ID
	rec.OccurredAt = ev.OccurredAt
	rec.ReceivedAt = ev.ReceivedAt
	if deterministic {
		rec.OccurredAt = rec.OccurredAt.UTC()
		rec.ReceivedAt = rec.ReceivedAt.UTC()
	}
	rec.Handlers = uniqueStrings(matches)
	rec.Effects = recorder.Take(key)
	if processErr != nil {
		rec.Error = processErr.Error()
	}
	if !deterministic {
		rec.LatencyMS = time.Since(began).Milliseconds()
	}
	return rec, nil
}

func uniqueStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
