// Package job 提供带重试/指数退避、顺序链、取消、状态与执行历史的后台作业管理器。
//
// 与 scheduler 的分工：
//   - scheduler 负责周期/cron 触发与 lease（ShouldRun）门槛；
//   - job.Manager 负责单次执行语义：超时、重试、退避、链式后续任务、不重叠。
//
// 不重叠策略：同一作业上一次执行（含链式后续任务）尚未结束时，新的触发会被
// 跳过，Skips 计数加一，并在历史中留下一条 Skipped 记录；不会排队、不会并发执行。
//
// 通过 scheduler 触发时，scheduler 自身也会对同名任务做一层防重入；这一层的
// 跳过记录在 scheduler 的状态/历史中，不计入 Manager.Skips。
package job

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 常见错误。
var (
	// ErrNotFound 表示作业 ID 不存在。
	ErrNotFound = errors.New("job: not found")
	// ErrAlreadyRegistered 表示作业 ID 已注册且未取消。
	ErrAlreadyRegistered = errors.New("job: already registered")
	// ErrOverlap 表示同一作业的上一次执行尚未结束，本次触发被跳过。
	ErrOverlap = errors.New("job: previous run still active; skipped")
	// ErrCanceled 表示作业已被取消。
	ErrCanceled = errors.New("job: canceled")
	// ErrStopped 表示管理器已停止。
	ErrStopped = errors.New("job: manager stopped")
	// ErrChainCycle 表示链式作业形成环。
	ErrChainCycle = errors.New("job: chain cycle")
)

// Func 是作业执行函数；应响应 ctx 取消与超时。
type Func func(context.Context) error

// Retry 描述重试策略。
//
// Max 是首次执行失败后的最大重试次数（总执行次数 = 1 + Max）。
// Backoff 是第一次重试前的等待时间；之后按 2 倍递增，MaxBackoff > 0 时封顶。
type Retry struct {
	Max        int           `json:"max"`
	Backoff    time.Duration `json:"backoff"`
	MaxBackoff time.Duration `json:"max_backoff"`
}

// Spec 是作业定义。
type Spec struct {
	// ID 是作业唯一标识（不能包含空白字符）。
	ID string `json:"id"`
	// Schedule 是可选 5 段 cron 表达式；为空表示只支持手动 Run。
	Schedule string `json:"schedule,omitempty"`
	// Timeout 是单次尝试的超时时间；<= 0 表示不限制。超时依赖 fn 响应 ctx。
	Timeout time.Duration `json:"timeout,omitempty"`
	// Retry 是重试与退避策略。
	Retry Retry `json:"retry"`
	// Chain 是成功执行后依次运行的作业 ID；任一步失败则后续步骤不再运行。
	Chain []string `json:"chain,omitempty"`
}

// State 是作业状态。
type State string

const (
	// StatePending 尚未执行。
	StatePending State = "pending"
	// StateRunning 正在执行（含重试等待与链式后续任务）。
	StateRunning State = "running"
	// StateSucceeded 最近一次执行成功。
	StateSucceeded State = "succeeded"
	// StateFailed 最近一次执行失败。
	StateFailed State = "failed"
	// StateCanceled 已被 Cancel 取消，后续 Run 会被拒绝。
	StateCanceled State = "canceled"
)

// String 返回状态字符串。
func (s State) String() string { return string(s) }

// Record 是一次执行记录。
type Record struct {
	ID       string        `json:"id"`
	Run      int64         `json:"run,omitempty"`
	Start    time.Time     `json:"start"`
	End      time.Time     `json:"end"`
	Duration time.Duration `json:"duration"`
	Attempts int           `json:"attempts,omitempty"`
	Success  bool          `json:"success"`
	Skipped  bool          `json:"skipped,omitempty"`
	Error    string        `json:"error,omitempty"`
}

// Status 是作业状态快照。
type Status struct {
	ID           string        `json:"id"`
	Schedule     string        `json:"schedule,omitempty"`
	Chain        []string      `json:"chain,omitempty"`
	State        State         `json:"state"`
	Running      bool          `json:"running"`
	Attempts     int           `json:"attempts"`
	Runs         int64         `json:"runs"`
	Failures     int64         `json:"failures"`
	Skips        int64         `json:"skips"`
	HasRun       bool          `json:"has_run"`
	LastSuccess  bool          `json:"last_success"`
	LastStart    time.Time     `json:"last_start"`
	LastEnd      time.Time     `json:"last_end"`
	LastDuration time.Duration `json:"last_duration"`
	LastError    string        `json:"last_error,omitempty"`
	Next         time.Time     `json:"next"`
}

// CronScheduler 是 Manager 需要的调度器能力，*scheduler.Scheduler 满足该接口。
type CronScheduler interface {
	AddCron(name, expr string, fn func(context.Context) error) error
	Remove(name string)
}

// Option 配置 Manager。
type Option func(*Manager)

// WithScheduler 注入 cron 调度器；有 Schedule 的作业通过它触发。
func WithScheduler(s CronScheduler) Option {
	return func(m *Manager) {
		if s != nil {
			m.scheduler = s
		}
	}
}

// WithHistoryLimit 设置每个作业保留的历史条数；n <= 0 时使用默认值 20。
func WithHistoryLimit(n int) Option {
	return func(m *Manager) {
		if n > 0 {
			m.historyLimit = n
		}
	}
}

// WithClock 注入当前时间函数，主要用于测试。
func WithClock(now func() time.Time) Option {
	return func(m *Manager) {
		if now != nil {
			m.now = now
		}
	}
}

// WithSleeper 注入退避等待函数，主要用于测试。
//
// fn 必须在 ctx 取消时尽快返回 ctx.Err()。
func WithSleeper(fn func(context.Context, time.Duration) error) Option {
	return func(m *Manager) {
		if fn != nil {
			m.sleep = fn
		}
	}
}

func validateSpec(spec Spec) error {
	if strings.TrimSpace(spec.ID) == "" {
		return errors.New("job: spec id is required")
	}
	if strings.IndexFunc(spec.ID, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\r' }) >= 0 {
		return fmt.Errorf("job: spec id %q must not contain whitespace", spec.ID)
	}
	if spec.Timeout < 0 {
		return fmt.Errorf("job %s: timeout must not be negative", spec.ID)
	}
	if spec.Retry.Max < 0 {
		return fmt.Errorf("job %s: retry max must not be negative", spec.ID)
	}
	if spec.Retry.Backoff < 0 {
		return fmt.Errorf("job %s: retry backoff must not be negative", spec.ID)
	}
	if spec.Retry.MaxBackoff < 0 {
		return fmt.Errorf("job %s: retry max backoff must not be negative", spec.ID)
	}
	for _, next := range spec.Chain {
		if next == spec.ID {
			return fmt.Errorf("job %s: chain must not reference itself", spec.ID)
		}
	}
	return nil
}

func retryDelay(retry Retry, failures int) time.Duration {
	if failures <= 0 || retry.Backoff <= 0 {
		return 0
	}
	delay := retry.Backoff
	for i := 1; i < failures; i++ {
		if retry.MaxBackoff > 0 && delay >= retry.MaxBackoff {
			return retry.MaxBackoff
		}
		if delay > time.Duration(1<<62) {
			if retry.MaxBackoff > 0 {
				return retry.MaxBackoff
			}
			return delay
		}
		delay *= 2
	}
	if retry.MaxBackoff > 0 && delay > retry.MaxBackoff {
		return retry.MaxBackoff
	}
	return delay
}
