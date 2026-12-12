package transport

// 平台可选管理接口：适配器按能力实现，调用方用类型断言或 As 获取。
//
// 这些接口不参与 Source/Codec/Sink 主链路；不支持的操作返回 ErrNotSupported。

import (
	"context"
	"errors"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// ErrNotSupported 表示平台不支持该可选操作。
var ErrNotSupported = errors.New("transport: operation not supported by this platform")

// GroupInfo 是群/服务器基本信息。
type GroupInfo struct {
	ID          string
	Name        string
	MemberCount int
	Description string
	UnionID     string
}

// GroupMemberInfo 是群成员信息。
type GroupMemberInfo struct {
	UserID      string
	DisplayName string
	Role        event.GroupRole
	JoinedAt    time.Time
	AvatarURL   string
	UnionID     string
}

// UserProfile 是用户基本信息。
type UserProfile struct {
	ID                string
	DisplayName       string
	AvatarURL         string
	UnionID           string
	AllowProactiveMsg bool
}

// GroupManager 是群成员管理能力。
type GroupManager interface {
	KickMember(ctx context.Context, groupID, userID string, permanent bool) error
	BanMember(ctx context.Context, groupID, userID string, duration time.Duration) error
	SetAdmin(ctx context.Context, groupID, userID string, isAdmin bool) error
}

// AutoModerator 是删除他人消息/全员禁言能力。
type AutoModerator interface {
	DeleteMemberMessage(ctx context.Context, groupID, messageID string) error
	MuteAll(ctx context.Context, groupID string, mute bool) error
}

// GroupInfoProvider 是群信息/成员查询能力。
type GroupInfoProvider interface {
	GetGroupInfo(ctx context.Context, groupID string) (GroupInfo, error)
	GetGroupMemberList(ctx context.Context, groupID string) ([]GroupMemberInfo, error)
	GetGroupMember(ctx context.Context, groupID, userID string) (GroupMemberInfo, error)
	GetJoinedGroups(ctx context.Context) ([]GroupInfo, error)
}

// UserInfoProvider 是用户信息查询能力。
type UserInfoProvider interface {
	GetUserInfo(ctx context.Context, userID string) (UserProfile, error)
	GetUserAvatarURL(ctx context.Context, userID string) (string, error)
}

// SessionNotifier 是无事件上下文的主动推送能力。
type SessionNotifier interface {
	NotifyUser(ctx context.Context, userID string, msg effect.Message) error
	NotifyGroup(ctx context.Context, groupID string, msg effect.Message) error
}

// MessageHistoryProvider 是历史消息查询能力。
type MessageHistoryProvider interface {
	GetMessage(ctx context.Context, chatID, messageID string) (event.Event, error)
	GetHistory(ctx context.Context, chatID, before string, limit int) ([]event.Event, error)
}

// TypingNotifier 是“正在输入”提示能力。
type TypingNotifier interface {
	SendTyping(ctx context.Context, chatID string) error
}

// As 是可选接口断言的泛型辅助。
func As[T any](v any) (T, bool) {
	t, ok := v.(T)
	return t, ok
}
