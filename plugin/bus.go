package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
)

// 内置生命周期事件的主题。
//
// Host 在生命周期节点同步发布这些事件；订阅者可据此做跨插件联动
// （如权限插件在账号插件加载后刷新缓存）。事件只在配置了 HostConfig.Bus 时发布。
const (
	// TopicPluginLoaded 在插件 Setup 成功（实例可被依赖注入）后发布，负载为 LoadedEvent。
	// Host 在整批 Prepare 成功后按依赖顺序发布；EnablePlugin 成功时也发布。
	TopicPluginLoaded = "plugin.loaded"
	// TopicPluginDisabled 在 DisablePlugin 拆除实例后发布，负载为 DisabledEvent。
	// ReloadPlugin 两次失败被标记停用时也会发布。
	TopicPluginDisabled = "plugin.disabled"
	// TopicPluginReloaded 在 ReloadPlugin 成功后发布，负载为 ReloadedEvent。
	TopicPluginReloaded = "plugin.reloaded"
	// TopicPluginDependencyChanged 在依赖插件被 reload/disable/enable 后按依赖方发布，
	// 负载为 DependencyChangedEvent（#308）。每个仍加载的依赖方各收到一条事件；
	// reload/disable 时必选依赖方会被拒绝，因此通知主要面向可选依赖方。
	TopicPluginDependencyChanged = "plugin.dependency.changed"
)

// LoadedEvent 是 TopicPluginLoaded 的负载。
type LoadedEvent struct {
	Name       string     `json:"name"`
	Version    string     `json:"version,omitempty"`
	Scope      Scope      `json:"scope"`
	Generation Generation `json:"generation"`
}

// DisabledEvent 是 TopicPluginDisabled 的负载。
type DisabledEvent struct {
	Name       string     `json:"name"`
	Scope      Scope      `json:"scope"`
	Generation Generation `json:"generation"`
	// Reason 说明停用原因："disabled"（显式停用）、"reload-failed"（重载失败被标记停用）。
	Reason string `json:"reason,omitempty"`
}

// ReloadedEvent 是 TopicPluginReloaded 的负载。
type ReloadedEvent struct {
	Name       string     `json:"name"`
	Version    string     `json:"version,omitempty"`
	Scope      Scope      `json:"scope"`
	Generation Generation `json:"generation"`
	// InPlace 为 true 表示走 Descriptor.Reload 原地重载（实例/matcher 保留）；
	// false 表示走 Teardown + Setup。
	InPlace bool `json:"in_place"`
}

// DependencyChangedEvent 是 TopicPluginDependencyChanged 的负载（#308）。
//
// 依赖方订阅该主题后应先按 Plugin 过滤（Host 会为每个依赖方各发一条），
// 再用 Context.ResolveDep(Name) 重新解析；Present=false 时依赖当前不可用。
type DependencyChangedEvent struct {
	// Plugin 是收到通知的依赖方插件名。
	Plugin string `json:"plugin"`
	// Name 是发生变化（reload/disable/enable）的依赖插件名。
	Name       string     `json:"name"`
	Scope      Scope      `json:"scope"`
	Generation Generation `json:"generation"`
	// Present 表示 Name 当前是否可用：reload/enable 后为 true，disable 或
	// reload 失败后为 false。
	Present bool `json:"present"`
	// Reason 说明变化原因："reloaded"、"disabled"、"enabled" 或 "reload-failed"。
	Reason string `json:"reason,omitempty"`
}

// Handler 是事件订阅函数。ctx 是发布者传入的 context，payload 是发布的事件负载。
// 返回 error 表示处理失败（Publish 会把它聚合后返回给发布者，不会中断其它订阅者）。
type Handler func(ctx context.Context, payload any) error

// Bus 是进程内同步事件总线。
//
// 语义：
//   - 同一主题的订阅者按订阅顺序同步调用；Publish 返回时所有处理已完成；
//   - 单个订阅者 panic 会被恢复为 error，并继续投递给后续订阅者；
//   - 退订函数幂等、并发安全；退订后即使 Publish 已取到快照也不会再调用该订阅者；
//   - 主题为空、handler 为 nil 时订阅返回空操作，Publish 到未订阅主题返回 nil；
//   - nil *Bus 是合法的空总线（Subscribe 返回空操作，Publish 返回 nil），
//     因此插件可以在 ctx.Bus == nil 时安全调用。
//
// Host 会为每个插件派生带所有者前缀的视图（Bus.withOwner），插件 Teardown 时
// Host 调用 closeOwner 一并退订该插件的全部订阅，避免悬挂订阅指向已销毁实例。
type Bus struct {
	core  *busCore
	owner string
	// epoch 是 Host 为一次插件生命周期尝试分配的订阅代次（#358）。
	// 0 表示普通/根总线视图，不参与迟到订阅 fence。
	epoch uint64
}

type busEpochKey struct {
	owner string
	epoch uint64
}

type busCore struct {
	mu   sync.RWMutex
	subs map[string][]*busSubscription
	// closedEpochs 保存已封闭的 (owner, epoch)：之后通过这些 Bus 视图发起
	// 的迟到订阅会被直接丢弃（#358）。
	closedEpochs map[busEpochKey]struct{}
}

type busSubscription struct {
	topic  string
	owner  string
	epoch  uint64
	handle Handler
	closed atomic.Bool
}

// NewBus 创建空事件总线。
func NewBus() *Bus {
	return &Bus{core: &busCore{
		subs:         make(map[string][]*busSubscription),
		closedEpochs: make(map[busEpochKey]struct{}),
	}}
}

// withOwner 返回共享同一份订阅表、但带所有者前缀的 Bus 视图。
func (b *Bus) withOwner(owner string) *Bus {
	if b == nil || b.core == nil {
		return nil
	}
	return &Bus{core: b.core, owner: joinOwner(b.owner, owner), epoch: b.epoch}
}

// withEpoch 返回同一所有者、指定订阅代次的 Bus 视图（#358）。
func (b *Bus) withEpoch(epoch uint64) *Bus {
	if b == nil || b.core == nil {
		return nil
	}
	return &Bus{core: b.core, owner: b.owner, epoch: epoch}
}

func joinOwner(prefix, owner string) string {
	if prefix == "" {
		return owner
	}
	return prefix + "/" + owner
}

// Subscribe 订阅主题，返回幂等的退订函数。
//
// 同一主题的订阅者按订阅顺序接收事件。退订函数可以重复调用，也可以与 Publish
// 并发调用；退订后不会再收到新的投递（已在执行的 handler 不受影响）。
func (b *Bus) Subscribe(topic string, handle func(ctx context.Context, payload any) error) (unsubscribe func()) {
	if b == nil || b.core == nil || handle == nil || topic == "" {
		return func() {}
	}
	sub := &busSubscription{
		topic:  topic,
		owner:  b.owner,
		epoch:  b.epoch,
		handle: handle,
	}
	b.core.mu.Lock()
	if b.epoch != 0 {
		if _, closed := b.core.closedEpochs[busEpochKey{owner: b.owner, epoch: b.epoch}]; closed {
			b.core.mu.Unlock()
			return func() {}
		}
	}
	b.core.subs[topic] = append(b.core.subs[topic], sub)
	b.core.mu.Unlock()
	return func() { b.core.remove(sub) }
}

// Publish 同步投递给主题的所有订阅者，按订阅顺序执行。
//
// 所有订阅者都会收到本次事件；处理错误与 panic 会聚合为 joined error 返回。
// ctx 被取消时停止继续投递，并在返回错误中包含 ctx.Err()。
func (b *Bus) Publish(ctx context.Context, topic string, payload any) error {
	if b == nil || b.core == nil || topic == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b.core.mu.RLock()
	snapshot := append([]*busSubscription(nil), b.core.subs[topic]...)
	b.core.mu.RUnlock()
	if len(snapshot) == 0 {
		return nil
	}
	var errs []error
	for _, sub := range snapshot {
		if sub.closed.Load() {
			continue
		}
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := invokeHandler(sub, ctx, payload); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func invokeHandler(sub *busSubscription, ctx context.Context, payload any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("plugin: bus handler panic on topic %q: %v", sub.topic, r)
		}
	}()
	if err := sub.handle(ctx, payload); err != nil {
		return fmt.Errorf("plugin: bus handler on topic %q: %w", sub.topic, err)
	}
	return nil
}

func (c *busCore) remove(sub *busSubscription) {
	if !sub.closed.CompareAndSwap(false, true) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	list := c.subs[sub.topic]
	for i, item := range list {
		if item != sub {
			continue
		}
		kept := make([]*busSubscription, 0, len(list)-1)
		kept = append(kept, list[:i]...)
		kept = append(kept, list[i+1:]...)
		if len(kept) == 0 {
			delete(c.subs, sub.topic)
		} else {
			c.subs[sub.topic] = kept
		}
		return
	}
}

// closeOwner 退订某个所有者（含其子所有者）的全部订阅，返回退订数量。
// owner 相对于当前 Bus 视图的所有者前缀解析。
func (b *Bus) closeOwner(owner string) int {
	if b == nil || b.core == nil || owner == "" {
		return 0
	}
	owner = joinOwner(b.owner, owner)
	prefix := owner + "/"
	c := b.core
	c.mu.Lock()
	defer c.mu.Unlock()
	removed := 0
	for topic, list := range c.subs {
		kept := make([]*busSubscription, 0, len(list))
		for _, sub := range list {
			if sub.owner != owner && !strings.HasPrefix(sub.owner, prefix) {
				kept = append(kept, sub)
				continue
			}
			if sub.closed.CompareAndSwap(false, true) {
				removed++
			}
		}
		if len(kept) == 0 {
			delete(c.subs, topic)
		} else {
			c.subs[topic] = kept
		}
	}
	return removed
}

// closeOwnerEpoch 封闭某个所有者指定代的订阅视图并退订该代已有订阅（#358）。
//
// 与 closeOwner 不同，它只影响指定 epoch，因此失败的原地 Reload 可以清理新
// 钩子的订阅而保留旧实例的订阅；封闭标记保证迟到 goroutine 之后用同一视图
// Subscribe 也不会再注册。
func (b *Bus) closeOwnerEpoch(owner string, epoch uint64) int {
	if b == nil || b.core == nil || owner == "" || epoch == 0 {
		return 0
	}
	fullOwner := joinOwner(b.owner, owner)
	key := busEpochKey{owner: fullOwner, epoch: epoch}
	c := b.core
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closedEpochs == nil {
		c.closedEpochs = make(map[busEpochKey]struct{})
	}
	c.closedEpochs[key] = struct{}{}
	removed := 0
	for topic, list := range c.subs {
		kept := make([]*busSubscription, 0, len(list))
		for _, sub := range list {
			if sub.owner != fullOwner || sub.epoch != epoch {
				kept = append(kept, sub)
				continue
			}
			if sub.closed.CompareAndSwap(false, true) {
				removed++
			}
		}
		if len(kept) == 0 {
			delete(c.subs, topic)
		} else {
			c.subs[topic] = kept
		}
	}
	return removed
}
