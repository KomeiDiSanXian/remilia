// Package effect 定义处理器产出的效果（发送、编辑、撤回、回应）。
package effect

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// Action 是效果类型。
type Action string

const (
	ActionSend   Action = "send"
	ActionEdit   Action = "edit"
	ActionDelete Action = "delete"
	ActionReact  Action = "react"
	ActionMute   Action = "mute"
	ActionKick   Action = "kick"
)

// Message 是平台无关的出站消息。
type Message struct {
	// MarkdownTemplate 使用平台模板发送 Markdown（目前 QQ 官方支持
	// custom_template_id + params）。与 Markdown 正文互斥。
	MarkdownTemplate *MarkdownTemplate `json:"markdown_template,omitempty"`
	// ARK 是 QQ 官方 ARK 模板卡片（typed extra，目前仅 QQ 支持）。
	//
	// 这是刻意保留的平台专属例外：ARK 没有其他平台的等价物，若强行做成
	// 通用 Card 只会得到无法映射的字段。不支持的平台必须忽略 ARK，并按
	// Markdown / Segments / Embeds 降级。
	ARK *ARKCard `json:"ark,omitempty"`
	// Stream 非空时表示本消息是一条流式消息的一个分片（#184）。
	//
	// 正文仍在 Segments/Markdown 中，且必须是“截至本分片的累计快照”，不是
	// 增量：同一 (ID, Seq) 的分片携带的是同一条流式消息到此为止的完整正文。
	// 这样中间分片丢失、乱序或平台不支持流式时，仍能以最终快照为准渲染完整
	// 内容。支持流式的适配器用平台原生流式消息替换/刷新同一条气泡；
	// 不支持的适配器只发送 Final 分片（见 transport.StreamFallback）。
	Stream *StreamSpec `json:"stream,omitempty"`
	// Card 是图文链接卡片（目前 QQ 官方映射为 msg_type=8 tuwen 卡片）。
	// 不支持的平台忽略；不能与 ARK/Markdown/media 同时在 QQ 发送。
	Card *LinkCard `json:"card,omitempty"`
	// Markdown 是 Markdown 正文。支持的平台按 Markdown 渲染；不支持的平台
	// 应使用 Segments 或 PlainTextFromMarkdown 降级为纯文本。两者同时存在时
	// Markdown 优先，Segments 作为可降级正文。
	Markdown string `json:"markdown,omitempty"`
	// MessageID 是编辑/撤回/回应的目标消息 ID。
	MessageID string `json:"message_id,omitempty"`
	// MediaHash 是消息级媒体内容引用（#238）；多个媒体段时以各段的
	// Segment.MediaHash 为准，这里只保存第一个媒体段的 hash，便于不支持
	// 多媒体的平台快速定位缓存对象。effect/outbox 只持久化 hash，不含字节。
	MediaHash string          `json:"media_hash,omitempty"`
	Segments  []event.Segment `json:"segments,omitempty"`
	// Forward 非空时表示发送合并转发：每个节点是一条独立消息，顺序即展示顺序。
	// 支持的平台（如 OneBot）发送合并转发；不支持的平台可以忽略或按文本降级。
	// Forward 与 Segments 可以同时存在，适配器按自身能力选择一种发送方式。
	Forward []ForwardNode `json:"forward,omitempty"`
	// Buttons 是交互按钮；不支持的平台忽略或降级。
	Buttons []Button `json:"buttons,omitempty"`
	// Embeds 是富文本卡片；不支持的平台降级为文本。
	Embeds []Embed `json:"embeds,omitempty"`
	// SuggestPrompts 是自动建议文本（QQ 单聊文本/Markdown 消息，最多 3 条）。
	SuggestPrompts []string `json:"suggest_prompts,omitempty"`
	// Duration 是禁言时长（ActionMute）。
	Duration time.Duration `json:"duration,omitempty"`
	// Wakeup 表示互动召回消息（QQ 单聊 is_wakeup，与被动回复互斥）。
	Wakeup bool `json:"wakeup,omitzero"`
	// ForceVerifyImageResource 要求 QQ Markdown 校验图片转存结果。
	ForceVerifyImageResource bool `json:"force_verify_image_resource,omitzero"`
	// Ephemeral 请求“仅调用者可见”（Discord interaction followup）。
	Ephemeral bool `json:"ephemeral,omitempty"`
	// ReactionRemove 为 true 时，ActionReact 表示移除机器人已有的回应；
	// 为 false 表示添加回应。不支持的平台可忽略或回落为添加。
	ReactionRemove bool `json:"reaction_remove,omitempty"`
	// Ban 表示管理动作附带封禁语义；不支持的平台退化为普通踢出/移除。
	// 目前用于 ActionKick（踢出并封禁）。
	Ban bool `json:"ban,omitempty"`
}

// WithTextFallback 返回一个补全了纯文本兜底的副本。
//
// Markdown 非空且 Segments 没有任何文本段时，追加 PlainTextFromMarkdown
// 的投影，让不认识 Markdown 的适配器仍能按文本发送。返回新值，不修改原
// Message；已有文本段时原样返回，避免重复正文。
func (m Message) WithTextFallback() Message {
	if strings.TrimSpace(m.Markdown) == "" && m.ARK == nil {
		return m
	}
	for _, seg := range m.Segments {
		if seg.Type == event.SegmentText && strings.TrimSpace(seg.Text) != "" {
			return m
		}
	}
	text := PlainTextFromMarkdown(m.Markdown)
	if text == "" {
		text = m.ARK.PlainText()
	}
	if text == "" {
		return m
	}
	segs := make([]event.Segment, len(m.Segments), len(m.Segments)+1)
	copy(segs, m.Segments)
	m.Segments = append(segs, event.Segment{Type: event.SegmentText, Text: text})
	return m
}

// ForwardNode 是合并转发中的一条消息节点。
//
// 它是平台无关模型：Segments 是该节点的正文；为空时适配器用 Name 作为
// 单条文本段（纯文本兜底）。ChatID/UserID/Name 是原消息的会话、发送者与
// 展示昵称，平台支持时用于还原“谁在哪个会话说的”。
type ForwardNode struct {
	ChatID   string          `json:"chat_id,omitempty"`
	UserID   string          `json:"user_id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Segments []event.Segment `json:"segments,omitempty"`
}

// StreamSpec 标识一条出站流式消息中的某个分片。
//
// 流式语义由三部分组成：
//
//   - ID：同一条流的稳定标识；由 handler 决定，同一事件内必须唯一。
//   - Seq：分片序号，从 0 开始、同一流内严格递增；同一 (ID, Seq) 是同一个
//     分片，重复产出时由 outbox 按 DedupKey 去重，适配器也会忽略重复序号。
//   - Final：最后一片，适配器据此结束平台流式消息；Final 之后的分片必须
//     被忽略。Final 分片同样携带完整快照，降级为普通消息时就是完整正文。
//
// 分片正文是累计快照而不是增量：Seq=2 的分片包含 Seq=0、1 的全部内容。
// 适配器可以只渲染最新快照（企业微信 stream 消息即替换内容）。
type StreamSpec struct {
	ID    string `json:"id"`
	Seq   int    `json:"seq"`
	Final bool   `json:"final,omitzero"`
}

// Validate 校验流式分片标识。
func (s StreamSpec) Validate() error {
	if s.ID == "" {
		return errors.New("effect: stream.id is empty")
	}
	if s.Seq < 0 {
		return errors.New("effect: stream.seq is negative")
	}
	return nil
}

// Key 返回分片在一条流内的稳定标识，用于日志与去重诊断。
func (s StreamSpec) Key() string {
	return s.ID + "/" + strconv.Itoa(s.Seq)
}

// Effect 是处理器产出的幂等效果。
type Effect struct {
	ID       string `json:"id"`        // ULID，仅追踪
	DedupKey string `json:"dedup_key"` // event.DedupKey + handlerID + ordinal
	GroupID  string `json:"group_id,omitempty"`
	Ordinal  int    `json:"ordinal,omitempty"`
	ShardKey string `json:"shard_key"`
	Seq      uint64 `json:"seq,omitempty"`
	Epoch    uint64 `json:"epoch,omitempty"` // 当前 lease fencing epoch
	// ReplyTo 是原事件的 DedupKey
	ReplyTo string `json:"reply_to,omitempty"`
	// Target 是管理动作（mute/kick）的目标用户 ID。
	Target  string     `json:"target,omitempty"`
	Action  Action     `json:"action"`
	Chat    event.Chat `json:"chat"`
	Message Message    `json:"message"`
}

// Emitter 是插件/worker 唯一可见的出站接口。
type Emitter interface {
	Emit(ctx context.Context, e Effect) error
}

// Validate 校验效果的最小必要字段。
func (e Effect) Validate() error {
	for name, value := range map[string]string{
		"id":        e.ID,
		"dedup_key": e.DedupKey,
		"shard_key": e.ShardKey,
	} {
		if value == "" {
			return fmt.Errorf("effect: %s is empty", name)
		}
	}
	if e.Action == "" {
		return errors.New("effect: action is empty")
	}
	if e.Chat.ID == "" {
		return errors.New("effect: chat.id is empty")
	}
	if e.Message.Stream != nil {
		if err := e.Message.Stream.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// MakeDedupKey 生成效果的幂等键。
//
// handlerID 必须是稳定标识（插件名 + matcher 声明 ID），不能用指针或运行时序号。
func MakeDedupKey(eventDedupKey, handlerID string, ordinal int) string {
	var stack [256]byte
	buf := stack[:0]
	buf = appendField(buf, eventDedupKey)
	buf = appendField(buf, handlerID)
	var ordinalBuf [8]byte
	binary.BigEndian.PutUint64(ordinalBuf[:], uint64(ordinal))
	buf = append(buf, ordinalBuf[:]...)
	if len(buf) > len(stack) {
		heap := make([]byte, len(buf))
		copy(heap, buf)
		buf = heap
	}
	sum := sha256.Sum256(buf)
	const prefix = "effect:"
	var out [len(prefix) + 2*sha256.Size]byte
	copy(out[:], prefix)
	hex.Encode(out[len(prefix):], sum[:])
	return string(out[:])
}

// MakeStreamDedupKey 生成流式分片的幂等键。
//
// 与 MakeDedupKey 不同，它不使用 ordinal：同一 handler 对同一 (streamID, seq)
// 的重复产出是同一个效果，outbox 只接受一次，适配器也只会发送一次。分片之间
// 用 seq 区分，因此不同分片仍然是不同的效果。前缀与普通键分离，二者不会碰撞。
func MakeStreamDedupKey(eventDedupKey, handlerID, streamID string, seq int) string {
	var stack [256]byte
	buf := stack[:0]
	buf = appendField(buf, eventDedupKey)
	buf = appendField(buf, handlerID)
	buf = appendField(buf, streamID)
	var seqBuf [8]byte
	binary.BigEndian.PutUint64(seqBuf[:], uint64(seq))
	buf = append(buf, seqBuf[:]...)
	if len(buf) > len(stack) {
		heap := make([]byte, len(buf))
		copy(heap, buf)
		buf = heap
	}
	sum := sha256.Sum256(buf)
	const prefix = "effect:stream:"
	var out [len(prefix) + 2*sha256.Size]byte
	copy(out[:], prefix)
	hex.Encode(out[len(prefix):], sum[:])
	return string(out[:])
}

// MakeShardKey 返回 chat 级分片键，为 A2 预留。
func MakeShardKey(account identity.AccountRef, chatID string) string {
	escaped := chatID
	if !pathSegmentSafe(chatID) {
		escaped = url.PathEscape(chatID)
	}
	var stack [256]byte
	buf := stack[:0]
	buf = append(buf, account.Tenant...)
	buf = append(buf, '/')
	buf = append(buf, account.Platform...)
	buf = append(buf, '/')
	buf = append(buf, account.Account...)
	buf = append(buf, "/chat/"...)
	buf = append(buf, escaped...)
	if len(buf) > len(stack) {
		heap := make([]byte, len(buf))
		copy(heap, buf)
		buf = heap
	}
	return string(buf)
}

func pathSegmentSafe(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			continue
		}
		return false
	}
	return true
}

func appendField(dst []byte, value string) []byte {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	dst = append(dst, length[:]...)
	return append(dst, value...)
}
