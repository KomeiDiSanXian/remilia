// Package event 定义 v2 的不可变 wire 事件。
//
// 平台原始 payload 不进入处理契约；需要平台特有能力时使用 Refs 中的版本化扩展。
package event

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// SchemaVersion 是当前 wire schema 版本；只增不改。
const SchemaVersion uint32 = 1

// Kind 是平台无关的事件类别。
type Kind string

const (
	KindUnknown        Kind = "unknown"
	KindPrivateMessage Kind = "private_message"
	KindGroupMessage   Kind = "group_message"
	KindGuildMessage   Kind = "guild_message"
	KindNotice         Kind = "notice"
	KindRequest        Kind = "request"
	KindSystem         Kind = "system"
	KindInteraction    Kind = "interaction"
	KindReaction       Kind = "reaction"
	KindMemberJoin     Kind = "member_join"
	KindMemberLeave    Kind = "member_leave"
	KindMemberUpdate   Kind = "member_update"
	KindMessageUpdate  Kind = "message_update"
	KindMessageDelete  Kind = "message_delete"
	KindBotAdded       Kind = "bot_added"
	KindBotRemoved     Kind = "bot_removed"
	KindFriendAdded    Kind = "friend_added"
	KindFriendRemoved  Kind = "friend_removed"
	KindMsgPermission  Kind = "msg_permission_change"
	KindChannelChange  Kind = "channel_change"
	KindGuildChange    Kind = "guild_change"
	KindMessageAudit   Kind = "message_audit"
	KindSynthetic      Kind = "synthetic"
)

// GroupRole 是发送者在群/频道中的角色。
type GroupRole string

const (
	GroupRoleUnknown GroupRole = "unknown"
	GroupRoleMember  GroupRole = "member"
	GroupRoleAdmin   GroupRole = "admin"
	GroupRoleOwner   GroupRole = "owner"
)

// SegmentType 是消息段类型。
type SegmentType string

const (
	SegmentText       SegmentType = "text"
	SegmentImage      SegmentType = "image"
	SegmentAudio      SegmentType = "audio"
	SegmentVideo      SegmentType = "video"
	SegmentFile       SegmentType = "file"
	SegmentReply      SegmentType = "reply"
	SegmentMention    SegmentType = "mention"
	SegmentMentionAll SegmentType = "mention_all"
	SegmentFace       SegmentType = "face"
	SegmentForward    SegmentType = "forward"
)

// Segment 是跨平台消息段。
type Segment struct {
	Type      SegmentType `json:"type"`
	Text      string      `json:"text,omitempty"`
	URL       string      `json:"url,omitempty"`
	Name      string      `json:"name,omitempty"`
	ReplyToID string      `json:"reply_to_id,omitempty"`
	// ReplyIgnoreGetMessageError 表示引用消息时忽略平台获取被引用消息详情失败
	// （QQ message_reference.ignore_get_message_error，默认 false）。
	ReplyIgnoreGetMessageError bool   `json:"reply_ignore_get_message_error,omitzero"`
	UserID                     string `json:"user_id,omitempty"`
	// FaceID 是平台表情 ID（OneBot face id、Satori emoji id、Milky face_id）。
	FaceID string `json:"face_id,omitempty"`
	// MediaID 是平台上传后的媒体 ID（QQ/WeChat/Discord/Satori 等）。
	MediaID string `json:"media_id,omitempty"`
	// MediaHash 是媒体内容的 sha256 引用（#238）。
	//
	// 有 hash 时跨平台转发可以直接从 media.Store 取回字节，不再依赖可能
	// 已过期的平台 URL；适配器没有字节时可以留空，由运行时/媒体助手补齐。
	MediaHash string `json:"media_hash,omitempty"`
	// MIME 是媒体类型，如 image/png。
	MIME string `json:"mime,omitempty"`
	// Size 是媒体字节数。
	Size  int64                 `json:"size,omitempty"`
	Extra map[string]RawMessage `json:"extra,omitempty"`
}

// Chat 是会话标识。
type Chat struct {
	ID       string `json:"id"`
	ParentID string `json:"parent_id,omitempty"`
	Name     string `json:"name,omitempty"`
	UnionID  string `json:"union_id,omitempty"`
	IsGroup  bool   `json:"is_group,omitempty"`
	IsDM     bool   `json:"is_dm,omitempty"`
}

// User 是事件发送者。
type User struct {
	ID          string    `json:"id"`
	DisplayName string    `json:"display_name,omitempty"`
	AvatarURL   string    `json:"avatar_url,omitempty"`
	UnionID     string    `json:"union_id,omitempty"`
	GroupRole   GroupRole `json:"group_role,omitempty"`
	IsBot       bool      `json:"is_bot,omitempty"`
	IsSelf      bool      `json:"is_self,omitempty"`
}

// Caps 是事件携带的显式能力，替代 v1 的接口断言。
type Caps struct {
	// MentionAware 为 true 时，Mentions/DirectedAtBot 是权威结果；
	// 为 false 表示平台无法感知 @（v1 OnMentionedBot 的宽松语义）。
	MentionAware  bool   `json:"mention_aware,omitempty"`
	Edited        bool   `json:"edited,omitempty"`
	DirectedAtBot bool   `json:"directed_at_bot,omitempty"`
	Mentions      []User `json:"mentions,omitempty"`
	CanEdit       bool   `json:"can_edit,omitempty"`
	CanDelete     bool   `json:"can_delete,omitempty"`
	CanReact      bool   `json:"can_react,omitempty"`
}

// Refs 是平台扩展的版本化入口；键名由平台适配器声明。
type Refs map[string]RawMessage

// Event 是 v2 的不可变 wire 事件。
type Event struct {
	Schema     uint32    `json:"schema"`
	ID         string    `json:"id"`        // claim 成功后生成，仅追踪
	DedupKey   string    `json:"dedup_key"` // 入口确定性幂等键，重试不变
	NativeID   string    `json:"native_id"` // 平台消息 ID
	TraceID    string    `json:"trace_id,omitempty"`
	Tenant     string    `json:"tenant"`
	Platform   string    `json:"platform"`
	Account    string    `json:"account"`
	Kind       Kind      `json:"kind"`
	OccurredAt time.Time `json:"occurred_at"`
	ReceivedAt time.Time `json:"received_at"`
	Seq        uint64    `json:"seq"`
	Chat       Chat      `json:"chat"`
	Sender     User      `json:"sender"`
	Segments   []Segment `json:"segments,omitempty"`
	Caps       Caps      `json:"caps"`
	// ReactionRemove 在 KindReaction 事件中区分方向：true 表示取消回应，
	// false 表示添加回应（#369）。
	ReactionRemove bool `json:"reaction_remove,omitempty"`
	Refs           Refs `json:"refs,omitempty"`
}

// AccountRef 返回事件的账号标识。
func (e Event) AccountRef() identity.AccountRef {
	return identity.AccountRef{
		Tenant:   e.Tenant,
		Platform: e.Platform,
		Account:  e.Account,
	}
}

// Validate 校验 wire 事件的最小必要字段。
func (e Event) Validate() error {
	if e.Schema > SchemaVersion {
		return fmt.Errorf("event: unsupported schema %d (current %d)", e.Schema, SchemaVersion)
	}
	for name, value := range map[string]string{
		"id":        e.ID,
		"dedup_key": e.DedupKey,
		"tenant":    e.Tenant,
		"platform":  e.Platform,
		"account":   e.Account,
	} {
		if value == "" {
			return fmt.Errorf("event: %s is empty", name)
		}
	}
	if e.Kind == "" {
		return errors.New("event: kind is empty")
	}
	if e.Chat.ID == "" {
		return errors.New("event: chat.id is empty")
	}
	if e.OccurredAt.IsZero() {
		return errors.New("event: occurred_at is zero")
	}
	if e.ReceivedAt.IsZero() {
		return errors.New("event: received_at is zero")
	}
	return nil
}

// MakeDedupKey 生成确定性的入口幂等键。
//
// nativeID 为空时返回空字符串；调用方应使用 MakeFallbackDedupKey 或显式合成 ID，
// 不能拿空键去重。
func MakeDedupKey(tenant, platform, account, chatID, nativeID string) string {
	if nativeID == "" {
		return ""
	}
	fields := [...]string{tenant, platform, account, chatID, nativeID}
	var stack [256]byte
	buf := stack[:0]
	for _, f := range fields {
		buf = appendField(buf, f)
	}
	if len(buf) > len(stack) {
		heap := make([]byte, len(buf))
		copy(heap, buf)
		buf = heap
	}
	sum := sha256.Sum256(buf)
	return formatDigest(sum)
}

// MakeFallbackDedupKey 用于平台不提供稳定 nativeID 的场景。
//
// 它按分钟窗口哈希 payload：同一分钟内的重投可以合并，跨分钟无法保证；
// 调用方应记录 dedup_degraded 指标。
func MakeFallbackDedupKey(tenant, platform, account, chatID string, payload []byte, receivedAt time.Time) string {
	fields := [...]string{
		tenant,
		platform,
		account,
		chatID,
		receivedAt.UTC().Truncate(time.Minute).Format(time.RFC3339),
		string(payload),
	}
	var stack [256]byte
	buf := stack[:0]
	for _, f := range fields {
		buf = appendField(buf, f)
	}
	if len(buf) > len(stack) {
		heap := make([]byte, len(buf))
		copy(heap, buf)
		buf = heap
	}
	sum := sha256.Sum256(buf)
	return formatDigest(sum)
}

func appendField(dst []byte, value string) []byte {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	dst = append(dst, length[:]...)
	return append(dst, value...)
}

func formatDigest(sum [sha256.Size]byte) string {
	const prefix = "sha256:"
	var out [len(prefix) + 2*sha256.Size]byte
	copy(out[:], prefix)
	hex.Encode(out[len(prefix):], sum[:])
	return string(out[:])
}

// SegmentFilePath 返回 Segment.Extra["file_path"]（本地媒体路径）。
//
// 约定：插件需要在出站消息中发送本机文件时，把绝对路径写入该扩展；
// 适配器按平台能力上传或以 multipart 发送。路径不进入事件 wire，只存在于
// 本进程产生的 Effect/outbox 中。
func SegmentFilePath(s Segment) string {
	raw, ok := s.Extra["file_path"]
	if !ok || len(raw) == 0 {
		return ""
	}
	var path string
	if jsonx.Unmarshal(raw, &path) != nil {
		return ""
	}
	return path
}

// IsZero 判断事件是否为零值。
func (e Event) IsZero() bool {
	return e.ID == "" && e.DedupKey == "" && e.Chat.ID == "" && e.Kind == ""
}

// KeyPrefix 返回账号级键前缀，便于日志/指标。
func (e Event) KeyPrefix() string {
	return strings.Join([]string{e.Tenant, e.Platform, e.Account}, "/")
}
