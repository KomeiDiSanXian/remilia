// Package interaction 提供交互按钮回调 token 的持久化注册表与路由。
//
// 发送按钮时先注册一个 token（写入 state.Store），把 token 放进
// effect.Button.ID；用户点击后平台产生 KindInteraction 事件，Router 按 token
// 找到记录，校验会话/用户/TTL，按单次使用语义消费，再把业务值交给注册的
// handler。插件不再需要解析按钮文本，也不需要自己维护过期与重放。
//
// 生命周期分两层：
//
//   - 记录（Record）持久化在 state.Store 的 interaction namespace；token 与
//     chat/user 绑定、过期时间、是否单次使用、消费时间都在 backend 里。进程
//     重启后未知/过期/重放点击仍然能被确定性拒绝。
//   - handler 闭包是进程内的，不能跨重启恢复。重启后已持久化 token 的点击
//     返回 ErrNoHandler，不会误消费记录；需要跨重启续接的流程应把状态放进
//     fsm 会话（AwaitChoice 就是这样做的）。
package interaction

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	// Namespace 是 Registry 使用的 state.Store 命名空间。
	Namespace = "interaction"
	// DefaultTTL 是未指定有效期时的 token 生命周期。
	DefaultTTL = 10 * time.Minute
	// tokenBytes 是随机 token 的原始字节数；base64url 编码后为 22 个字符，
	// 远小于 Telegram callback_data 的 64 字节上限。
	tokenBytes = 16
	// casRetries 是 Consume 在 CAS 冲突时的最大重试次数。
	casRetries = 4
)

var (
	// ErrUnknown 表示 token 从未注册（或记录已被后端清理）。
	ErrUnknown = errors.New("interaction: unknown token")
	// ErrExpired 表示 token 已超过记录中的过期时间。
	ErrExpired = errors.New("interaction: token expired")
	// ErrWrongUser 表示点击者与记录绑定的用户不一致（含点击者身份缺失）。
	ErrWrongUser = errors.New("interaction: token belongs to another user")
	// ErrWrongChat 表示点击发生会话与记录绑定的会话不一致（含会话缺失）。
	ErrWrongChat = errors.New("interaction: token belongs to another chat")
	// ErrReplayed 表示单次使用的 token 已经被消费过。
	ErrReplayed = errors.New("interaction: token already consumed")
	// ErrNoHandler 表示记录存在且仍然有效，但当前进程没有注册 handler。
	//
	// 这是重启后的正常状态：记录持久化在 state.Store，闭包不能持久化。
	// Router 不会在缺 handler 时消费记录。
	ErrNoHandler = errors.New("interaction: no handler registered in this process")
	// ErrChoiceStale 表示 AwaitChoice 按钮对应的提示代次/选项已失效（文本兜底
	// 已解决、被新提示替换或待选数据损坏）；点击被安全拒绝且不会修改 FSM 状态。
	ErrChoiceStale = errors.New("interaction: choice prompt is stale")
	// ErrInvalidHandlerDescriptor 是持久化 handler 描述符损坏/非法（#559）。
	ErrInvalidHandlerDescriptor = engine.ErrInteractionDescriptorInvalid
	// ErrUnsupportedHandlerDescriptor 是描述符 schema 版本不受支持（#559）。
	ErrUnsupportedHandlerDescriptor = engine.ErrInteractionDescriptorUnsupported
	// ErrHandlerKindUnregistered 表示描述符 kind 没有注册解析工厂（#559）。
	ErrHandlerKindUnregistered = engine.ErrInteractionHandlerNotRegistered
)

// HandlerDescriptor 是随 token 记录持久化的可恢复 handler 描述符（#559）。
type HandlerDescriptor = engine.InteractionHandlerDescriptor

const (
	// HandlerDescriptorVersion 是当前受支持的持久化描述符 schema 版本。
	HandlerDescriptorVersion = engine.InteractionHandlerDescriptorVersion
	// HandlerKindChoice 是 AwaitChoice/AwaitInteraction 选项 token 使用的内建
	// 可恢复 handler kind；参数 `machine` 是目标 FSM 机名。
	HandlerKindChoice = "choice"
)

// Record 是一个持久化的交互回调 token。
type Record struct {
	// Token 是写入 effect.Button.ID 的回调标识。
	Token string `json:"token"`
	// Tenant/Platform/Account 是注册时的账号标识，仅用于审计与诊断。
	Tenant   string `json:"tenant,omitempty"`
	Platform string `json:"platform,omitempty"`
	Account  string `json:"account,omitempty"`
	// Chat 与 User 是绑定的会话与用户；为空表示不校验该维度。
	Chat string `json:"chat,omitempty"`
	User string `json:"user,omitempty"`
	// Handler 是发起注册的稳定 handler ID（engine.Context.HandlerID）。
	Handler string `json:"handler,omitempty"`
	// Payload 是点击后交给业务 handler 的值；为空时 Router 传入 token 本身，
	// 兼容“按钮 ID 就是业务值”的旧插件。
	Payload string `json:"payload,omitempty"`
	// Expires 是 token 的绝对过期时间；零值表示不按时间过期（不推荐）。
	Expires time.Time `json:"expires,omitzero"`
	// SingleUse 为 true 时 token 只能成功消费一次。
	SingleUse bool `json:"single_use,omitzero"`
	// ConsumedAt 是单次 token 的消费时间；多击 token 始终为零值。
	ConsumedAt time.Time `json:"consumed_at,omitzero"`
	// InteractionID 是消费该 token 的平台交互 ID（审计/去重诊断）。
	InteractionID string `json:"interaction_id,omitempty"`
	// ChoiceGeneration 是 AwaitChoice 提示的唯一代次（仅选择按钮 token 设置）。
	ChoiceGeneration string `json:"choice_generation,omitempty"`
	// ChoiceIndex 是选项在当次提示中的下标（从 0 开始，仅选择按钮 token 设置）。
	ChoiceIndex int `json:"choice_index,omitempty"`
	// ChoiceLabel 是选项显示文字（仅选择按钮 token 设置，供跨重启回复使用）。
	ChoiceLabel string `json:"choice_label,omitempty"`
	// HandlerDescriptor 是 schema 版本化的可恢复 handler 描述符（#559）；nil 表示
	// 旧的进程内 handler 语义（重启后 ErrNoHandler）。描述符本身不携带 Go 闭包。
	HandlerDescriptor *HandlerDescriptor `json:"handler_descriptor,omitempty"`
	// descriptorErr 记录持久化记录中 handler_descriptor 字段 JSON 畸形/类型错误；
	// 不序列化，由 Router 在点击时作为 typed ErrNoHandler 安全拒绝（#559）。
	descriptorErr error
}

// UnmarshalJSON 解码持久化记录：#559 允许描述符字段单独损坏时仍保留记录其余
// 有效性信息，由 Router 将该畸形描述符按 ErrInvalidHandlerDescriptor 拒绝，而
// 不是把整个 token 当成未知或执行错误 handler。
func (r *Record) UnmarshalJSON(data []byte) error {
	if r == nil {
		return errors.New("interaction: nil record")
	}
	var raw map[string]jsonx.RawMessage
	if err := jsonx.Unmarshal(data, &raw); err != nil {
		return err
	}
	descRaw, hasDesc := raw["handler_descriptor"]
	if hasDesc {
		delete(raw, "handler_descriptor")
	}
	core, err := jsonx.Marshal(raw)
	if err != nil {
		return err
	}
	type recordAlias Record
	var decoded recordAlias
	if err := jsonx.Unmarshal(core, &decoded); err != nil {
		return err
	}
	*r = Record(decoded)
	r.HandlerDescriptor = nil
	r.descriptorErr = nil
	if hasDesc && len(descRaw) > 0 && string(descRaw) != "null" {
		var desc HandlerDescriptor
		if err := jsonx.Unmarshal(descRaw, &desc); err != nil {
			r.descriptorErr = fmt.Errorf("%w: decode handler descriptor: %v", ErrInvalidHandlerDescriptor, err)
			return nil
		}
		r.HandlerDescriptor = &desc
	}
	return nil
}

// Expired 报告记录在 now 时刻是否已过期。
func (r Record) Expired(now time.Time) bool {
	return !r.Expires.IsZero() && !now.Before(r.Expires)
}

// Claim 是一次点击带来的绑定校验参数。
type Claim struct {
	// Chat 是点击发生的会话；为空时拒绝已绑定会话的 token。
	Chat string
	// User 是点击者；为空时拒绝已绑定用户的 token。
	User string
	// InteractionID 是平台交互 ID，写入记录用于审计。
	InteractionID string
}

// NewToken 生成 16 字节随机的 base64url token（无填充）。
func NewToken() (string, error) {
	var buf [tokenBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// Key 返回 token 在 state.Store 中的键。
func Key(token string) string { return "token:" + token }

// tokenFromEventKeys 是各平台适配器可能写入 Segment.Extra 的回调键。
//
// 文本段仍然是主路径（Discord custom_id、Telegram callback_data、QQ button_data、
// Satori button id、企业微信 event_key 都会被解码成文本）；Extra 是精确来源，
// 优先级更高，避免正文里混入其它文本时取错。
// #855：QQ 互动事件同时暴露 button_id（按钮标识）与 button_data（回调数据），
// button_data 才是可路由 token，必须优先于 button_id。
var tokenFromEventKeys = [...]string{"callback_data", "custom_id", "button_data", "button_id", "event_key"}

// TokenFromEvent 从交互事件中提取回调 token。
//
// 先看 Segment.Extra 中的平台回调键，再退回正文的第一个空白分隔字段。
// 找不到时返回空字符串（调用方应视为无法路由，而不是当成未知 token）。
func TokenFromEvent(ev event.Event) string {
	for _, seg := range ev.Segments {
		for _, key := range tokenFromEventKeys {
			raw, ok := seg.Extra[key]
			if !ok || len(raw) == 0 {
				continue
			}
			var value string
			if jsonx.Unmarshal(raw, &value) == nil && value != "" {
				return value
			}
		}
	}
	content := event.Content(ev)
	if fields := strings.Fields(content); len(fields) > 0 {
		return fields[0]
	}
	return ""
}

// InteractionID 返回用于重复投递去重的平台交互 ID。
//
// Event.NativeID 是平台消息/交互 ID，Event.DedupKey 是入口幂等键（重投不变）。
// 两者组合能同时满足“同一投递重试视为重复”和“同一条消息上的不同点击是不同
// 交互”：Telegram/Satori 的 NativeID 是消息 ID，多次点击相同消息时只有
// DedupKey 能区分。
func InteractionID(ev event.Event) string {
	switch {
	case ev.NativeID != "" && ev.DedupKey != "":
		return ev.NativeID + "|" + ev.DedupKey
	case ev.NativeID != "":
		return ev.NativeID
	default:
		return ev.DedupKey
	}
}

// Outcome 是 Router 对一次交互事件的处理结果。
type Outcome string

const (
	// OutcomeHandled 表示 handler 成功执行。
	OutcomeHandled Outcome = "handled"
	// OutcomeFailed 表示 handler 执行失败（返回值带错误）。
	OutcomeFailed Outcome = "failed"
	// OutcomeIgnored 表示事件不是 KindInteraction。
	OutcomeIgnored Outcome = "ignored"
	// OutcomeNoToken 表示交互事件里没有可提取的回调 ID（如斜杠命令参数）。
	OutcomeNoToken Outcome = "no_token"
	// OutcomeUnknown 表示 token 未注册。
	OutcomeUnknown Outcome = "unknown"
	// OutcomeExpired 表示 token 已过期。
	OutcomeExpired Outcome = "expired"
	// OutcomeWrongUser 表示点击者不匹配。
	OutcomeWrongUser Outcome = "wrong_user"
	// OutcomeWrongChat 表示点击会话不匹配。
	OutcomeWrongChat Outcome = "wrong_chat"
	// OutcomeReplayed 表示单次 token 已被消费。
	OutcomeReplayed Outcome = "replayed"
	// OutcomeDuplicate 表示同一平台交互 ID 的重复投递。
	OutcomeDuplicate Outcome = "duplicate"
	// OutcomeNoHandler 表示记录有效但当前进程没有 handler。
	OutcomeNoHandler Outcome = "no_handler"
	// OutcomeStale 表示 AwaitChoice 按钮所属提示已被解决/替换或待选数据失效；
	// 点击被拒绝且不修改 FSM 状态。
	OutcomeStale Outcome = "stale"
)

// Result 是 Router.Route 的返回值；拒绝原因在 Outcome/Err 中，不通过 error
// 返回，避免引擎把“用户点错/过期”当成 handler 失败。
type Result struct {
	Handled bool
	Outcome Outcome
	Token   string
	Value   string
	Record  Record
	// Err 是拒绝原因（ErrUnknown/ErrExpired/...）或 handler 错误。
	Err error
}
