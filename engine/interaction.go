package engine

import (
	"context"
	"errors"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// DefaultInteractionTTL 是 OnInteraction 未指定 TTL 时的默认有效期。
const DefaultInteractionTTL = 10 * time.Minute

// ErrInteractionServiceMissing 表示当前 Engine 没有配置交互回调服务。
//
// 分发版入口由 builtin/interactions 插件注入 interaction.Router；嵌入式使用
// 需要自行调用 Engine.SetInteractionService。
var ErrInteractionServiceMissing = errors.New("engine: interaction service is not configured")

// InteractionSpec 是一次交互回调的注册参数。
type InteractionSpec struct {
	// Chat 与 User 绑定可点击的会话与用户；为空时使用当前事件的会话/发送者。
	Chat string
	User string
	// Handler 是发起注册的稳定 handler ID（Context.HandlerID），用于审计。
	Handler string
	// Payload 是点击后传给回调的值；为空时回调收到 token 本身。
	Payload string
	// TTL 是 token 生命周期；<=0 时使用 DefaultInteractionTTL。
	TTL time.Duration
	// SingleUse 为 true 时 token 只能消费一次。
	SingleUse bool
}

// InteractionHandler 处理一次已校验的交互点击。
//
// c 是交互事件（KindInteraction）的执行上下文：c.Emit/Reply 会回复到点击
// 发生的会话，c.Event().Sender 是点击者。value 是注册时写入 InteractionSpec
// 的 Payload。
type InteractionHandler func(c *Context, value string) error

// InteractionService 注册并分发交互回调。
//
// interaction.Router 是框架内的实现；engine 只依赖这个窄接口，从而避免
// engine 反向依赖交互路由包。RegisterInteraction 返回的 token 应写入
// effect.Button.ID。
type InteractionService interface {
	RegisterInteraction(ctx context.Context, ev event.Event, spec InteractionSpec, h InteractionHandler) (string, error)
	DispatchInteraction(c *Context) (handled bool, err error)
}

// SetInteractionService 注入交互回调服务；传 nil 表示清除。
func (e *Engine) SetInteractionService(svc InteractionService) *Engine {
	e.write.Lock()
	defer e.write.Unlock()
	cur := e.state.Load().(*engineState)
	next := cur.fork()
	next.interactions = svc
	e.state.Store(next)
	return e
}

// InteractionService 返回当前注入的交互回调服务；未配置时返回 nil。
func (e *Engine) InteractionService() InteractionService {
	svc := e.state.Load().(*engineState).interactions
	if svc == nil {
		return nil
	}
	return svc
}

// InteractionService 返回当前 Context 可用的交互回调服务。
func (c *Context) InteractionService() InteractionService {
	if c == nil || c.data == nil {
		return nil
	}
	return c.data.interactions
}

// OnInteraction 注册一个单次交互回调并返回按钮 token。
//
// 例：
//
//	token, err := c.OnInteraction(func(ic *Context, value string) error {
//	    return ic.Reply(event.Segment{Type: event.SegmentText, Text: "收到：" + value})
//	}, 5*time.Minute)
//	if err != nil {
//	    return err
//	}
//	msg.Buttons = append(msg.Buttons, effect.Button{ID: token, Label: "确认"})
//
// token 绑定当前会话与发送者，只能被同一用户在同一会话点击一次；ttl <= 0
// 时使用 DefaultInteractionTTL。未注入 InteractionService 时返回
// ErrInteractionServiceMissing。
func (c *Context) OnInteraction(h InteractionHandler, ttl time.Duration) (string, error) {
	return c.registerInteraction("", h, ttl)
}

// OnInteractionChoice 注册一个带业务值的单次交互回调。
//
// 与 OnInteraction 相同，但点击后 handler 收到的 value 是给定值而不是 token，
// 因此插件可以把“按钮”和“业务选项”解耦，无需解析按钮文本。多个选项就是多次
// 调用（或使用 interaction.AwaitChoice）。
func (c *Context) OnInteractionChoice(value string, h InteractionHandler, ttl time.Duration) (string, error) {
	return c.registerInteraction(value, h, ttl)
}

func (c *Context) registerInteraction(value string, h InteractionHandler, ttl time.Duration) (string, error) {
	if c == nil || c.data == nil {
		return "", ErrInteractionServiceMissing
	}
	svc := c.data.interactions
	if svc == nil {
		return "", ErrInteractionServiceMissing
	}
	if h == nil {
		return "", errors.New("engine: interaction handler is nil")
	}
	if ttl <= 0 {
		ttl = DefaultInteractionTTL
	}
	spec := InteractionSpec{
		Chat:      c.data.ev.Chat.ID,
		User:      c.data.ev.Sender.ID,
		Handler:   c.HandlerID(),
		Payload:   value,
		TTL:       ttl,
		SingleUse: true,
	}
	return svc.RegisterInteraction(c.data.std, c.data.ev, spec, h)
}
