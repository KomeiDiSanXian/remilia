// Package scheduler 提供 v2 的轻量定时任务（Every / After / AddCron）。
//
// 任务只在 ShouldRun 返回 true 时执行（例如持有 lease/成为 leader 的节点）。
// 同一任务不会重叠执行：上一次未完成时跳过本轮，并记录跳过次数。
//
// cron 语义：5 段标准格式（分 时 日 月 周），分钟级精度。租约不在本节点时
// 错过的 cron 调度不会在接管后补跑；Start 时也会丢弃已经过期的触发点。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
)

// 默认每个任务保留的执行历史条数。
const defaultHistoryLimit = 20

// maxRetainedRemovedJobs 是已移除/已完成任务保留的上限（#365）。
//
// 超过上限时按移除顺序回收最旧的非运行中条目，既保留最近移除任务的
// Status/History 可观测性，又避免插件 reload 或重复注册让 s.jobs 无界增长。
const maxRetainedRemovedJobs = 32

// ErrJobRunning 表示任务正在执行，本次调用被跳过（不重叠策略）。
var ErrJobRunning = errors.New("scheduler: job is already running")

// ErrJobNotFound 表示任务不存在或已移除。
var ErrJobNotFound = errors.New("scheduler: job not found")

// Option 配置 Scheduler。
type Option func(*Scheduler)

// WithShouldRun 设置执行门槛；默认始终执行。
//
// 典型用法是接入 lease：WithShouldRun(func() bool { return leaseHeld.Load() })。
// 门槛关闭期间错过的 cron 触发点会被丢弃，不会在恢复后补跑。
func WithShouldRun(fn func() bool) Option {
	return func(s *Scheduler) {
		if fn != nil {
			s.shouldRun = fn
		}
	}
}

// WithOnError 设置任务错误回调。
func WithOnError(fn func(name string, err error)) Option {
	return func(s *Scheduler) {
		if fn != nil {
			s.onError = fn
		}
	}
}

// WithClock 注入当前时间函数，主要用于测试。
func WithClock(now func() time.Time) Option {
	return func(s *Scheduler) {
		if now != nil {
			s.now = now
			s.primitives.Clock = clock.Func(now)
		}
	}
}

// WithPrimitives 注入时间/随机/ID 原语（#441）。
//
// Clock 用于到期判定；若来源同时实现 clock.TimerSource（如 *clock.Virtual），
// Start 的轮询 ticker 也改用它，便于确定性测试/回放。
func WithPrimitives(src clock.Source) Option {
	return func(s *Scheduler) {
		if src.Clock != nil {
			s.now = src.Clock.Now
			s.primitives.Clock = src.Clock
			if timerSource, ok := src.Clock.(clock.TimerSource); ok {
				s.newTicker = func(d time.Duration) (<-chan time.Time, func()) {
					ticker := timerSource.NewTicker(d)
					return ticker.Chan(), ticker.Stop
				}
			}
		}
		if src.Random != nil {
			s.primitives.Random = src.Random
		}
		if src.IDGenerator != nil {
			s.primitives.IDGenerator = src.IDGenerator
		}
	}
}

// WithTimeSource 注入时钟与 ticker 来源（通常是 *clock.Virtual）。
func WithTimeSource(src clock.TimerSource) Option {
	return func(s *Scheduler) {
		if src == nil {
			return
		}
		s.now = src.Now
		s.primitives.Clock = src
		s.newTicker = func(d time.Duration) (<-chan time.Time, func()) {
			ticker := src.NewTicker(d)
			return ticker.Chan(), ticker.Stop
		}
	}
}

// WithHistoryLimit 设置每个任务保留的执行历史条数；n <= 0 时使用默认值 20。
func WithHistoryLimit(n int) Option {
	return func(s *Scheduler) {
		if n > 0 {
			s.historyLimit = n
		}
	}
}

// withTickSource replaces the Start loop ticker source; test-only seam.
func withTickSource(fn func(time.Duration) (<-chan time.Time, func())) Option {
	return func(s *Scheduler) {
		if fn != nil {
			s.newTicker = fn
		}
	}
}

// withAfterTick is a test observation hook called after each runDue pass.
func withAfterTick(fn func()) Option {
	return func(s *Scheduler) {
		s.afterTick = fn
	}
}

// RunRecord 是一次任务执行记录。
type RunRecord struct {
	Name      string        `json:"name"`
	Start     time.Time     `json:"start"`
	End       time.Time     `json:"end"`
	Scheduled time.Time     `json:"scheduled_at,omitzero"`
	Duration  time.Duration `json:"duration"`
	Success   bool          `json:"success"`
	Skipped   bool          `json:"skipped,omitempty"`
	Error     string        `json:"error,omitempty"`
}

// JobStatus 是任务状态快照。
type JobStatus struct {
	Next         time.Time     `json:"next"`
	LastStart    time.Time     `json:"last_start"`
	LastEnd      time.Time     `json:"last_end"`
	Name         string        `json:"name"`
	Kind         string        `json:"kind"` // every / after / cron
	Schedule     string        `json:"schedule,omitempty"`
	Timezone     string        `json:"timezone,omitempty"`
	MissedPolicy MissedPolicy  `json:"missed_policy,omitempty"`
	LastError    string        `json:"last_error,omitempty"`
	Jitter       time.Duration `json:"jitter,omitempty"`
	Interval     time.Duration `json:"interval,omitempty"`
	LastDuration time.Duration `json:"last_duration"`
	Runs         int64         `json:"runs"`
	Failures     int64         `json:"failures"`
	Skips        int64         `json:"skips"`
	Singleton    bool          `json:"singleton,omitempty"`
	Running      bool          `json:"running"`
	Removed      bool          `json:"removed"`
	Canceled     bool          `json:"canceled"`
	HasRun       bool          `json:"has_run"`
	LastSuccess  bool          `json:"last_success"`
}

type job struct {
	next         time.Time
	lastStart    time.Time
	lastEnd      time.Time
	schedule     *Cron
	fn           func(context.Context) error
	name         string
	scheduleExpr string
	missedPolicy MissedPolicy
	lastError    string
	persistedRaw []byte
	// pending 保存已规划但尚未成功提交的触发点（#704）。部分 backfill 中止后
	// 仅重试这些触发点，保留 #688 的选择结果并避免重跑已提交触发点。
	pending      []time.Time
	history      []RunRecord
	interval     time.Duration
	removedSeq   uint64
	maxBackfill  int
	runs         int64
	failures     int64
	skips        int64
	lastDuration time.Duration
	once         bool
	running      bool
	removed      bool
	canceled     bool
	skipMarked   bool
	orphan       bool
	// reactivated 表示该任务以终态（canceled/removed）持久记录重新注册，
	// 本地已激活但尚未把 active 记录写回共享状态（非 owner 预准备阶段）。
	reactivated  bool
	singleton    bool
	recoveredDue bool
	// finalizePending 表示所有触发点均已提交，仅剩推进/移除持久化未完成（#704）。
	// 重试时只执行 finalize，不再重跑 handler。
	finalizePending bool
	hasRun          bool
	lastSuccess     bool
}

// Scheduler 是单进程定时器。
type Scheduler struct {
	mu         sync.Mutex
	jobs       []*job
	started    bool
	stopDone   chan struct{}
	cancel     context.CancelFunc
	loopWG     sync.WaitGroup
	jobsWG     sync.WaitGroup
	shouldRun  func() bool
	onError    func(string, error)
	now        func() time.Time
	newTicker  func(time.Duration) (<-chan time.Time, func())
	afterTick  func()
	primitives clock.Source

	historyLimit int
	removeSeq    uint64

	// ticker 由调度循环按当前活动任务计算出的周期维护（#613）：Start 同步创建，
	// 注册/移除/完成任务导致周期变化时在 s.mu 下重建并通知循环切换 channel。
	tickerCh      <-chan time.Time
	tickerStop    func()
	tickerPeriod  time.Duration
	tickerChanged chan struct{}

	dur     *durableState
	metrics schedulerMetrics
}

func defaultTickerSource(d time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(d)
	return ticker.C, ticker.Stop
}

// New 创建 Scheduler。
func New(opts ...Option) *Scheduler {
	primitives := clock.Normalize(clock.Source{})
	s := &Scheduler{
		shouldRun:     func() bool { return true },
		onError:       func(string, error) {},
		now:           primitives.Clock.Now,
		newTicker:     defaultTickerSource,
		primitives:    primitives,
		historyLimit:  defaultHistoryLimit,
		tickerChanged: make(chan struct{}, 1),
		dur:           newDurableState(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Every 注册周期任务；interval 必须 > 0。
func (s *Scheduler) Every(name string, interval time.Duration, fn func(context.Context) error) error {
	return s.add(name, interval, false, fn)
}

// After 注册一次性任务。
func (s *Scheduler) After(name string, delay time.Duration, fn func(context.Context) error) error {
	return s.add(name, delay, true, fn)
}

// AddCron 注册 5 段/6 段 cron 或命名描述符任务。
//
// 表达式非法或永远不会触发时返回错误。默认按全局 missed policy 处理错过触发点；
// 向后兼容的纯内存默认行为仍不补跑：任务正在执行或 ShouldRun 关闭时跳过。
func (s *Scheduler) AddCron(name, expr string, fn func(context.Context) error) error {
	return s.AddCronWithOptions(name, expr, CronJobOptions{}, fn)
}

// CronJobOptions 是单个 cron 任务的扩展配置（#431）。
type CronJobOptions struct {
	CronOptions
	Singleton    bool
	MissedPolicy MissedPolicy
	MaxBackfill  int
}

// AddCronWithOptions 注册带时区/jitter/singleton/错过策略的 cron 任务。
func (s *Scheduler) AddCronWithOptions(name, expr string, opts CronJobOptions, fn func(context.Context) error) error {
	if name == "" {
		return errors.New("scheduler: job name is required")
	}
	if fn == nil {
		return fmt.Errorf("scheduler: job %s: fn is required", name)
	}
	merged := s.mergeCronOptions(opts.CronOptions)
	schedule, err := ParseCronWithOptions(expr, merged)
	if err != nil {
		return fmt.Errorf("scheduler: job %s: %w", name, err)
	}
	next := schedule.Next(s.now())
	if next.IsZero() {
		return fmt.Errorf("scheduler: job %s: cron %q never fires within %d years", name, expr, cronHorizonYears)
	}
	persisted, raw, loadErr := s.loadPersistedJob(name)
	if loadErr != nil {
		// 损坏/未来版本记录 fail closed：拒绝覆盖并保留原始字节。
		return fmt.Errorf("scheduler: job %s: %w", name, loadErr)
	}
	missedPolicy, err := ParseMissedPolicy(string(opts.MissedPolicy))
	if err != nil {
		return fmt.Errorf("scheduler: job %s: %w", name, err)
	}
	if opts.MissedPolicy == "" {
		missedPolicy = s.dur.missedPolicy
	}
	maxBackfill := opts.MaxBackfill
	if maxBackfill <= 0 {
		maxBackfill = s.dur.maxBackfill
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasJobLocked(name) {
		return fmt.Errorf("scheduler: job %s already registered", name)
	}
	s.removeOrphanLocked(name)
	j := &job{
		name:         name,
		schedule:     schedule,
		scheduleExpr: schedule.Expression(),
		next:         next,
		fn:           fn,
		singleton:    opts.Singleton,
		missedPolicy: missedPolicy,
		maxBackfill:  maxBackfill,
	}
	if persisted != nil {
		s.applyPersistedRegistrationLocked(j, *persisted, raw)
	}
	s.jobs = append(s.jobs, j)
	s.metrics.scheduled.Add(1)
	if s.durableEnabled() {
		if err := s.persistRegistrationLocked(j, persisted != nil); err != nil {
			s.jobs = s.jobs[:len(s.jobs)-1]
			s.reportPersistError(err)
			return err
		}
		if s.dur.loaded && persisted == nil {
			s.cleanupRetentionLocked()
		}
	}
	s.updateTickerLocked()
	return nil
}

func (s *Scheduler) mergeCronOptions(opts CronOptions) CronOptions {
	if s.dur == nil {
		return opts
	}
	if opts.Timezone == "" {
		opts.Timezone = s.dur.cronDefaults.Timezone
	}
	if opts.Jitter == 0 {
		opts.Jitter = s.dur.cronDefaults.Jitter
	}
	if opts.JitterSeed == 0 {
		opts.JitterSeed = s.dur.cronDefaults.JitterSeed
	}
	return opts
}

func (s *Scheduler) removeOrphanLocked(name string) {
	kept := s.jobs[:0]
	for _, existing := range s.jobs {
		if existing.name == name && existing.orphan && existing.fn == nil {
			continue
		}
		kept = append(kept, existing)
	}
	s.jobs = kept
}

func (s *Scheduler) add(name string, interval time.Duration, once bool, fn func(context.Context) error) error {
	if name == "" {
		return errors.New("scheduler: job name is required")
	}
	if interval <= 0 {
		return fmt.Errorf("scheduler: job %s: interval must be positive", name)
	}
	if fn == nil {
		return fmt.Errorf("scheduler: job %s: fn is required", name)
	}
	persisted, raw, loadErr := s.loadPersistedJob(name)
	if loadErr != nil {
		return fmt.Errorf("scheduler: job %s: %w", name, loadErr)
	}
	next := s.now().Add(interval)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasJobLocked(name) {
		return fmt.Errorf("scheduler: job %s already registered", name)
	}
	s.removeOrphanLocked(name)
	j := &job{name: name, interval: interval, next: next, fn: fn, once: once}
	if persisted != nil {
		s.applyPersistedRegistrationLocked(j, *persisted, raw)
	}
	s.jobs = append(s.jobs, j)
	s.metrics.scheduled.Add(1)
	if s.durableEnabled() {
		if err := s.persistRegistrationLocked(j, persisted != nil); err != nil {
			s.jobs = s.jobs[:len(s.jobs)-1]
			s.reportPersistError(err)
			return err
		}
		if s.dur.loaded && persisted == nil {
			s.cleanupRetentionLocked()
		}
	}
	s.updateTickerLocked()
	return nil
}

func (s *Scheduler) hasJobLocked(name string) bool {
	for _, existing := range s.jobs {
		if existing.name == name && !existing.removed && !existing.orphan {
			return true
		}
	}
	return false
}

func (s *Scheduler) findLocked(name string) *job {
	for _, j := range s.jobs {
		if j.name == name && !j.removed {
			return j
		}
	}
	return nil
}

// findAnyLocked 优先返回同名活动任务，否则返回最近一次已移除的任务。
// Status/History 用它保留取消或一次性任务结束后的可观测性。
func (s *Scheduler) findAnyLocked(name string) *job {
	var removed *job
	for _, j := range s.jobs {
		if j.name != name {
			continue
		}
		if !j.removed {
			return j
		}
		removed = j
	}
	return removed
}

// Remove 删除任务；正在执行的任务不会被中断。
//
// 持久化模式下取消/移除会落盘，重启后在未重新注册的情况下保持终态；
// 后续以同名重新注册（Add/Every/After/AddCron*）会清除终态并按新定义激活。
func (s *Scheduler) Remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadDurableLocked()
	changed := false
	for _, j := range s.jobs {
		if j.name != name || j.removed {
			continue
		}
		changed = true
		j.canceled = true
		j.pending = nil
		j.finalizePending = false
		s.markRemovedLocked(j)
		if s.durableEnabled() {
			if owned, _, _ := s.ownedNow(); owned {
				if err := s.persistJobLocked(j, "", 0); err != nil {
					s.reportPersistError(err)
				}
			}
		}
	}
	s.compactLocked()
	if changed {
		s.updateTickerLocked()
	}
}

// RemoveByPrefix 删除名称以 prefix 开头的任务（插件 reload/disable 使用）。
//
// 终态持久化语义与 Remove 一致：显式移除不会被后台静默复活，但同一名称
// 重新注册时会清除终态并恢复调度。
func (s *Scheduler) RemoveByPrefix(prefix string) {
	if prefix == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadDurableLocked()
	changed := false
	for _, j := range s.jobs {
		if !strings.HasPrefix(j.name, prefix) || j.removed {
			continue
		}
		changed = true
		j.canceled = true
		j.pending = nil
		j.finalizePending = false
		s.markRemovedLocked(j)
		if s.durableEnabled() {
			if owned, _, _ := s.ownedNow(); owned {
				if err := s.persistJobLocked(j, "", 0); err != nil {
					s.reportPersistError(err)
				}
			}
		}
	}
	s.compactLocked()
	if changed {
		s.updateTickerLocked()
	}
}

// markRemovedLocked 把任务标记为已移除并记录移除顺序（#365）；调用方持锁。
func (s *Scheduler) markRemovedLocked(j *job) {
	if j.removed {
		return
	}
	j.removed = true
	s.removeSeq++
	j.removedSeq = s.removeSeq
}

// compactLocked 回收超过 maxRetainedRemovedJobs 的最旧非运行中已移除任务（#365）。
// 运行中的任务保留到 finish 后再参与回收，避免丢失在途状态或重复条目。
func (s *Scheduler) compactLocked() {
	candidates := make([]*job, 0)
	for _, j := range s.jobs {
		if j.removed && !j.running {
			candidates = append(candidates, j)
		}
	}
	excess := len(candidates) - maxRetainedRemovedJobs
	if excess <= 0 {
		return
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].removedSeq < candidates[j].removedSeq
	})
	drop := make(map[*job]struct{}, excess)
	for _, j := range candidates[:excess] {
		drop[j] = struct{}{}
	}
	kept := make([]*job, 0, len(s.jobs)-excess)
	for _, j := range s.jobs {
		if _, ok := drop[j]; ok {
			continue
		}
		kept = append(kept, j)
	}
	s.jobs = kept
}

// RunNow 立即执行一个已注册任务（不影响其周期），用于运维手动触发。
//
// 手动触发也遵守不重叠策略：任务正在执行时返回 ErrJobRunning。
// 手动触发不受 ShouldRun 门槛限制。
func (s *Scheduler) RunNow(ctx context.Context, name string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	s.loadDurableLocked()
	target := s.findLocked(name)
	if target == nil {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrJobNotFound, name)
	}
	if owned, _, _ := s.ownedNow(); !owned {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrNotOwner, name)
	}
	if target.fn == nil {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrJobNotFound, name)
	}
	if target.running {
		now := s.now()
		target.skips++
		s.appendHistoryLocked(target, RunRecord{
			Name:    target.name,
			Start:   now,
			End:     now,
			Skipped: true,
			Error:   ErrJobRunning.Error(),
		})
		if s.durableEnabled() {
			if err := s.persistJobLocked(target, "", 0); err != nil {
				s.reportPersistError(err)
			}
		}
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrJobRunning, name)
	}
	target.running = true
	target.skipMarked = false
	start := s.now()
	runOwner, runEpoch := "", uint64(0)
	if s.dur.ownership != nil {
		runOwner = s.dur.ownership.Owner()
		runEpoch = s.dur.ownership.Epoch()
	}
	s.mu.Unlock()

	err := runFunc(ctx, target.fn)
	commitErr := s.finish(target, start, time.Time{}, err, false, runOwner, runEpoch)
	return errors.Join(err, commitErr)
}

// Jobs 返回已注册任务名（按注册顺序）。
func (s *Scheduler) Jobs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadDurableLocked()
	out := make([]string, 0, len(s.jobs))
	for _, j := range s.jobs {
		if !j.removed && !j.orphan {
			out = append(out, j.name)
		}
	}
	return out
}

// Next 返回任务的下一次计划执行时间。
func (s *Scheduler) Next(name string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadDurableLocked()
	j := s.findLocked(name)
	if j == nil {
		return time.Time{}, false
	}
	return j.next, true
}

// Status 返回单个任务的状态快照（包括已取消/已结束的一次性任务）。
func (s *Scheduler) Status(name string) (JobStatus, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadDurableLocked()
	j := s.findAnyLocked(name)
	if j == nil {
		return JobStatus{}, false
	}
	return statusOf(j), true
}

// Statuses 返回所有任务的状态快照（按名称排序）。
func (s *Scheduler) Statuses() []JobStatus {
	s.mu.Lock()
	s.loadDurableLocked()
	out := make([]JobStatus, 0, len(s.jobs))
	for _, j := range s.jobs {
		if !j.removed && !j.orphan {
			out = append(out, statusOf(j))
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func statusOf(j *job) JobStatus {
	kind := "every"
	switch {
	case j.once:
		kind = "after"
	case j.schedule != nil:
		kind = "cron"
	}
	next := j.next
	if j.removed {
		next = time.Time{}
	}
	st := JobStatus{
		Name:         j.name,
		Kind:         kind,
		Schedule:     j.scheduleExpr,
		Singleton:    j.singleton,
		MissedPolicy: j.missedPolicy,
		Interval:     j.interval,
		Next:         next,
		Running:      j.running,
		Removed:      j.removed,
		Canceled:     j.canceled,
		HasRun:       j.hasRun,
		LastSuccess:  j.lastSuccess,
		LastStart:    j.lastStart,
		LastEnd:      j.lastEnd,
		LastDuration: j.lastDuration,
		LastError:    j.lastError,
		Runs:         j.runs,
		Failures:     j.failures,
		Skips:        j.skips,
	}
	if j.schedule != nil {
		st.Timezone = j.schedule.Timezone()
		st.Jitter = j.schedule.Jitter()
	}
	return st
}

// History 返回任务最近的执行记录（按时间正序，最多 limit 条；limit <= 0 返回全部）。
func (s *Scheduler) History(name string, limit int) ([]RunRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadDurableLocked()
	j := s.findAnyLocked(name)
	if j == nil {
		return nil, false
	}
	if len(j.history) == 0 {
		return nil, true
	}
	start := 0
	if limit > 0 && len(j.history) > limit {
		start = len(j.history) - limit
	}
	out := make([]RunRecord, len(j.history)-start)
	copy(out, j.history[start:])
	return out, true
}

// Start 启动调度循环；重复调用返回错误。
//
// 纯内存模式保持既有语义：cron 任务在启动时把过期触发点推进到当前时间之后，
// 避免停摆后补跑历史触发点。启用持久化（WithState）后保留持久化的 Next，
// 由 missed policy 在到期处理时确定性决定跳过/补跑/有限 backfill。
func (s *Scheduler) Start() error {
	now := s.now()
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("scheduler: already started")
	}
	s.loadDurableLocked()
	s.cleanupRetentionLocked()
	s.started = true
	for _, j := range s.jobs {
		if j.removed || j.orphan || j.schedule == nil {
			continue
		}
		if s.durableEnabled() {
			// 持久模式保留过期 Next 交给 missed policy；恢复时即使只错过
			// 一个触发点，skip 策略也要跳过而不是当作正常延迟触发。
			if j.next.Before(now) {
				j.recoveredDue = true
			}
			continue
		}
		if !j.next.After(now) {
			j.next = j.schedule.Next(now)
			if j.next.IsZero() {
				s.markRemovedLocked(j)
			}
		}
	}
	s.compactLocked()
	owned, _, _ := s.ownedNow()
	s.dur.lastOwned = owned
	s.dur.ownershipInit = true
	// 非 owner 预准备阶段重新注册的终态任务在取得所有权后补写 active 记录，
	// 避免共享状态仍保留旧的 canceled/removed 终态。
	if owned && s.durableEnabled() {
		for _, j := range s.jobs {
			if !j.reactivated || j.removed || j.canceled || j.fn == nil {
				continue
			}
			if err := s.persistJobLocked(j, "", 0); err != nil {
				s.reportPersistError(err)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	// 在启动循环 goroutine 之前同步创建 ticker：虚拟时钟下测试/回放调用
	// Start 后立刻 Advance 时，ticker 必须已经登记（#441）。
	period := s.tickLocked()
	ticks, stop := s.newTicker(period)
	s.tickerCh = ticks
	s.tickerStop = stop
	s.tickerPeriod = period
	select {
	case <-s.tickerChanged:
	default:
	}
	s.mu.Unlock()

	s.loopWG.Go(func() {
		for {
			s.mu.Lock()
			ticks := s.tickerCh
			s.mu.Unlock()
			if ticks == nil {
				select {
				case <-ctx.Done():
					return
				case <-s.tickerChanged:
					continue
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-s.tickerChanged:
				// 任务集合变化导致轮询周期变化；下一轮读取最新 ticker channel。
				continue
			case <-ticks:
				s.runDue(ctx)
				if s.afterTick != nil {
					s.afterTick()
				}
			}
		}
	})
	return nil
}

func (s *Scheduler) tickLocked() time.Duration {
	tick := time.Second
	for _, j := range s.jobs {
		if j.removed || j.orphan {
			continue
		}
		if j.schedule != nil {
			// cron 是分钟级/秒级调度，250ms 轮询足以保持准点且开销很小。
			if tick > 250*time.Millisecond {
				tick = 250 * time.Millisecond
			}
			continue
		}
		if d := j.interval / 4; d > 0 && d < tick {
			tick = d
		}
	}
	if tick < 10*time.Millisecond {
		tick = 10 * time.Millisecond
	}
	return tick
}

// updateTickerLocked 在调度已启动且所需轮询周期变化时重建 ticker 并唤醒循环
// 切换 channel（#613）。调用方必须持有 s.mu。
func (s *Scheduler) updateTickerLocked() {
	if !s.started {
		return
	}
	period := s.tickLocked()
	if s.tickerStop != nil && s.tickerPeriod == period {
		return
	}
	newTicks, newStop := s.newTicker(period)
	oldStop := s.tickerStop
	s.tickerCh = newTicks
	s.tickerStop = newStop
	s.tickerPeriod = period
	if oldStop != nil {
		oldStop()
	}
	select {
	case s.tickerChanged <- struct{}{}:
	default:
	}
}

func (s *Scheduler) syncOwnershipLocked() {
	s.loadDurableLocked()
	if !s.durableEnabled() {
		return
	}
	owned, _, _ := s.ownedNow()
	if !s.dur.ownershipInit {
		s.dur.ownershipInit = true
		s.dur.lastOwned = owned
		return
	}
	if owned && !s.dur.lastOwned {
		s.resyncPersistedLocked()
	}
	s.dur.lastOwned = owned
}

func (s *Scheduler) collectOccurrences(schedule *Cron, from, now time.Time, limit int) ([]time.Time, bool, time.Time) {
	if schedule == nil || from.IsZero() || from.After(now) {
		return nil, false, schedule.Next(now)
	}
	if limit <= 0 {
		limit = missedScanLimit
	}
	occ := make([]time.Time, 0, min(limit, 8))
	cur := from
	truncated := false
	for !cur.After(now) {
		if len(occ) >= limit {
			truncated = true
			break
		}
		occ = append(occ, cur)
		next := schedule.Next(cur)
		if next.IsZero() || !next.After(cur) {
			cur = time.Time{}
			break
		}
		cur = next
	}
	nextAfter := schedule.Next(now)
	if nextAfter.IsZero() && !cur.IsZero() && cur.After(now) {
		nextAfter = cur
	}
	return occ, truncated, nextAfter
}

func (s *Scheduler) maxBackfillForJob(j *job) int {
	if j != nil && j.maxBackfill > 0 {
		return j.maxBackfill
	}
	if s.dur != nil && s.dur.maxBackfill > 0 {
		return s.dur.maxBackfill
	}
	return defaultMaxBackfill
}

func reverseTimes(in []time.Time) []time.Time {
	out := make([]time.Time, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}

type missedScan struct {
	// latestRev 保存最近的 keep 个触发点，按时间倒序（[0] 为最近触发点）。
	latestRev []time.Time
	// smallRev 在不超过 missedScanLimit 的间隔内保存全部触发点（倒序），用于
	// 保持既有小间隔 backfill 语义。
	smallRev  []time.Time
	counted   int64
	truncated bool
	nextAfter time.Time
}

// scanMissedReverse 从 now 反向枚举 [from, now] 内的 cron 触发点（#688）。
//
// 计数与保留数量都有界（countLimit / keep / missedScanLimit），不会为大间隔
// 分配按错过次数增长的切片；超过 countLimit 时 truncated=true 表示 counted
// 只是下界。
func (s *Scheduler) scanMissedReverse(schedule *Cron, from, now time.Time, keep, countLimit int) missedScan {
	res := missedScan{nextAfter: schedule.Next(now)}
	if schedule == nil || from.IsZero() || from.After(now) {
		return res
	}
	if keep < 1 {
		keep = 1
	}
	if countLimit <= 0 {
		countLimit = missedCountLimit
	}
	cur := schedule.Prev(now.Add(time.Nanosecond))
	for !cur.IsZero() && !cur.Before(from) {
		if res.counted >= int64(countLimit) {
			res.truncated = true
			break
		}
		res.counted++
		if len(res.latestRev) < keep {
			res.latestRev = append(res.latestRev, cur)
		}
		if len(res.smallRev) < missedScanLimit {
			res.smallRev = append(res.smallRev, cur)
		}
		prev := schedule.Prev(cur)
		if prev.IsZero() || !prev.Before(cur) {
			break
		}
		cur = prev
	}
	return res
}

func (s *Scheduler) planDueLocked(now time.Time) []*dueTask {
	s.syncOwnershipLocked()
	gateOpen := s.shouldRun()
	owned, _, _ := s.ownedNow()
	allowed := gateOpen && owned
	policy, policyConfigured := s.effectiveMissedPolicy()
	var due []*dueTask

	persistSkip := func(j *job) {
		if s.durableEnabled() && owned {
			if err := s.persistJobLocked(j, "", 0); err != nil {
				s.reportPersistError(err)
			}
		}
	}

	for _, j := range s.jobs {
		if j.removed || j.orphan || j.fn == nil {
			continue
		}
		if j.next.After(now) {
			continue
		}
		if j.schedule != nil && !allowed {
			// 非 owner 只记录 leader skip 指标并推进本地 Next；绝不写共享状态，
			// 接管时通过 resyncPersistedLocked 重新读取持久 Next 计算 missed。
			missed := j.next
			j.next = j.schedule.Next(now)
			if j.next.IsZero() {
				s.markRemovedLocked(j)
			}
			if !owned {
				s.metrics.leaderSkips.Add(1)
				continue
			}
			j.skips++
			s.appendHistoryLocked(j, RunRecord{
				Name:    j.name,
				Start:   missed,
				End:     missed,
				Skipped: true,
				Error:   "lease gate closed; missed cron tick dropped",
			})
			persistSkip(j)
			continue
		}
		if !allowed {
			// Every/After 保持既有语义：拿到租约后允许补跑一次。
			continue
		}
		if j.running {
			if !j.skipMarked {
				j.skipMarked = true
				j.skips++
				s.appendHistoryLocked(j, RunRecord{
					Name:    j.name,
					Start:   now,
					End:     now,
					Skipped: true,
					Error:   "previous run still active; tick skipped",
				})
				persistSkip(j)
			}
			continue
		}

		missedBefore := s.metrics.missed.Load()
		planSnap := &duePlanSnapshot{
			skips:        j.skips,
			history:      append([]RunRecord(nil), j.history...),
			recoveredDue: j.recoveredDue,
		}
		var occurrences []time.Time
		finalizeOnly := false
		switch {
		case j.finalizePending:
			// 所有规划触发点都已提交，仅剩 finalize 推进/移除持久化（#704）。
			finalizeOnly = true
		case len(j.pending) > 0:
			// 部分 backfill/多触发点中止后仅重试未提交的原始规划，保留 #688 选择。
			occurrences = append([]time.Time(nil), j.pending...)
		default:
			jobPolicyConfigured := policyConfigured ||
				(j.missedPolicy != "" && (s.dur == nil || j.missedPolicy != s.dur.missedPolicy))
			if j.schedule == nil {
				occurrences = []time.Time{j.next}
			} else if !jobPolicyConfigured {
				// 纯内存默认兼容路径：到期只执行一次。
				occurrences = []time.Time{j.next}
			} else {
				// 先解析单作业覆盖策略，再决定扫描窗口/保留数量（#688）。
				policyForJob := policy
				if j.missedPolicy != "" {
					policyForJob = j.missedPolicy
				}
				switch policyForJob {
				case MissedSkip, MissedRunOnce, MissedBackfill:
				default:
					policyForJob = MissedRunOnce
				}
				from := j.next
				wasRecovered := j.recoveredDue
				j.recoveredDue = false
				maxBackfill := s.maxBackfillForJob(j)
				keep := 1
				if policyForJob == MissedBackfill && maxBackfill > keep {
					keep = maxBackfill
				}
				scan := s.scanMissedReverse(j.schedule, from, now, keep, missedCountLimit)
				if scan.counted == 0 {
					j.next = scan.nextAfter
					if j.next.IsZero() {
						s.markRemovedLocked(j)
					}
					continue
				}
				latest := scan.latestRev[0]
				if scan.counted == 1 && (!wasRecovered || policyForJob != MissedSkip) {
					occurrences = []time.Time{latest}
				} else {
					switch policyForJob {
					case MissedSkip:
						missed := scan.counted
						j.skips += missed
						s.metrics.missed.Add(uint64(missed))
						j.next = scan.nextAfter
						if j.next.IsZero() {
							s.markRemovedLocked(j)
						}
						errText := fmt.Sprintf("missed %d cron ticks skipped (policy=skip)", missed)
						if scan.truncated {
							errText = fmt.Sprintf("missed >=%d cron ticks skipped (policy=skip, truncated at %d)", missed, missedCountLimit)
						}
						s.appendHistoryLocked(j, RunRecord{
							Name:      j.name,
							Start:     from,
							End:       now,
							Scheduled: from,
							Skipped:   true,
							Error:     errText,
						})
						persistSkip(j)
						continue
					case MissedRunOnce:
						missed := scan.counted - 1
						j.skips += missed
						s.metrics.missed.Add(uint64(missed))
						occurrences = []time.Time{latest}
						if scan.truncated {
							s.appendHistoryLocked(j, RunRecord{
								Name:      j.name,
								Start:     from,
								End:       now,
								Scheduled: from,
								Skipped:   true,
								Error:     fmt.Sprintf("missed >=%d cron ticks skipped (policy=run-once, truncated at %d)", max(missed, 0), missedCountLimit),
							})
						}
					case MissedBackfill:
						var chosen []time.Time
						if scan.counted <= missedScanLimit {
							// 小间隔保持既有语义：按时间顺序执行最早的 maxBackfill 个错过触发点。
							all := reverseTimes(scan.smallRev)
							take := min(maxBackfill, len(all))
							chosen = append([]time.Time(nil), all[:take]...)
						} else {
							// 大间隔按最近优先保留，最终按时间顺序执行最近 maxBackfill 个触发点。
							chosen = reverseTimes(scan.latestRev)
						}
						missed := max(scan.counted-int64(len(chosen)), 0)
						j.skips += missed
						s.metrics.missed.Add(uint64(missed))
						occurrences = chosen
						if scan.truncated {
							s.appendHistoryLocked(j, RunRecord{
								Name:      j.name,
								Start:     from,
								End:       now,
								Scheduled: from,
								Skipped:   true,
								Error:     fmt.Sprintf("missed >=%d cron ticks skipped (policy=backfill, truncated at %d)", missed, missedCountLimit),
							})
						}
					default:
						occurrences = []time.Time{latest}
					}
				}
			}
			if len(occurrences) == 0 {
				occurrences = []time.Time{now}
			}
		}
		missedAfter := s.metrics.missed.Load()
		prevSkipMarked := j.skipMarked
		j.running = true
		j.skipMarked = false
		due = append(due, &dueTask{
			j:              j,
			occurrences:    occurrences,
			prevSkipMarked: prevSkipMarked,
			finalizeOnly:   finalizeOnly,
			planSnap:       planSnap,
			missedAdded:    missedAfter - missedBefore,
		})
	}
	s.compactLocked()
	return due
}

func (s *Scheduler) runDue(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := s.now()
	s.mu.Lock()
	due := s.planDueLocked(now)
	s.mu.Unlock()

	for _, task := range due {
		s.jobsWG.Add(1)
		go func(task *dueTask) {
			defer s.jobsWG.Done()
			s.runDueTask(ctx, task, now)
		}(task)
	}
}

func (s *Scheduler) currentRunOwner() (string, uint64) {
	if s.dur != nil && s.dur.ownership != nil {
		return s.dur.ownership.Owner(), s.dur.ownership.Epoch()
	}
	return "", 0
}

// uncommittedOccurrences 返回已 claim 但尚未成功提交的触发点（#704）。
//
// claimed 按执行顺序追加，committed 始终是 claimed 的前缀；只有尾部未提交部分
// 可以在中止时释放 claim，已提交的 claim 必须保留。
func uncommittedOccurrences(claimed, committed []time.Time) []time.Time {
	if len(claimed) <= len(committed) {
		return nil
	}
	return claimed[len(committed):]
}

// occurrenceProgress 描述一次成功提交后剩余的规划触发点（#704）。
// remaining 为空表示所有规划触发点均已提交，只需完成 finalize。
type occurrenceProgress struct {
	remaining []time.Time
}

func (s *Scheduler) runDueTask(ctx context.Context, task *dueTask, now time.Time) {
	j := task.j
	if task.finalizeOnly {
		// 触发点已在之前运行中提交，这里只重试 finalize；不得重跑 handler 或释放已提交 claim（#704）。
		runOwner, runEpoch := s.currentRunOwner()
		_ = s.finalizeScheduledTask(task, runOwner, runEpoch, true)
		return
	}
	occurrences := task.occurrences
	if len(occurrences) == 0 {
		occurrences = []time.Time{now}
	}
	var lastOwner string
	var lastEpoch uint64
	var claimedOccurrences []time.Time
	var committedOccurrences []time.Time
	committed := false
	aborted := false
	for i, occurrence := range occurrences {
		if err := ctx.Err(); err != nil {
			// 函数尚未执行：不记录失败/历史/推进/移除，保留 pending 供重试或新 owner（#689）。
			aborted = true
			break
		}
		runOwner, runEpoch := "", uint64(0)
		if s.dur.ownership != nil {
			runOwner = s.dur.ownership.Owner()
			runEpoch = s.dur.ownership.Epoch()
		}
		lastOwner, lastEpoch = runOwner, runEpoch
		if s.durableEnabled() {
			owned, owner, epoch := s.ownedNow()
			if !owned {
				s.metrics.leaderSkips.Add(1)
				aborted = true
				break
			}
			runOwner, runEpoch = owner, epoch
			lastOwner, lastEpoch = owner, epoch
			claimed, err := s.claimOccurrenceFor(ctx, j.name, occurrence, owner, epoch)
			if err != nil {
				s.reportPersistError(err)
				aborted = true
				break
			}
			if !claimed {
				continue
			}
			claimedOccurrences = append(claimedOccurrences, occurrence)
			// claim 成功后再次校验所有权，避免在抢占与执行之间失去租约仍运行 handler。
			if ownedNow, _, _ := s.ownedNow(); !ownedNow {
				s.metrics.leaderSkips.Add(1)
				aborted = true
				break
			}
		}
		start := s.now()
		runErr := runFunc(ctx, j.fn)
		if runErr != nil {
			s.onError(j.name, runErr)
		}
		progress := &occurrenceProgress{remaining: occurrences[i+1:]}
		if commitErr := s.recordOccurrence(j, start, occurrence, runErr, runOwner, runEpoch, progress); commitErr != nil {
			if errors.Is(commitErr, ErrStaleOwner) {
				aborted = true
				break
			}
			aborted = true
			break
		}
		committedOccurrences = append(committedOccurrences, occurrence)
		committed = true
	}
	if aborted || !committed {
		s.releaseClaimsFor(j.name, uncommittedOccurrences(claimedOccurrences, committedOccurrences), lastOwner, lastEpoch)
		s.abortScheduledTask(task, committed)
		return
	}
	if err := s.finalizeScheduledTask(task, lastOwner, lastEpoch, true); err != nil {
		// finalize 失败会保留已提交触发点 claim 与 finalizePending，重试只补做 finalize（#704）。
		s.releaseClaimsFor(j.name, uncommittedOccurrences(claimedOccurrences, committedOccurrences), lastOwner, lastEpoch)
	}
}

func (s *Scheduler) recordOccurrence(j *job, start, occurrence time.Time, runErr error, runOwner string, runEpoch uint64, progress *occurrenceProgress) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := snapshotJobRunLocked(j)
	end := s.now()
	j.lastStart = start
	j.lastEnd = end
	j.lastDuration = max(end.Sub(start), 0)
	j.hasRun = true
	j.runs++
	j.lastSuccess = runErr == nil
	if runErr != nil {
		j.failures++
		j.lastError = runErr.Error()
	} else {
		j.lastError = ""
	}
	errText := ""
	if runErr != nil {
		errText = runErr.Error()
	}
	s.appendHistoryLocked(j, RunRecord{
		Name:      j.name,
		Start:     start,
		End:       end,
		Scheduled: occurrence,
		Duration:  j.lastDuration,
		Success:   runErr == nil,
		Error:     errText,
	})
	if progress != nil {
		// 将已完成进度与执行历史/计数在同一次 CAS 中持久化（#704）：部分中止/重启后
		// 只保留尚未提交的原始规划触发点，避免重复执行已提交触发点。
		if len(progress.remaining) > 0 {
			j.pending = append([]time.Time(nil), progress.remaining...)
			j.finalizePending = false
			j.next = progress.remaining[0]
		} else {
			j.pending = nil
			j.finalizePending = true
		}
	}
	if s.durableEnabled() {
		if err := s.persistJobLocked(j, runOwner, runEpoch); err != nil {
			// 持久化失败时回滚内存执行记录与进度，保持内存/持久状态一致并保留 pending 重试（#689/#704）。
			restoreJobRunLocked(j, prev)
			s.reportPersistError(err)
			return err
		}
	}
	s.metrics.runs.Add(1)
	if runErr != nil {
		s.metrics.failures.Add(1)
	}
	return nil
}

type jobRunSnapshot struct {
	lastStart       time.Time
	lastEnd         time.Time
	next            time.Time
	lastError       string
	history         []RunRecord
	pending         []time.Time
	lastDuration    time.Duration
	runs            int64
	failures        int64
	removedSeq      uint64
	hasRun          bool
	lastSuccess     bool
	removed         bool
	finalizePending bool
}

func snapshotJobRunLocked(j *job) jobRunSnapshot {
	return jobRunSnapshot{
		lastStart:       j.lastStart,
		lastEnd:         j.lastEnd,
		lastDuration:    j.lastDuration,
		hasRun:          j.hasRun,
		lastSuccess:     j.lastSuccess,
		lastError:       j.lastError,
		runs:            j.runs,
		failures:        j.failures,
		history:         append([]RunRecord(nil), j.history...),
		next:            j.next,
		removed:         j.removed,
		removedSeq:      j.removedSeq,
		pending:         append([]time.Time(nil), j.pending...),
		finalizePending: j.finalizePending,
	}
}

func restoreJobRunLocked(j *job, snap jobRunSnapshot) {
	j.lastStart = snap.lastStart
	j.lastEnd = snap.lastEnd
	j.lastDuration = snap.lastDuration
	j.hasRun = snap.hasRun
	j.lastSuccess = snap.lastSuccess
	j.lastError = snap.lastError
	j.runs = snap.runs
	j.failures = snap.failures
	j.history = snap.history
	j.next = snap.next
	j.removed = snap.removed
	j.removedSeq = snap.removedSeq
	j.pending = snap.pending
	j.finalizePending = snap.finalizePending
}

// abortScheduledTask 释放未执行/未提交的到期待执行任务：恢复 running/skipMarked；
// 若本次运行尚未提交任何触发点，同时回滚规划阶段对 skips/history/missed 的修改，
// 不改变 next/removed/pending，也不持久化任何执行/移除记录（#689/#704）。
func (s *Scheduler) abortScheduledTask(task *dueTask, committed bool) {
	j := task.j
	s.mu.Lock()
	defer s.mu.Unlock()
	j.running = false
	j.skipMarked = task.prevSkipMarked
	if !committed && task.planSnap != nil {
		j.skips = task.planSnap.skips
		j.history = append([]RunRecord(nil), task.planSnap.history...)
		j.recoveredDue = task.planSnap.recoveredDue
		if task.missedAdded > 0 {
			// 规划阶段尚未有任何提交时回滚残留的 missed 指标（无符号回绕等价于减法）。
			s.metrics.missed.Add(^uint64(task.missedAdded - 1))
		}
	}
	s.compactLocked()
}

// finalizeScheduledTask 在任务实际执行且持久化成功后更新下一次计划/移除状态并持久化（#689）。
//
// scheduled=false（手动 RunNow）只释放 running 状态，永不改变 next 或一次性移除状态。
func (s *Scheduler) finalizeScheduledTask(task *dueTask, runOwner string, runEpoch uint64, scheduled bool) error {
	j := task.j
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finalizeJobLocked(j, runOwner, runEpoch, scheduled)
}

func (s *Scheduler) finalizeJobLocked(j *job, runOwner string, runEpoch uint64, scheduled bool) error {
	j.running = false
	j.skipMarked = false
	if !scheduled {
		s.compactLocked()
		return nil
	}
	prevNext := j.next
	prevRemoved := j.removed
	prevRemovedSeq := j.removedSeq
	prevPending := append([]time.Time(nil), j.pending...)
	prevFinalizePending := j.finalizePending
	j.pending = nil
	j.finalizePending = false
	base := s.now()
	if j.lastEnd.After(base) {
		base = j.lastEnd
	}
	switch {
	case j.once:
		s.markRemovedLocked(j)
	case j.schedule != nil:
		j.next = j.schedule.Next(base)
		if j.next.IsZero() {
			s.markRemovedLocked(j)
		}
	default:
		j.next = base.Add(j.interval)
	}
	if s.durableEnabled() {
		if err := s.persistJobLocked(j, runOwner, runEpoch); err != nil {
			// 推进/移除持久化失败：回滚内存计划状态并报告，保留 finalizePending 以便
			// 重试时只补做 finalize、不重跑已提交触发点（#689/#704）。
			j.next = prevNext
			j.removed = prevRemoved
			j.removedSeq = prevRemovedSeq
			j.pending = prevPending
			j.finalizePending = prevFinalizePending
			s.reportPersistError(err)
			s.compactLocked()
			return err
		}
	}
	s.compactLocked()
	s.updateTickerLocked()
	return nil
}

func (s *Scheduler) finish(j *job, start, scheduledAt time.Time, err error, scheduled bool, runOwner string, runEpoch uint64) error {
	if commitErr := s.recordOccurrence(j, start, scheduledAt, err, runOwner, runEpoch, nil); commitErr != nil {
		s.mu.Lock()
		j.running = false
		j.skipMarked = false
		s.compactLocked()
		s.mu.Unlock()
		return commitErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finalizeJobLocked(j, runOwner, runEpoch, scheduled)
}

func runFunc(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("scheduler: panic: %v", r)
		}
	}()
	return fn(ctx)
}

func (s *Scheduler) appendHistoryLocked(j *job, rec RunRecord) {
	j.history = append(j.history, rec)
	j.history = s.trimHistoryLocked(j.history)
}

// Stop 停止调度并等待在途任务结束（受 ctx 限制）。
//
// 所有调用共享同一个完成屏障：首次 Stop 超时后第二次/并发 Stop 仍等待在途
// 任务完成或调用方 ctx 截止，已经完成后重复调用立即返回 nil（#892）。
func (s *Scheduler) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if !s.started {
		done := s.stopDone
		s.mu.Unlock()
		if done == nil {
			return nil
		}
		return waitSchedulerStop(ctx, done)
	}
	s.started = false
	cancel := s.cancel
	s.cancel = nil
	stopTicker := s.tickerStop
	s.tickerStop = nil
	s.tickerCh = nil
	s.tickerPeriod = 0
	done := make(chan struct{})
	s.stopDone = done
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if stopTicker != nil {
		stopTicker()
	}
	// 先等调度循环退出（runDue 只会由该循环调用），再等待任务 goroutine，
	// 避免 WaitGroup.Add 与 Wait 并发。
	go func() {
		s.loopWG.Wait()
		s.jobsWG.Wait()
		close(done)
	}()
	return waitSchedulerStop(ctx, done)
}

// waitSchedulerStop 等待共享停止屏障完成或调用方 ctx 截止（#892）。
func waitSchedulerStop(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// NextDue 返回下一个待执行任务的计划时间。
//
// 用于确定性回放/测试按虚拟时间逐点推进；没有待执行任务或租约门关闭时返回
// false。
func (s *Scheduler) NextDue() (time.Time, bool) {
	if s == nil || !s.shouldRun() {
		return time.Time{}, false
	}
	if owned, _, _ := s.ownedNow(); !owned {
		return time.Time{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadDurableLocked()
	var earliest time.Time
	for _, j := range s.jobs {
		if j.removed || j.orphan || j.running || j.next.IsZero() {
			continue
		}
		if earliest.IsZero() || j.next.Before(earliest) {
			earliest = j.next
		}
	}
	return earliest, !earliest.IsZero()
}

// RunDue 同步执行所有已到期任务并逐个等待完成（按注册顺序，确定性）。
//
// 生产调度循环使用异步 goroutine（runDue）；本方法供确定性回放/测试按虚拟
// 时间手动推进使用：调用方先把注入时钟推进到 now，再调用 RunDue。它与生产
// 语义一致：不重叠、missed policy 确定性处理、Once 完成后移除。返回所有
// 任务错误的 join（同时仍触发 OnError）。
func (s *Scheduler) RunDue(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := s.now()
	s.mu.Lock()
	due := s.planDueLocked(now)
	s.mu.Unlock()

	var errs []error
	for _, task := range due {
		errs = append(errs, s.runDueTaskSync(ctx, task, now)...)
	}
	return errors.Join(errs...)
}

func (s *Scheduler) runDueTaskSync(ctx context.Context, task *dueTask, now time.Time) []error {
	j := task.j
	var errs []error
	if task.finalizeOnly {
		// 触发点已在之前运行中提交，这里只重试 finalize；不得重跑 handler 或释放已提交 claim（#704）。
		runOwner, runEpoch := s.currentRunOwner()
		if err := s.finalizeScheduledTask(task, runOwner, runEpoch, true); err != nil {
			errs = append(errs, err)
		}
		return errs
	}
	occurrences := task.occurrences
	if len(occurrences) == 0 {
		occurrences = []time.Time{now}
	}
	var lastOwner string
	var lastEpoch uint64
	var claimedOccurrences []time.Time
	var committedOccurrences []time.Time
	committed := false
	aborted := false
	for i, occurrence := range occurrences {
		if err := ctx.Err(); err != nil {
			// 未执行 handler：不记录失败/历史、不推进/移除，保留 pending（#689）。
			errs = append(errs, err)
			aborted = true
			break
		}
		runOwner, runEpoch := "", uint64(0)
		if s.dur.ownership != nil {
			runOwner = s.dur.ownership.Owner()
			runEpoch = s.dur.ownership.Epoch()
		}
		lastOwner, lastEpoch = runOwner, runEpoch
		if s.durableEnabled() {
			owned, owner, epoch := s.ownedNow()
			if !owned {
				s.metrics.leaderSkips.Add(1)
				aborted = true
				break
			}
			runOwner, runEpoch = owner, epoch
			lastOwner, lastEpoch = owner, epoch
			claimed, err := s.claimOccurrenceFor(ctx, j.name, occurrence, owner, epoch)
			if err != nil {
				s.reportPersistError(err)
				errs = append(errs, err)
				aborted = true
				break
			}
			if !claimed {
				continue
			}
			claimedOccurrences = append(claimedOccurrences, occurrence)
			if ownedNow, _, _ := s.ownedNow(); !ownedNow {
				s.metrics.leaderSkips.Add(1)
				aborted = true
				break
			}
		}
		start := s.now()
		err := runFunc(ctx, j.fn)
		if err != nil {
			s.onError(j.name, err)
			errs = append(errs, fmt.Errorf("scheduler: job %s: %w", j.name, err))
		}
		progress := &occurrenceProgress{remaining: occurrences[i+1:]}
		if commitErr := s.recordOccurrence(j, start, occurrence, err, runOwner, runEpoch, progress); commitErr != nil {
			errs = append(errs, commitErr)
			aborted = true
			break
		}
		committedOccurrences = append(committedOccurrences, occurrence)
		committed = true
	}
	if aborted || !committed {
		s.releaseClaimsFor(j.name, uncommittedOccurrences(claimedOccurrences, committedOccurrences), lastOwner, lastEpoch)
		s.abortScheduledTask(task, committed)
		return errs
	}
	if err := s.finalizeScheduledTask(task, lastOwner, lastEpoch, true); err != nil {
		// finalize 失败会保留已提交触发点 claim 与 finalizePending，重试只补做 finalize（#704）。
		s.releaseClaimsFor(j.name, uncommittedOccurrences(claimedOccurrences, committedOccurrences), lastOwner, lastEpoch)
		errs = append(errs, err)
	}
	return errs
}

// Names 便于测试/诊断：返回未删除任务名（稳定排序）。
func (s *Scheduler) Names() []string {
	out := s.Jobs()
	sort.Strings(out)
	return out
}
