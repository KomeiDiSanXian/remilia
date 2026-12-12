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
	// Buttons 是交互按钮；不支持的平台忽略或降级。
	Buttons []Button `json:"buttons,omitempty"`
	// Embeds 是富文本卡片；不支持的平台降级为文本。
	Embeds []Embed `json:"embeds,omitempty"`
	// Ephemeral 请求“仅调用者可见”（Discord interaction followup）。
	Ephemeral bool `json:"ephemeral,omitempty"`
	// MessageID 是编辑/撤回/回应的目标消息 ID。
	MessageID string `json:"message_id,omitempty"`
	// Duration 是禁言时长（ActionMute）。
	Duration time.Duration `json:"duration,omitempty"`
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
	buf := make([]byte, 0, 8+len(eventDedupKey)+8+len(handlerID)+8)
	buf = appendField(buf, eventDedupKey)
	buf = appendField(buf, handlerID)
	var ordinalBuf [8]byte
	binary.BigEndian.PutUint64(ordinalBuf[:], uint64(ordinal))
	buf = append(buf, ordinalBuf[:]...)
	sum := sha256.Sum256(buf)
	const prefix = "effect:"
	dst := make([]byte, len(prefix)+hex.EncodedLen(len(sum)))
	copy(dst, prefix)
	hex.Encode(dst[len(prefix):], sum[:])
	return string(dst)
}

// MakeShardKey 返回 chat 级分片键，为 A2 预留。
func MakeShardKey(account identity.AccountRef, chatID string) string {
	return account.Key() + "/chat/" + url.PathEscape(chatID)
}

func appendField(dst []byte, value string) []byte {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	dst = append(dst, length[:]...)
	return append(dst, value...)
}
