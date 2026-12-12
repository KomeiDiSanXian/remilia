// Package scheduler 提供 v2 的轻量定时任务（Every / After）。
//
// 任务只在 ShouldRun 返回 true 时执行（例如持有 lease/成为 leader 的节点）。
// 同一任务不会重叠执行：上一次未完成时跳过本轮。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Option 配置 Scheduler。
type Option func(*Scheduler)

// WithShouldRun 设置执行门槛；默认始终执行。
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

type job struct {
	name     string
	interval time.Duration
	next     time.Time
	fn       func(context.Context) error
	once     bool
	running  bool
	removed  bool
}

// Scheduler 是单进程定时器。
type Scheduler struct {
	mu        sync.Mutex
	jobs      []*job
	started   bool
	cancel    context.CancelFunc
	loopWG    sync.WaitGroup
	jobsWG    sync.WaitGroup
	shouldRun func() bool
	onError   func(string, error)
	now       func() time.Time
}

// New 创建 Scheduler。
func New(opts ...Option) *Scheduler {
	s := &Scheduler{
		shouldRun: func() bool { return true },
		onError:   func(string, error) {},
		now:       time.Now,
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
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.jobs {
		if existing.name == name && !existing.removed {
			return fmt.Errorf("scheduler: job %s already registered", name)
		}
	}
	s.jobs = append(s.jobs, &job{name: name, interval: interval, next: s.now().Add(interval), fn: fn, once: once})
	return nil
}

// Remove 删除任务；正在执行的任务不会被中断。
func (s *Scheduler) Remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.name == name {
			j.removed = true
		}
	}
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
			j.removed = true
		}
	}
}

// RunNow 立即执行一个已注册任务（不影响其周期），用于运维手动触发。
func (s *Scheduler) RunNow(ctx context.Context, name string) error {
	s.mu.Lock()
	var target *job
	for _, j := range s.jobs {
		if j.name == name && !j.removed {
			target = j
			break
		}
	}
	s.mu.Unlock()
	if target == nil {
		return fmt.Errorf("scheduler: job %q not found", name)
	}
	return target.fn(ctx)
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

// Start 启动调度循环；重复调用返回错误。
func (s *Scheduler) Start() error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("scheduler: already started")
	}
	s.started = true
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.mu.Unlock()

	s.loopWG.Add(1)
	go func() {
		defer s.loopWG.Done()
		ticker := time.NewTicker(s.tick())
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.runDue(ctx)
			}
		}
	}()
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
	if ctx.Err() != nil || !s.shouldRun() {
		return
	}
	now := s.now()
	s.mu.Lock()
	var due []*job
	for _, j := range s.jobs {
		if j.removed || j.running || j.next.After(now) {
			continue
		}
		j.running = true
		due = append(due, j)
	}
	s.mu.Unlock()

	for _, j := range due {
		s.jobsWG.Add(1)
		go func(j *job) {
			defer s.jobsWG.Done()
			err := j.fn(ctx)
			if err != nil {
				s.onError(j.name, err)
			}
			s.mu.Lock()
			j.running = false
			if j.once {
				j.removed = true
			} else {
				j.next = s.now().Add(j.interval)
			}
			s.mu.Unlock()
		}(j)
	}
}

// Stop 停止调度并等待在途任务结束（受 ctx 限制）。
func (s *Scheduler) Stop(ctx context.Context) error {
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

// Names 便于测试/诊断：返回未删除任务名（稳定排序）。
func (s *Scheduler) Names() []string {
	out := s.Jobs()
	sort.Strings(out)
	return out
}
