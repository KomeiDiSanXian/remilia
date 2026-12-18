package job

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

const (
	defaultHistoryLimit = 20
	maxChainDepth       = 16
)

type entry struct {
	spec Spec
	fn   Func

	state    State
	running  bool
	attempts int
	seq      int64

	runs         int64
	failures     int64
	skips        int64
	hasRun       bool
	lastSuccess  bool
	lastStart    time.Time
	lastEnd      time.Time
	lastDuration time.Duration
	lastError    string

	history   []Record
	cancel    context.CancelFunc
	cronAdded bool
}

// Manager 管理作业的注册、调度、执行与状态。
//
// 每个账号应使用独立 Manager；Manager 本身可并发安全调用。
type Manager struct {
	mu      sync.Mutex
	entries map[string]*entry
	order   []string

	scheduler    CronScheduler
	historyLimit int
	now          func() time.Time
	sleep        func(context.Context, time.Duration) error

	started  bool
	stopping bool

	baseCtx    context.Context
	baseCancel context.CancelFunc
	wg         sync.WaitGroup
}

// NewManager 创建 Manager。
func NewManager(opts ...Option) *Manager {
	m := &Manager{
		entries:      make(map[string]*entry),
		historyLimit: defaultHistoryLimit,
		now:          time.Now,
		sleep:        sleepContext,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// Register 注册作业；重复 ID 在未取消时返回 ErrAlreadyRegistered。
//
// 已取消的 ID 在旧 run 真正退出后可以重新注册（历史与计数重置）；若旧 run
// 仍在执行（例如任务函数忽略取消），返回 ErrOverlap，避免同一 ID 并发执行（#382）。
// Start 之后注册的 cron 作业会立即挂到调度器上。
func (m *Manager) Register(spec Spec, fn Func) error {
	if fn == nil {
		return fmt.Errorf("job %s: fn is required", spec.ID)
	}
	if err := validateSpec(spec); err != nil {
		return err
	}
	spec.Chain = append([]string(nil), spec.Chain...)

	if spec.Schedule != "" {
		parsed, err := scheduler.ParseCron(spec.Schedule)
		if err != nil {
			return fmt.Errorf("job %s: %w", spec.ID, err)
		}
		if parsed.Next(m.now()).IsZero() {
			return fmt.Errorf("job %s: cron %q never fires", spec.ID, spec.Schedule)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return ErrStopped
	}
	previous, exists := m.entries[spec.ID]
	if exists && previous.state != StateCanceled {
		return fmt.Errorf("%w: %s", ErrAlreadyRegistered, spec.ID)
	}
	// 修复 #382：已取消任务的旧 run 可能尚未退出（非协作任务忽略 ctx）。
	// 旧 run 结束前拒绝重注册，确保同一 ID 永不并发执行。
	if exists && previous.running {
		return fmt.Errorf("%w: %s: canceled run still active", ErrOverlap, spec.ID)
	}
	e := &entry{spec: spec, fn: fn, state: StatePending}
	m.entries[spec.ID] = e
	if !exists {
		m.order = append(m.order, spec.ID)
	}
	if m.started && spec.Schedule != "" {
		if err := m.addCronLocked(e); err != nil {
			if previous != nil {
				m.entries[spec.ID] = previous
			} else {
				delete(m.entries, spec.ID)
				m.order = removeString(m.order, spec.ID)
			}
			return err
		}
	}
	return nil
}

// Start 启动 Manager：把已注册的 cron 作业挂到 scheduler。
//
// 有 Schedule 的作业需要一个 CronScheduler；没有 scheduler 时 Start 返回错误。
func (m *Manager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return ErrStopped
	}
	if m.started {
		return errors.New("job: manager already started")
	}
	var scheduled []*entry
	for _, id := range m.order {
		e := m.entries[id]
		if e == nil || e.state == StateCanceled || e.spec.Schedule == "" {
			continue
		}
		scheduled = append(scheduled, e)
	}
	if len(scheduled) > 0 && m.scheduler == nil {
		return errors.New("job: scheduler is required for jobs with a cron schedule")
	}
	m.baseCtx, m.baseCancel = context.WithCancel(context.Background())
	m.started = true
	var added []*entry
	for _, e := range scheduled {
		if err := m.addCronLocked(e); err != nil {
			for _, done := range added {
				m.scheduler.Remove(schedulerName(done.spec.ID))
				done.cronAdded = false
			}
			m.baseCancel()
			m.baseCtx = nil
			m.baseCancel = nil
			m.started = false
			return err
		}
		added = append(added, e)
	}
	return nil
}

// Stop 取消在途执行并移除所有 cron 注册，然后等待执行 goroutine 结束。
// Stop 之后 Manager 不可再次启动；后续 Run/Register 返回 ErrStopped。
func (m *Manager) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return nil
	}
	m.stopping = true
	m.started = false
	cancel := m.baseCancel
	m.baseCtx = nil
	m.baseCancel = nil
	var names []string
	for _, e := range m.entries {
		if e.cronAdded {
			names = append(names, schedulerName(e.spec.ID))
			e.cronAdded = false
		}
		if e.cancel != nil {
			e.cancel()
		}
	}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if m.scheduler != nil {
		for _, name := range names {
			m.scheduler.Remove(name)
		}
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run 立即执行作业（含重试与链）。
//
// 已取消的作业返回 ErrCanceled；上一轮仍在执行时返回 ErrOverlap（本次跳过）。
func (m *Manager) Run(ctx context.Context, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return m.runPath(ctx, id, nil)
}

func (m *Manager) runPath(ctx context.Context, id string, path map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if path[id] {
		return fmt.Errorf("%w: %s", ErrChainCycle, id)
	}
	if len(path) >= maxChainDepth {
		return fmt.Errorf("job: chain depth exceeds %d at %s", maxChainDepth, id)
	}

	m.mu.Lock()
	e := m.entries[id]
	if e == nil {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if e.state == StateCanceled {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrCanceled, id)
	}
	if m.stopping {
		m.mu.Unlock()
		return ErrStopped
	}
	if e.running {
		now := m.now()
		e.skips++
		m.appendHistoryLocked(e, Record{
			ID:      id,
			Start:   now,
			End:     now,
			Skipped: true,
			Error:   ErrOverlap.Error(),
		})
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrOverlap, id)
	}

	e.running = true
	e.state = StateRunning
	e.seq++
	seq := e.seq
	parent := m.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	runCtx, cancel := context.WithCancel(parent)
	stopCaller := context.AfterFunc(ctx, cancel)
	e.cancel = cancel
	e.lastStart = m.now()
	m.wg.Add(1)
	m.mu.Unlock()

	defer m.wg.Done()
	defer stopCaller()
	defer cancel()

	if path == nil {
		path = make(map[string]bool)
	}
	path[id] = true
	defer delete(path, id)

	lastErr, attempts := m.executeAttempts(runCtx, e)
	if lastErr == nil {
		for _, next := range e.spec.Chain {
			if err := m.runPath(runCtx, next, path); err != nil {
				lastErr = fmt.Errorf("chain %s: %w", next, err)
				break
			}
		}
	}
	m.finishRun(e, seq, lastErr, attempts)
	return lastErr
}

func (m *Manager) executeAttempts(ctx context.Context, e *entry) (error, int) {
	maxAttempts := 1 + e.spec.Retry.Max
	var lastErr error
	attempts := 0
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err, attempts
		}
		attempts = attempt
		m.mu.Lock()
		e.attempts = attempt
		m.mu.Unlock()
		err := invoke(ctx, e.fn, e.spec.Timeout)
		if err == nil {
			return nil, attempts
		}
		lastErr = err
		m.mu.Lock()
		e.lastError = err.Error()
		m.mu.Unlock()
		if attempt == maxAttempts {
			break
		}
		delay := retryDelay(e.spec.Retry, attempt)
		if delay <= 0 {
			continue
		}
		if err := m.sleep(ctx, delay); err != nil {
			return err, attempts
		}
	}
	return lastErr, attempts
}

func (m *Manager) finishRun(e *entry, seq int64, runErr error, attempts int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.running = false
	e.cancel = nil
	e.attempts = attempts
	e.lastEnd = m.now()
	e.lastDuration = max(e.lastEnd.Sub(e.lastStart), 0)
	e.hasRun = true
	e.runs++
	e.lastSuccess = runErr == nil
	if runErr != nil {
		e.failures++
		e.lastError = runErr.Error()
	} else {
		e.lastError = ""
	}
	if e.state != StateCanceled {
		if runErr == nil {
			e.state = StateSucceeded
		} else {
			e.state = StateFailed
		}
	}
	errText := ""
	if runErr != nil {
		errText = runErr.Error()
	}
	m.appendHistoryLocked(e, Record{
		ID:       e.spec.ID,
		Run:      seq,
		Start:    e.lastStart,
		End:      e.lastEnd,
		Duration: e.lastDuration,
		Attempts: attempts,
		Success:  runErr == nil,
		Error:    errText,
	})
}

// Cancel 取消作业：停止在途执行、移除 cron 注册，并拒绝后续 Run。
//
// 返回 true 表示本次调用改变了作业状态；不存在或已取消返回 false。
func (m *Manager) Cancel(id string) bool {
	m.mu.Lock()
	e := m.entries[id]
	if e == nil || e.state == StateCanceled {
		m.mu.Unlock()
		return false
	}
	e.state = StateCanceled
	cancel := e.cancel
	if e.cronAdded && m.scheduler != nil {
		m.scheduler.Remove(schedulerName(id))
		e.cronAdded = false
	}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return true
}

// Status 返回作业状态快照。
func (m *Manager) Status(id string) (Status, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[id]
	if e == nil {
		return Status{}, false
	}
	return m.statusLocked(e), true
}

// List 返回所有作业状态快照（按注册顺序）。
func (m *Manager) List() []Status {
	m.mu.Lock()
	out := make([]Status, 0, len(m.order))
	for _, id := range m.order {
		e := m.entries[id]
		if e == nil {
			continue
		}
		out = append(out, m.statusLocked(e))
	}
	m.mu.Unlock()
	return out
}

func (m *Manager) statusLocked(e *entry) Status {
	st := Status{
		ID:           e.spec.ID,
		Schedule:     e.spec.Schedule,
		Chain:        append([]string(nil), e.spec.Chain...),
		State:        e.state,
		Running:      e.running,
		Attempts:     e.attempts,
		Runs:         e.runs,
		Failures:     e.failures,
		Skips:        e.skips,
		HasRun:       e.hasRun,
		LastSuccess:  e.lastSuccess,
		LastStart:    e.lastStart,
		LastEnd:      e.lastEnd,
		LastDuration: e.lastDuration,
		LastError:    e.lastError,
	}
	if e.spec.Schedule != "" {
		if provider, ok := m.scheduler.(interface {
			Next(string) (time.Time, bool)
		}); ok {
			st.Next, _ = provider.Next(schedulerName(e.spec.ID))
		}
	}
	return st
}

// History 返回作业最近的执行记录（按时间正序，最多 limit 条；limit <= 0 返回全部）。
func (m *Manager) History(id string, limit int) ([]Record, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[id]
	if e == nil {
		return nil, false
	}
	if len(e.history) == 0 {
		return nil, true
	}
	start := 0
	if limit > 0 && len(e.history) > limit {
		start = len(e.history) - limit
	}
	out := make([]Record, len(e.history)-start)
	copy(out, e.history[start:])
	return out, true
}

func (m *Manager) addCronLocked(e *entry) error {
	if m.scheduler == nil {
		return errors.New("job: scheduler is required for jobs with a cron schedule")
	}
	id := e.spec.ID
	err := m.scheduler.AddCron(schedulerName(id), e.spec.Schedule, func(ctx context.Context) error {
		err := m.runPath(ctx, id, nil)
		if errors.Is(err, ErrOverlap) || errors.Is(err, ErrCanceled) || errors.Is(err, ErrStopped) {
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	e.cronAdded = true
	return nil
}

func (m *Manager) appendHistoryLocked(e *entry, rec Record) {
	limit := m.historyLimit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	if len(e.history) >= limit {
		copy(e.history, e.history[len(e.history)-limit+1:])
		e.history = e.history[:limit-1]
	}
	e.history = append(e.history, rec)
}

func schedulerName(id string) string { return "jobs/" + id }

func removeString(items []string, target string) []string {
	out := items[:0]
	for _, item := range items {
		if item != target {
			out = append(out, item)
		}
	}
	return out
}

func invoke(parent context.Context, fn Func, timeout time.Duration) (err error) {
	ctx := parent
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parent, timeout)
		defer cancel()
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("job: panic: %v", r)
		}
	}()
	return fn(ctx)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
