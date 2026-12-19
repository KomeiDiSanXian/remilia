package plugin

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// EventReceiver 是可由 Host 显式分发事件的可选插件实例接口（#424）。
//
// 账号级 WASM 插件通常通过 Engine matcher 接收事件；node/cluster 级外部插件
// 没有独立账号引擎，生产入口会把账号运行时收到的事件通过 Host.DispatchEvent
// 显式分发到这里。实现必须自行按配置过滤事件类型，并保证并发调用安全。
type EventReceiver interface {
	HandlePluginEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error
}

// EventDispatcher 是 Host 可用于跨 scope 事件分发的窄接口。
type EventDispatcher interface {
	DispatchEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error
}

// DispatchEvent 把事件显式分发给本 Host 已加载且实现 EventReceiver 的插件实例。
//
// 分发按插件名排序，保证确定性；未实现接口的普通 Go 插件会被跳过，因此对
// builtin/native 插件完全无影响。每个实例的错误会聚合返回，某个实例失败不会
// 阻止后续实例收到同一事件。已停用/已拆除实例不在实例表中，不会收到事件。
func (h *Host) DispatchEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error {
	if h == nil {
		return errors.New("plugin: nil host")
	}
	if emitter == nil {
		return errors.New("plugin: nil event emitter")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	names := make([]string, 0, len(h.instances))
	for name := range h.instances {
		if !h.disabled[name] {
			names = append(names, name)
		}
	}
	h.mu.Unlock()
	sort.Strings(names)

	var errs []error
	for _, name := range names {
		h.mu.Lock()
		inst := h.instances[name]
		disabled := h.disabled[name]
		h.mu.Unlock()
		if inst == nil || disabled {
			continue
		}
		receiver, ok := inst.(EventReceiver)
		if !ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := receiver.HandlePluginEvent(ctx, ev, emitter); err != nil {
			errs = append(errs, fmt.Errorf("plugin %s: event dispatch: %w", name, err))
		}
	}
	return errors.Join(errs...)
}
