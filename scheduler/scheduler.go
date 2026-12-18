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
	Name     string        `json:"name"`
	Start    time.Time     `json:"start"`
	End      time.Time     `json:"end"`
	Duration time.Duration `json:"duration"`
	Success  bool          `json:"success"`
	Skipped  bool          `json:"skipped,omitempty"`
	Error    string        `json:"error,omitempty"`
}

// JobStatus 是任务状态快照。
type JobStatus struct {
	Name         string        `json:"name"`
	Kind         string        `json:"kind"` // every / after / cron
	Schedule     string        `json:"schedule,omitempty"`
	Interval     time.Duration `json:"interval,omitempty"`
	Next         time.Time     `json:"next"`
	Running      bool          `json:"running"`
	Removed      bool          `json:"removed"`
	Canceled     bool          `json:"canceled"`
	HasRun       bool          `json:"has_run"`
	LastSuccess  bool          `json:"last_success"`
	LastStart    time.Time     `json:"last_start"`
	LastEnd      time.Time     `json:"last_end"`
	LastDuration time.Duration `json:"last_duration"`
	LastError    string        `json:"last_error,omitempty"`
	Runs         int64         `json:"runs"`
	Failures     int64         `json:"failures"`
	Skips        int64         `json:"skips"`
}

type job struct {
	name         string
	interval     time.Duration
	schedule     *Cron
	scheduleExpr string
	next         time.Time
	fn           func(context.Context) error
	once         bool
	running      bool
	removed      bool
	canceled     bool
	skipMarked   bool
	removedSeq   uint64

	runs         int64
	failures     int64
	skips        int64
	hasRun       bool
	lastSuccess  bool
	lastStart    time.Time
	lastEnd      time.Time
	lastDuration time.Duration
	lastError    string
	history      []RunRecord
}

// Scheduler 是单进程定时器。
type Scheduler struct {
	mu         sync.Mutex
	jobs       []*job
	started    bool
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
}

func defaultTickerSource(d time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(d)
	return ticker.C, ticker.Stop
}

// New 创建 Scheduler。
func New(opts ...Option) *Scheduler {
	primitives := clock.Normalize(clock.Source{})
	s := &Scheduler{
		shouldRun:    func() bool { return true },
		onError:      func(string, error) {},
		now:          primitives.Clock.Now,
		newTicker:    defaultTickerSource,
		primitives:   primitives,
		historyLimit: defaultHistoryLimit,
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

// AddCron 注册 5 段 cron 任务（分 时 日 月 周）。
//
// 表达式非法或永远不会触发时返回错误。cron 触发点不会补跑：如果任务正在
// 执行或本节点不满足 ShouldRun，该次触发会被跳过。
func (s *Scheduler) AddCron(name, expr string, fn func(context.Context) error) error {
	if name == "" {
		return errors.New("scheduler: job name is required")
	}
	if fn == nil {
		return fmt.Errorf("scheduler: job %s: fn is required", name)
	}
	schedule, err := ParseCron(expr)
	if err != nil {
		return fmt.Errorf("scheduler: job %s: %w", name, err)
	}
	next := schedule.Next(s.now())
	if next.IsZero() {
		return fmt.Errorf("scheduler: job %s: cron %q never fires within %d years", name, expr, cronHorizonYears)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasJobLocked(name) {
		return fmt.Errorf("scheduler: job %s already registered", name)
	}
	s.jobs = append(s.jobs, &job{
		name:         name,
		schedule:     schedule,
		scheduleExpr: schedule.Expression(),
		next:         next,
		fn:           fn,
	})
	return nil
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
	next := s.now().Add(interval)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasJobLocked(name) {
		return fmt.Errorf("scheduler: job %s already registered", name)
	}
	s.jobs = append(s.jobs, &job{name: name, interval: interval, next: next, fn: fn, once: once})
	return nil
}

func (s *Scheduler) hasJobLocked(name string) bool {
	for _, existing := range s.jobs {
		if existing.name == name && !existing.removed {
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
func (s *Scheduler) Remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.name == name {
			if !j.removed {
				j.canceled = true
				s.markRemovedLocked(j)
			}
		}
	}
	s.compactLocked()
}

// RemoveByPrefix 删除名称以 prefix 开头的任务（插件 reload/disable 使用）。
func (s *Scheduler) RemoveByPrefix(prefix string) {
	if prefix == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if strings.HasPrefix(j.name, prefix) {
			if !j.removed {
				j.canceled = true
				s.markRemovedLocked(j)
			}
		}
	}
	s.compactLocked()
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
	target := s.findLocked(name)
	if target == nil {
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
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrJobRunning, name)
	}
	target.running = true
	target.skipMarked = false
	start := s.now()
	s.mu.Unlock()

	err := runFunc(ctx, target.fn)
	s.finish(target, start, err, false)
	return err
}

// Jobs 返回已注册任务名（按注册顺序）。
func (s *Scheduler) Jobs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.jobs))
	for _, j := range s.jobs {
		if !j.removed {
			out = append(out, j.name)
		}
	}
	return out
}

// Next 返回任务的下一次计划执行时间。
func (s *Scheduler) Next(name string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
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
	j := s.findAnyLocked(name)
	if j == nil {
		return JobStatus{}, false
	}
	return statusOf(j), true
}

// Statuses 返回所有任务的状态快照（按名称排序）。
func (s *Scheduler) Statuses() []JobStatus {
	s.mu.Lock()
	out := make([]JobStatus, 0, len(s.jobs))
	for _, j := range s.jobs {
		if !j.removed {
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
	return JobStatus{
		Name:         j.name,
		Kind:         kind,
		Schedule:     j.scheduleExpr,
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
}

// History 返回任务最近的执行记录（按时间正序，最多 limit 条；limit <= 0 返回全部）。
func (s *Scheduler) History(name string, limit int) ([]RunRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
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
// cron 任务在启动时会把已经过期的下一次触发点推进到当前时间之后，
// 避免停摆/租约切换后补跑历史触发点。
func (s *Scheduler) Start() error {
	now := s.now()
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("scheduler: already started")
	}
	s.started = true
	for _, j := range s.jobs {
		if j.removed || j.schedule == nil {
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
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.mu.Unlock()

	// 在启动循环 goroutine 之前同步创建 ticker：虚拟时钟下测试/回放调用
	// Start 后立刻 Advance 时，ticker 必须已经登记（#441）。
	ticks, stop := s.newTicker(s.tick())
	s.loopWG.Go(func() {
		defer stop()
		for {
			select {
			case <-ctx.Done():
				return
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

func (s *Scheduler) tick() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	tick := time.Second
	for _, j := range s.jobs {
		if j.removed {
			continue
		}
		if j.schedule != nil {
			// cron 是分钟级调度，250ms 轮询足以保持准点且开销很小。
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

func (s *Scheduler) runDue(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := s.now()
	allowed := s.shouldRun()
	s.mu.Lock()
	var due []*job
	for _, j := range s.jobs {
		if j.removed || j.next.After(now) {
			continue
		}
		if j.schedule != nil && !allowed {
			// 租约不在本节点：推进 cron 的下次触发点但不执行，也不补跑。
			missed := j.next
			j.next = j.schedule.Next(now)
			if j.next.IsZero() {
				s.markRemovedLocked(j)
			}
			j.skips++
			s.appendHistoryLocked(j, RunRecord{
				Name:    j.name,
				Start:   missed,
				End:     missed,
				Skipped: true,
				Error:   "lease gate closed; missed cron tick dropped",
			})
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
			}
			continue
		}
		j.running = true
		j.skipMarked = false
		j.lastStart = now
		due = append(due, j)
	}
	s.compactLocked()
	s.mu.Unlock()

	for _, j := range due {
		s.jobsWG.Add(1)
		go func(j *job) {
			defer s.jobsWG.Done()
			err := runFunc(ctx, j.fn)
			if err != nil {
				s.onError(j.name, err)
			}
			s.finish(j, now, err, true)
		}(j)
	}
}

func (s *Scheduler) finish(j *job, start time.Time, err error, scheduled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j.running = false
	j.skipMarked = false
	j.lastStart = start
	j.lastEnd = s.now()
	j.lastDuration = max(j.lastEnd.Sub(start), 0)
	j.hasRun = true
	j.runs++
	j.lastSuccess = err == nil
	if err != nil {
		j.failures++
		j.lastError = err.Error()
	} else {
		j.lastError = ""
	}
	s.appendHistoryLocked(j, RunRecord{
		Name:     j.name,
		Start:    j.lastStart,
		End:      j.lastEnd,
		Duration: j.lastDuration,
		Success:  err == nil,
		Error:    j.lastError,
	})
	switch {
	case !scheduled:
		// 手动触发只记录状态/历史，不改变周期或一次性任务的计划。
	case j.once:
		s.markRemovedLocked(j)
	case j.schedule != nil:
		// 从完成时间重新计算，执行期间错过的分钟不会补跑。
		j.next = j.schedule.Next(j.lastEnd)
		if j.next.IsZero() {
			s.markRemovedLocked(j)
		}
	default:
		j.next = j.lastEnd.Add(j.interval)
	}
	s.compactLocked()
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
	limit := s.historyLimit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	if len(j.history) >= limit {
		copy(j.history, j.history[len(j.history)-limit+1:])
		j.history = j.history[:limit-1]
	}
	j.history = append(j.history, rec)
}

// Stop 停止调度并等待在途任务结束（受 ctx 限制）。
func (s *Scheduler) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	s.started = false
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// 先等调度循环退出（runDue 只会由该循环调用），再等待任务 goroutine，
	// 避免 WaitGroup.Add 与 Wait 并发。
	loopDone := make(chan struct{})
	go func() {
		s.loopWG.Wait()
		close(loopDone)
	}()
	select {
	case <-loopDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	jobsDone := make(chan struct{})
	go func() {
		s.jobsWG.Wait()
		close(jobsDone)
	}()
	select {
	case <-jobsDone:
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
	s.mu.Lock()
	defer s.mu.Unlock()
	var earliest time.Time
	for _, j := range s.jobs {
		if j.removed || j.running || j.next.IsZero() {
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
// 语义一致：不重叠、cron 门关闭时丢弃错过触发点、Once 完成后移除。返回所有
// 任务错误的 join（同时仍触发 OnError）。
func (s *Scheduler) RunDue(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := s.now()
	allowed := s.shouldRun()
	s.mu.Lock()
	var due []*job
	for _, j := range s.jobs {
		if j.removed || j.next.After(now) {
			continue
		}
		if j.schedule != nil && !allowed {
			missed := j.next
			j.next = j.schedule.Next(now)
			if j.next.IsZero() {
				s.markRemovedLocked(j)
			}
			j.skips++
			s.appendHistoryLocked(j, RunRecord{
				Name:    j.name,
				Start:   missed,
				End:     missed,
				Skipped: true,
				Error:   "lease gate closed; missed cron tick dropped",
			})
			continue
		}
		if !allowed {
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
			}
			continue
		}
		j.running = true
		j.skipMarked = false
		j.lastStart = now
		due = append(due, j)
	}
	s.compactLocked()
	s.mu.Unlock()

	var errs []error
	for _, j := range due {
		if err := ctx.Err(); err != nil {
			s.finish(j, now, err, true)
			errs = append(errs, err)
			continue
		}
		err := runFunc(ctx, j.fn)
		if err != nil {
			s.onError(j.name, err)
			errs = append(errs, fmt.Errorf("scheduler: job %s: %w", j.name, err))
		}
		s.finish(j, now, err, true)
	}
	return errors.Join(errs...)
}

// Names 便于测试/诊断：返回未删除任务名（稳定排序）。
func (s *Scheduler) Names() []string {
	out := s.Jobs()
	sort.Strings(out)
	return out
}
