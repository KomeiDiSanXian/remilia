package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

// 关闭阶段使用彼此独立的预算（#565）：慢 admin/SSE/pprof 请求只会耗尽自己的
// 宽限期并被强制关闭，不会再让后续 runtime manager 收到已过期 context，
// 从而保证 drain 与租约释放获得完整预算。
const (
	adminShutdownTimeout   = 5 * time.Second
	pprofShutdownTimeout   = 5 * time.Second
	managerShutdownTimeout = 20 * time.Second
)

type contextStopper interface {
	Stop(context.Context) error
}

type shutdownOptions struct {
	admin              contextStopper
	pprof              contextStopper
	placementWatchDone <-chan struct{}
	manager            contextStopper

	adminTimeout   time.Duration
	pprofTimeout   time.Duration
	managerTimeout time.Duration

	logf func(string, ...any)
	// newContext 可在测试中注入可控上下文工厂；生产默认使用 context.WithTimeout。
	newContext func(time.Duration) (context.Context, context.CancelFunc)
}

// shutdownNode 按固定顺序关闭 admin、pprof、placement watch 与账号管理器。
// 每个阶段都创建独立的有界 context；admin/pprof 的关闭错误只记录日志（其连接
// 已被强制关闭），manager 的停止/租约释放错误会返回给调用方以反映未释放资源。
func shutdownNode(opts shutdownOptions) error {
	newCtx := opts.newContext
	if newCtx == nil {
		newCtx = func(timeout time.Duration) (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), timeout)
		}
	}
	logf := opts.logf
	if logf == nil {
		logf = log.Printf
	}

	if opts.admin != nil {
		ctx, cancel := newCtx(opts.adminTimeout)
		err := opts.admin.Stop(ctx)
		cancel()
		if err != nil && !errors.Is(err, context.Canceled) {
			logf("[remilia] admin stop: %v", err)
		}
	}
	if opts.pprof != nil {
		ctx, cancel := newCtx(opts.pprofTimeout)
		err := opts.pprof.Stop(ctx)
		cancel()
		if err != nil && !errors.Is(err, context.Canceled) {
			logf("[remilia] pprof stop: %v", err)
		}
	}
	if opts.placementWatchDone != nil {
		<-opts.placementWatchDone
	}
	if opts.manager != nil {
		ctx, cancel := newCtx(opts.managerTimeout)
		err := opts.manager.Stop(ctx)
		cancel()
		if err != nil {
			return fmt.Errorf("stop: %w", err)
		}
	}
	return nil
}
