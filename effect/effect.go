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
	Segments []event.Segment `json:"segments,omitempty"`
	// Markdown 是 Markdown 正文。支持的平台按 Markdown 渲染；不支持的平台
	// 应使用 Segments 或 PlainTextFromMarkdown 降级为纯文本。两者同时存在时
	// Markdown 优先，Segments 作为可降级正文。
	Markdown string `json:"markdown,omitempty"`
	// ARK 是 QQ 官方 ARK 模板卡片（typed extra，目前仅 QQ 支持）。
	//
	// 这是刻意保留的平台专属例外：ARK 没有其他平台的等价物，若强行做成
	// 通用 Card 只会得到无法映射的字段。不支持的平台必须忽略 ARK，并按
	// Markdown / Segments / Embeds 降级。
	ARK *ARKCard `json:"ark,omitempty"`
	// Forward 非空时表示发送合并转发：每个节点是一条独立消息，顺序即展示顺序。
	// 支持的平台（如 OneBot）发送合并转发；不支持的平台可以忽略或按文本降级。
	// Forward 与 Segments 可以同时存在，适配器按自身能力选择一种发送方式。
	Forward []ForwardNode `json:"forward,omitempty"`
	// Buttons 是交互按钮；不支持的平台忽略或降级。
	Buttons []Button `json:"buttons,omitempty"`
	// Embeds 是富文本卡片；不支持的平台降级为文本。
	Embeds []Embed `json:"embeds,omitempty"`
	// Ephemeral 请求“仅调用者可见”（Discord interaction followup）。
	Ephemeral bool `json:"ephemeral,omitempty"`
	// MessageID 是编辑/撤回/回应的目标消息 ID。
	MessageID string `json:"message_id,omitempty"`
	// ReactionRemove 为 true 时，ActionReact 表示移除机器人已有的回应；
	// 为 false 表示添加回应。不支持的平台可忽略或回落为添加。
	ReactionRemove bool `json:"reaction_remove,omitempty"`
	// Duration 是禁言时长（ActionMute）。
	Duration time.Duration `json:"duration,omitempty"`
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

// MakeShardKey 返回 chat 级分片键，为 A2 预留。
func MakeShardKey(account identity.AccountRef, chatID string) string {
	escaped := chatID
	if !pathSegmentSafe(chatID) {
		escaped = url.PathEscape(chatID)
	}
	var b strings.Builder
	b.Grow(len(account.Tenant) + len(account.Platform) + len(account.Account) + len(escaped) + 8)
	b.WriteString(account.Tenant)
	b.WriteByte('/')
	b.WriteString(account.Platform)
	b.WriteByte('/')
	b.WriteString(account.Account)
	b.WriteString("/chat/")
	b.WriteString(escaped)
	return b.String()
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
