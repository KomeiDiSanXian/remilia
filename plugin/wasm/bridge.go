package wasm

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// isSupportedEventKind 报告 kind 是否可配置。
//
// 这里刻意排除 event.KindUnknown：配置里的拼写错误应该在启动时失败，而不是
// 悄悄注册一个永远不会命中的 matcher。
func isSupportedEventKind(kind event.Kind) bool {
	switch kind {
	case event.KindPrivateMessage,
		event.KindGroupMessage,
		event.KindGuildMessage,
		event.KindNotice,
		event.KindRequest,
		event.KindSystem,
		event.KindInteraction,
		event.KindReaction,
		event.KindMemberJoin,
		event.KindMemberLeave,
		event.KindMemberUpdate,
		event.KindMessageUpdate,
		event.KindMessageDelete,
		event.KindBotAdded,
		event.KindBotRemoved,
		event.KindFriendAdded,
		event.KindFriendRemoved,
		event.KindMsgPermission,
		event.KindChannelChange,
		event.KindGuildChange,
		event.KindMessageAudit,
		event.KindSynthetic:
		return true
	default:
		return false
	}
}

// DefaultEventKinds 返回未配置 events 时投递给 WASM 插件的事件类型。
func DefaultEventKinds() []event.Kind {
	return []event.Kind{
		event.KindGroupMessage,
		event.KindPrivateMessage,
		event.KindGuildMessage,
		event.KindInteraction,
	}
}

// ParseEventKinds 解析 external_plugins[].events。
//
// 空列表表示使用 DefaultEventKinds；重复项会被去重。未知事件类型返回
// ErrInvalidEventKind，避免配置拼写错误被静默忽略。
func ParseEventKinds(values []string) ([]event.Kind, error) {
	if len(values) == 0 {
		return DefaultEventKinds(), nil
	}
	out := make([]event.Kind, 0, len(values))
	for _, raw := range values {
		kind := event.Kind(strings.TrimSpace(raw))
		if !isSupportedEventKind(kind) {
			return nil, fmt.Errorf("%w: %q", ErrInvalidEventKind, raw)
		}
		if slices.Contains(out, kind) {
			continue
		}
		out = append(out, kind)
	}
	return out, nil
}

// attachEngine 为配置的事件类型注册 matcher。
//
// 注册发生在 Descriptor.Setup 内，Host 已通过 SetRegistrationGroup 把 matcher
// 绑定到插件分组：Reload/Disable 时 Host 的 RemoveGroup 会一并清理。
// matcher 不调用 Block()，其他插件仍会收到同一事件。
func (p *Plugin) attachEngine(eng *engine.Engine) {
	if eng == nil {
		return
	}
	for _, kind := range p.opts.Events {
		id := "wasm:" + p.manifest.Name + ":" + string(kind)
		eng.On(kind).ID(id).Handle(func(c *engine.Context) error {
			return p.dispatch(c)
		})
	}
}

// dispatch 是引擎 handler：调用 guest 并把效果转交引擎的 emit 路径。
//
// event/command 操作下 chat 默认固定为触发事件的会话（#186 兼容，guest 填写
// 的 chat 被忽略）；effect.proactive=true 时允许显式跨会话目标。Target/Action/
// Message（含 Markdown/Buttons/Embeds/Forward/Stream/Duration 等）原样保留；
// 效果 ID/DedupKey/ShardKey/ReplyTo/Ordinal 由宿主补齐并校验，最终由引擎按
// handler 身份生成可提交效果，进入正常 runtime/outbox 路径。
func (p *Plugin) dispatch(c *engine.Context) error {
	if c == nil {
		return fmt.Errorf("plugin %s: nil engine context", p.manifest.Name)
	}
	req, norm := p.eventRequest(c.Event())
	effects, err := p.invoke(c.Context(), req, norm)
	if err != nil {
		// guest 的 error 字段/协议错误作为 handler error 返回，由引擎包装成
		// HandlerError 并进入运行时的 DLQ；不 panic，也不影响后续事件。
		return err
	}
	return p.emitEngineEffects(c, effects)
}

func (p *Plugin) emitEngineEffects(c *engine.Context, effects []effect.Effect) error {
	if len(effects) == 0 {
		return nil
	}
	errs := make([]error, 0, len(effects))
	for i, eff := range effects {
		var err error
		if eff.Target != "" {
			err = c.EmitToTarget(eff.Chat, eff.Target, eff.Action, eff.Message)
		} else {
			err = c.EmitTo(eff.Chat, eff.Action, eff.Message)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("wasm plugin %s: effect[%d]: %w", p.manifest.Name, i, err))
		}
	}
	return errors.Join(errs...)
}
