package plugin

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

type dispatchInvocationKey struct{}

// dispatchInvocation 表示一次在途的 EventReceiver 分发调用；Host 据此在
// Disable/Reload/Stop 拆除实例前等待分发排空（#914）。
type dispatchInvocation struct {
	host      *Host
	name      string
	goroutine uint64
	idle      chan struct{}
	parent    *dispatchInvocation
}

func dispatchInvocationFromContext(ctx context.Context, target *dispatchInvocation) bool {
	if ctx == nil || target == nil || target.goroutine != currentGoroutineID() {
		return false
	}
	inv, _ := ctx.Value(dispatchInvocationKey{}).(*dispatchInvocation)
	for inv != nil {
		if inv == target {
			return true
		}
		inv = inv.parent
	}
	return false
}

func (h *Host) finishDispatchInvocation(inv *dispatchInvocation) {
	h.mu.Lock()
	if active := h.dispatchActive[inv.name]; active != nil {
		delete(active, inv)
		if len(active) == 0 {
			delete(h.dispatchActive, inv.name)
		}
	}
	if stack := h.dispatchStacks[inv.goroutine]; len(stack) > 0 {
		for i, s := range slices.Backward(stack) {
			if s != inv {
				continue
			}
			stack = append(stack[:i], stack[i+1:]...)
			break
		}
		if len(stack) == 0 {
			delete(h.dispatchStacks, inv.goroutine)
		} else {
			h.dispatchStacks[inv.goroutine] = stack
		}
	}
	close(inv.idle)
	h.mu.Unlock()
}

// dispatchMarkerCurrent 报告 ctx 携带的 Dispatch invocation 标记是否属于
// 当前 goroutine 正在执行的最内层 Dispatch handler（#914）。
func (h *Host) dispatchMarkerCurrent(ctx context.Context, goID uint64) bool {
	if h == nil || ctx == nil || goID == 0 {
		return false
	}
	inv, _ := ctx.Value(dispatchInvocationKey{}).(*dispatchInvocation)
	if inv == nil || inv.goroutine != goID {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	stack := h.dispatchStacks[goID]
	if len(stack) == 0 {
		return false
	}
	top := stack[len(stack)-1]
	for cur := inv; cur != nil; cur = cur.parent {
		if cur == top {
			return true
		}
	}
	return false
}

// currentGoroutineHasDispatchInvocation 报告当前 goroutine 是否正在执行本
// Host 的 DispatchEvent handler（#914）。
func (h *Host) currentGoroutineHasDispatchInvocation() bool {
	if h == nil {
		return false
	}
	goID := currentGoroutineID()
	if goID == 0 {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, active := range h.dispatchActive {
		for inv := range active {
			if inv.goroutine == goID {
				return true
			}
		}
	}
	return false
}

// waitDispatchIdle 等待某个插件名的所有在途 DispatchEvent 调用退出；ctx 取消
// 时返回 ctx.Err()。若调用栈来自该调用本身（ctx 携带当前 invocation），跳过
// 自身以避免同步回调内自死锁（与 Bus.waitOwnerIdle 的 #608 语义一致）。
func (h *Host) waitDispatchIdle(ctx context.Context, name string) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	var waits []<-chan struct{}
	for inv := range h.dispatchActive[name] {
		if dispatchInvocationFromContext(ctx, inv) {
			continue
		}
		waits = append(waits, inv.idle)
	}
	h.mu.Unlock()
	if len(waits) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, ch := range waits {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// DispatchEvent 把事件显式分发给本 Host 已加载且实现 EventReceiver 的插件实例。
//
// 分发按插件名排序，保证确定性；未实现接口的普通 Go 插件会被跳过，因此对
// builtin/native 插件完全无影响。每个实例的错误会聚合返回，某个实例失败不会
// 阻止后续实例收到同一事件。已停用/已拆除实例不在实例表中，不会收到事件。
// #914：分发开始前在锁内登记在途调用；排空/拆除期间拒绝新分发，Teardown/Stop
// 会等待所有在途调用结束后再销毁实例。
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
	if !h.prepared {
		h.mu.Unlock()
		return nil
	}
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
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		h.mu.Lock()
		if !h.prepared || h.disabled[name] || h.dispatchQuiescing[name] {
			h.mu.Unlock()
			continue
		}
		inst := h.instances[name]
		if inst == nil {
			h.mu.Unlock()
			continue
		}
		receiver, ok := inst.(EventReceiver)
		if !ok {
			h.mu.Unlock()
			continue
		}
		parent, _ := ctx.Value(dispatchInvocationKey{}).(*dispatchInvocation)
		inv := &dispatchInvocation{
			host:      h,
			name:      name,
			goroutine: currentGoroutineID(),
			idle:      make(chan struct{}),
			parent:    parent,
		}
		if h.dispatchActive == nil {
			h.dispatchActive = make(map[string]map[*dispatchInvocation]struct{})
		}
		active := h.dispatchActive[name]
		if active == nil {
			active = make(map[*dispatchInvocation]struct{})
			h.dispatchActive[name] = active
		}
		active[inv] = struct{}{}
		if inv.goroutine != 0 {
			if h.dispatchStacks == nil {
				h.dispatchStacks = make(map[uint64][]*dispatchInvocation)
			}
			h.dispatchStacks[inv.goroutine] = append(h.dispatchStacks[inv.goroutine], inv)
		}
		h.mu.Unlock()

		callCtx := context.WithValue(ctx, dispatchInvocationKey{}, inv)
		err := func() error {
			defer h.finishDispatchInvocation(inv)
			return receiver.HandlePluginEvent(callCtx, ev, emitter)
		}()
		if err != nil {
			errs = append(errs, fmt.Errorf("plugin %s: event dispatch: %w", name, err))
		}
	}
	return errors.Join(errs...)
}
