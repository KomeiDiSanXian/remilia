package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// DefaultInteractionTTL 是 OnInteraction 未指定 TTL 时的默认有效期。
const DefaultInteractionTTL = 10 * time.Minute

// ErrInteractionServiceMissing 表示当前 Engine 没有配置交互回调服务。
//
// 分发版入口由 builtin/interactions 插件注入 interaction.Router；嵌入式使用
// 需要自行调用 Engine.SetInteractionService。
var ErrInteractionServiceMissing = errors.New("engine: interaction service is not configured")

// 可恢复交互 handler 描述符的 schema 版本与错误（#559）。
const (
	// InteractionHandlerDescriptorVersion 是当前受支持的持久化 handler 描述符版本。
	InteractionHandlerDescriptorVersion = 1

	maxInteractionDescriptorKindLen   = 64
	maxInteractionDescriptorParams    = 32
	maxInteractionDescriptorKeyLen    = 64
	maxInteractionDescriptorValueLen  = 4096
	maxInteractionDescriptorTotalSize = 16 << 10
)

var (
	// ErrInteractionDescriptorInvalid 表示 handler 描述符缺字段、类型/长度非法。
	ErrInteractionDescriptorInvalid = errors.New("engine: invalid interaction handler descriptor")
	// ErrInteractionDescriptorUnsupported 表示 handler 描述符 schema 版本不受支持。
	ErrInteractionDescriptorUnsupported = errors.New("engine: unsupported interaction handler descriptor version")
	// ErrInteractionHandlerNotRegistered 表示描述符 kind 在当前进程没有注册解析工厂。
	ErrInteractionHandlerNotRegistered = errors.New("engine: interaction handler kind is not registered")
)

// InteractionHandlerDescriptor 是随交互 token 持久化的稳定 handler 描述符。
//
// 它只保存跨重启重建 handler 所需的最小、可校验数据（kind + 有界字符串参数），
// 绝不序列化 Go 闭包。Version 必须等于 InteractionHandlerDescriptorVersion；
// 旧的没有描述符的记录仍可读取，但点击时按 ErrNoHandler 安全拒绝（#559）。
type InteractionHandlerDescriptor struct {
	Version int               `json:"version"`
	Kind    string            `json:"kind"`
	Params  map[string]string `json:"params,omitempty"`
}

// Validate 校验描述符 schema 版本、kind 与参数边界；错误可被 errors.Is 识别。
func (d InteractionHandlerDescriptor) Validate() error {
	if d.Version != InteractionHandlerDescriptorVersion {
		return fmt.Errorf("%w: got %d want %d", ErrInteractionDescriptorUnsupported, d.Version, InteractionHandlerDescriptorVersion)
	}
	if !validDescriptorIdentifier(d.Kind, maxInteractionDescriptorKindLen) {
		return fmt.Errorf("%w: kind is empty, too long, or contains invalid characters", ErrInteractionDescriptorInvalid)
	}
	if len(d.Params) > maxInteractionDescriptorParams {
		return fmt.Errorf("%w: too many params (%d > %d)", ErrInteractionDescriptorInvalid, len(d.Params), maxInteractionDescriptorParams)
	}
	total := len(d.Kind)
	for key, value := range d.Params {
		if !validDescriptorIdentifier(key, maxInteractionDescriptorKeyLen) {
			return fmt.Errorf("%w: param key is empty, too long, or invalid", ErrInteractionDescriptorInvalid)
		}
		if len(value) > maxInteractionDescriptorValueLen || !utf8.ValidString(value) {
			return fmt.Errorf("%w: param %q value is too long or invalid UTF-8", ErrInteractionDescriptorInvalid, key)
		}
		for i := 0; i < len(value); i++ {
			if value[i] == 0 {
				return fmt.Errorf("%w: param %q value contains NUL", ErrInteractionDescriptorInvalid, key)
			}
		}
		total += len(key) + len(value)
	}
	if total > maxInteractionDescriptorTotalSize {
		return fmt.Errorf("%w: descriptor too large (%d > %d bytes)", ErrInteractionDescriptorInvalid, total, maxInteractionDescriptorTotalSize)
	}
	return nil
}

func validDescriptorIdentifier(value string, maxLen int) bool {
	if value == "" || len(value) > maxLen || strings.TrimSpace(value) != value {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '.', '_', '-', '/', ':':
			continue
		}
		return false
	}
	return true
}

func cloneInteractionHandlerDescriptor(in *InteractionHandlerDescriptor) *InteractionHandlerDescriptor {
	if in == nil {
		return nil
	}
	out := *in
	if in.Params != nil {
		out.Params = make(map[string]string, len(in.Params))
		maps.Copy(out.Params, in.Params)
	}
	return &out
}

// ResumableInteractionHandlerFactory 在点击持久化 token 时按描述符重建 handler。
//
// 工厂可返回包装 ErrInteractionDescriptorInvalid/Unsupported 的错误表示描述符
// 或持久化状态损坏（按无 handler 安全拒绝）；返回其它错误视为存储/系统错误。
type ResumableInteractionHandlerFactory func(ctx context.Context, desc InteractionHandlerDescriptor) (InteractionHandler, error)

// RegisterResumableInteractionHandler 注册/替换当前 Engine 共享的 kind 解析工厂。
//
// 工厂注册在 Engine（而非某个 Router 实例）上，因此 interactions Router 重载或
// 重建后仍可解析已注册 kind；同一 kind 后注册者覆盖（用于插件生命周期重载）。
func (e *Engine) RegisterResumableInteractionHandler(kind string, factory ResumableInteractionHandlerFactory) error {
	if e == nil || e.engineCore == nil {
		return errors.New("engine: nil engine")
	}
	if !validDescriptorIdentifier(kind, maxInteractionDescriptorKindLen) {
		return fmt.Errorf("%w: kind %q is invalid", ErrInteractionDescriptorInvalid, kind)
	}
	if factory == nil {
		e.resumableMu.Lock()
		delete(e.resumable, kind)
		e.resumableMu.Unlock()
		return nil
	}
	e.resumableMu.Lock()
	if e.resumable == nil {
		e.resumable = make(map[string]ResumableInteractionHandlerFactory)
	}
	e.resumable[kind] = factory
	e.resumableMu.Unlock()
	return nil
}

// ResumableInteractionHandler 查询 kind 的解析工厂。
func (e *Engine) ResumableInteractionHandler(kind string) (ResumableInteractionHandlerFactory, bool) {
	if e == nil || e.engineCore == nil || kind == "" {
		return nil, false
	}
	e.resumableMu.RLock()
	factory, ok := e.resumable[kind]
	e.resumableMu.RUnlock()
	return factory, ok
}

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
	// HandlerDescriptor 可选地声明可恢复 handler 描述符（#559）；nil 时回退旧的
	// 进程内闭包语义（重启后 ErrNoHandler）。
	HandlerDescriptor *InteractionHandlerDescriptor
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
	return c.registerInteraction("", nil, h, ttl)
}

// OnInteractionChoice 注册一个带业务值的单次交互回调。
//
// 与 OnInteraction 相同，但点击后 handler 收到的 value 是给定值而不是 token，
// 因此插件可以把“按钮”和“业务选项”解耦，无需解析按钮文本。多个选项就是多次
// 调用（或使用 interaction.AwaitChoice）。
func (c *Context) OnInteractionChoice(value string, h InteractionHandler, ttl time.Duration) (string, error) {
	return c.registerInteraction(value, nil, h, ttl)
}

// OnInteractionResumable 注册带持久化 handler 描述符的单次交互回调（#559）。
//
// 点击发生在 Router/Host 重启后时，Router 使用描述符 kind 在 Engine 注册的
// 解析工厂重建 handler；描述符非法返回 typed validation error。
func (c *Context) OnInteractionResumable(desc InteractionHandlerDescriptor, h InteractionHandler, ttl time.Duration) (string, error) {
	if err := desc.Validate(); err != nil {
		return "", err
	}
	cloned := cloneInteractionHandlerDescriptor(&desc)
	return c.registerInteraction("", cloned, h, ttl)
}

// OnInteractionChoiceResumable 注册带业务值与持久化描述符的单次交互回调（#559）。
func (c *Context) OnInteractionChoiceResumable(value string, desc InteractionHandlerDescriptor, h InteractionHandler, ttl time.Duration) (string, error) {
	if err := desc.Validate(); err != nil {
		return "", err
	}
	cloned := cloneInteractionHandlerDescriptor(&desc)
	return c.registerInteraction(value, cloned, h, ttl)
}

func (c *Context) registerInteraction(value string, desc *InteractionHandlerDescriptor, h InteractionHandler, ttl time.Duration) (string, error) {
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
		Chat:              c.data.ev.Chat.ID,
		User:              c.data.ev.Sender.ID,
		Handler:           c.HandlerID(),
		Payload:           value,
		TTL:               ttl,
		SingleUse:         true,
		HandlerDescriptor: cloneInteractionHandlerDescriptor(desc),
	}
	return svc.RegisterInteraction(c.Context(), c.data.ev, spec, h)
}
