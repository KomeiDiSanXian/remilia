package replay

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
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
	// Now 用于报告时间戳；默认 time.Now（测试可注入）。
	Now func() time.Time
}

// mutableClock 是回放期间可逐条推进的时钟。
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

// Run 执行一次 dry-run 回放并返回报告。
//
// 它只读取 spool 历史；效果进入 Recorder，没有 source/sink/outbox，也不会
// 触碰生产状态（默认 memory state）。插件在 Setup 注册 matcher 后即开始处理，
// scheduler 不会启动；Host 标记 offline，持久化插件使用空存储并跳过保留清理。
func Run(ctx context.Context, opts Options) (*Report, error) {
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
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	start := opts.From.UTC()
	if start.IsZero() {
		start = time.Unix(0, 0).UTC()
	}
	clock := &mutableClock{at: start}
	recorder := NewRecorder()

	acct, err := app.BuildOffline(ctx, opts.Config, opts.Account, opts.Deps, app.OfflineOptions{
		Emitter: recorder,
		State:   opts.State,
		Codec:   opts.Codec,
		Clock:   clock.Now,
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
		GeneratedAt:         now().UTC(),
		DistributionVersion: firstNonEmpty(opts.DistributionVersion, opts.Deps.Version.Distribution),
		FrameworkVersion:    firstNonEmpty(opts.FrameworkVersion, opts.Deps.Version.Framework),
		Events:              make([]EventRecord, 0, len(deliveries)),
	}
	began := time.Now()
	for _, d := range deliveries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		record := replayOne(ctx, acct, clock, recorder, d)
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
	report.Summary.DurationMS = time.Since(began).Milliseconds()
	return report, nil
}

func replayOne(ctx context.Context, acct *app.OfflineAccount, clock *mutableClock, recorder *Recorder, d transport.Delivery) EventRecord {
	began := time.Now()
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
	ev, err := acct.Codec.Decode(d)
	if err != nil {
		rec.Error = "decode: " + err.Error()
		rec.LatencyMS = time.Since(began).Milliseconds()
		return rec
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
	eventAt := d.ReceivedAt
	if eventAt.IsZero() {
		eventAt = ev.ReceivedAt
	}
	if eventAt.IsZero() {
		eventAt = ev.OccurredAt
	}
	clock.Set(eventAt)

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
	rec.Handlers = uniqueStrings(matches)
	rec.Effects = recorder.Take(key)
	if processErr != nil {
		rec.Error = processErr.Error()
	}
	rec.LatencyMS = time.Since(began).Milliseconds()
	return rec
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
