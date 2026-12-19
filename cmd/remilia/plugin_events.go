package main

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// nodeClusterEventRouter 把账号运行时事件按顺序分发给 node Host 与当前
// cluster leader Host（#424）。每个 Host 的 DispatchEvent 只会分发给实现
// plugin.EventReceiver 的已加载外部插件实例；普通 builtin/native 插件被跳过。
type nodeClusterEventRouter struct {
	node    *plugin.Host
	cluster atomic.Pointer[plugin.Host]
}

var _ plugin.EventDispatcher = (*nodeClusterEventRouter)(nil)

// DispatchEvent 实现 plugin.EventDispatcher。
func (r *nodeClusterEventRouter) DispatchEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error {
	if r == nil {
		return nil
	}
	var errs []error
	if r.node != nil {
		if err := r.node.DispatchEvent(ctx, ev, emitter); err != nil {
			errs = append(errs, err)
		}
	}
	if cluster := r.cluster.Load(); cluster != nil {
		if err := cluster.DispatchEvent(ctx, ev, emitter); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
