package middleware

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
)

// ErrTimeout 表示 Timeout 中间件注入的 handler deadline 已到期。
var ErrTimeout = errors.New("middleware: timeout")

// TimeoutEvent 是 Timeout 中间件触发超时时传给 hook 的只含低基数/非敏感字段的事件。
type TimeoutEvent struct {
	HandlerID    string
	MatcherGroup string
	EventKind    string
	Timeout      time.Duration
}

// TimeoutOption 配置 Timeout 中间件。
type TimeoutOption func(*timeoutConfig)

type timeoutConfig struct {
	hook func(TimeoutEvent)
}

// WithTimeoutHook 设置超时回调；回调 panic 会被隔离，不会改变返回错误。
func WithTimeoutHook(fn func(TimeoutEvent)) TimeoutOption {
	return func(cfg *timeoutConfig) {
		cfg.hook = fn
	}
}

// NewTimeout 创建 handler 超时中间件（#710）。
//
// 中间件为 handler 派生带 deadline 的标准 context 并写入 c.SetStdContext，handler
// 返回后恢复原 context；deadline 到期且父 context 未先取消时返回包装了
// ErrTimeout 与原因的错误（errors.Is(err, ErrTimeout) 为 true）。超时是协作式的：
// handler 必须观察 c.Context().Done()/Err() 或把 context 传给下游调用；中间件
// 不启动无法回收的 goroutine，因此不会在 handler 忽略取消时泄漏资源。
// timeout <= 0 返回配置错误。
func NewTimeout(timeout time.Duration, opts ...TimeoutOption) (engine.Middleware, error) {
	if timeout <= 0 {
		return nil, errors.New("middleware: timeout must be positive")
	}
	cfg := timeoutConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return func(next engine.Handler) engine.Handler {
		return func(c *engine.Context) error {
			orig := c.Context()
			base := orig
			if base == nil {
				base = context.Background()
			}
			derived, cancel := context.WithTimeout(base, timeout)
			c.SetStdContext(derived)
			defer func() {
				c.SetStdContext(orig)
				cancel()
			}()
			err := next(c)
			// 父 context 先到期/取消时让原始错误原样传播，不误判为本次中间件超时。
			if (orig == nil || orig.Err() == nil) && errors.Is(derived.Err(), context.DeadlineExceeded) {
				ev := TimeoutEvent{
					HandlerID:    c.HandlerID(),
					MatcherGroup: c.MatcherGroup(),
					EventKind:    string(c.Event().Kind),
					Timeout:      timeout,
				}
				invokeHook(func() {
					if cfg.hook != nil {
						cfg.hook(ev)
					}
				})
				if err == nil {
					return ErrTimeout
				}
				return fmt.Errorf("%w: %w", ErrTimeout, err)
			}
			return err
		}
	}, nil
}
