package middleware

import (
	"context"
	"errors"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
)

// RetryConfig 配置 Retry 中间件（#710）。
//
// MaxAttempts 是包含首次执行在内的总尝试次数，必须 >= 1。退避采用指数策略：
// 第 n 次失败后等待 BackoffBase * 2^(n-1)，受 BackoffMax 限制；为 0 表示不等待。
// ShouldRetry 为空时默认重试所有非 context 取消/超时错误。
type RetryConfig struct {
	MaxAttempts int
	BackoffBase time.Duration
	BackoffMax  time.Duration
	ShouldRetry func(error) bool
}

// RetryEvent 是 Retry 中间件在计划下一次尝试前传给 hook 的低基数事件。
// Attempt 是刚刚失败的尝试序号（从 1 开始），Delay 是下一次尝试前的退避时间。
type RetryEvent struct {
	HandlerID    string
	MatcherGroup string
	EventKind    string
	Attempt      int
	Delay        time.Duration
	Err          error
}

// RetryOption 配置 Retry 中间件。
type RetryOption func(*retryConfig)

type retryConfig struct {
	hook func(RetryEvent)
}

// WithRetryHook 设置重试回调；回调 panic 会被隔离。
func WithRetryHook(fn func(RetryEvent)) RetryOption {
	return func(cfg *retryConfig) {
		cfg.hook = fn
	}
}

type retryAttemptValue struct {
	Attempt int
}

// RetryAttempt 返回当前 handler 所属的 1-based 尝试序号；未处于 Retry 中间件时为 0。
func RetryAttempt(c *engine.Context) int {
	if c == nil {
		return 0
	}
	v, ok := c.Ext().GetTyped[retryAttemptValue]()
	if !ok {
		return 0
	}
	return v.Attempt
}

// NewRetry 创建 handler 重试中间件（#710）。
//
// 仅对 ShouldRetry(err) 为 true 的错误重试；非可重试错误原样返回，context 取消
// 立即返回 ctx.Err()，次数耗尽返回最后一次错误。每次重试前设置 RetryAttempt(c)
// 并调用 hook。退避使用可取消 timer（无后台 goroutine、无泄漏），tests 可用
// testing/synctest 虚拟时钟确定性推进。
//
// 重试会在同一 Context 上再次调用 handler，已经 emit 的效果已进入 emitter/outbox：
// 重试产生的效果使用递增 ordinal 与新的 effect ID/DedupKey，可能在 outbox 产生
// 重复发送；框架不破坏 effect 记账，也仍保持 at-least-once，handler 应尽量幂等。
//
// 中间件返回（包括错误、取消与 panic）时会恢复进入前的 RetryAttempt 扩展；
// 进入前不存在该扩展时删除它，嵌套 Retry 不会泄漏内层尝试序号。
func NewRetry(cfg RetryConfig, opts ...RetryOption) (engine.Middleware, error) {
	if cfg.MaxAttempts < 1 {
		return nil, errors.New("middleware: retry MaxAttempts must be >= 1")
	}
	if cfg.BackoffBase < 0 || cfg.BackoffMax < 0 {
		return nil, errors.New("middleware: retry backoff must be non-negative")
	}
	if cfg.BackoffMax == 0 && cfg.BackoffBase > 0 {
		cfg.BackoffMax = cfg.BackoffBase
	}
	if cfg.BackoffMax > 0 && cfg.BackoffMax < cfg.BackoffBase {
		return nil, errors.New("middleware: retry BackoffMax must be >= BackoffBase")
	}
	shouldRetry := cfg.ShouldRetry
	if shouldRetry == nil {
		shouldRetry = func(err error) bool {
			if err == nil {
				return false
			}
			return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
		}
	}
	rcfg := retryConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&rcfg)
		}
	}
	return func(next engine.Handler) engine.Handler {
		return func(c *engine.Context) error {
			// #893：类型扩展按事件共享，进入前保存原值并在退出时恢复/删除，
			// 防止 RetryAttempt 在中间件返回后泄漏到后续 matcher 或嵌套调用。
			ext := c.Ext()
			previous, hadPrevious := ext.GetTyped[retryAttemptValue]()
			defer func() {
				if hadPrevious {
					ext.SetTyped(previous)
					return
				}
				ext.DeleteTyped[retryAttemptValue]()
			}()
			ctx := c.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			var lastErr error
			for attempt := 1; attempt <= cfg.MaxAttempts; attempt++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				c.Ext().SetTyped(retryAttemptValue{Attempt: attempt})
				err := next(c)
				if err == nil {
					return nil
				}
				lastErr = err
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				if !shouldRetry(err) {
					return err
				}
				if attempt >= cfg.MaxAttempts {
					return lastErr
				}
				delay := retryBackoff(cfg.BackoffBase, cfg.BackoffMax, attempt)
				ev := RetryEvent{
					HandlerID:    c.HandlerID(),
					MatcherGroup: c.MatcherGroup(),
					EventKind:    string(c.Event().Kind),
					Attempt:      attempt,
					Delay:        delay,
					Err:          err,
				}
				invokeHook(func() {
					if rcfg.hook != nil {
						rcfg.hook(ev)
					}
				})
				if delay > 0 && !sleepContext(ctx, delay) {
					if ctxErr := ctx.Err(); ctxErr != nil {
						return ctxErr
					}
					return context.Canceled
				}
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			return lastErr
		}
	}, nil
}

func retryBackoff(base, maxDelay time.Duration, failedAttempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	const maxShift = 62
	shift := min(max(failedAttempt-1, 0), maxShift)
	delay := maxDelay
	if scaled := base * time.Duration(1<<shift); scaled > 0 {
		delay = scaled
		if maxDelay > 0 && delay > maxDelay {
			delay = maxDelay
		}
	}
	if maxDelay > 0 && delay > maxDelay {
		delay = maxDelay
	}
	return delay
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
