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

// ForwardResolver 是合并转发展开能力。
//
// forwardID 来自入站 forward 段（event.SegmentForward）的
// Extra["forward_id"]；返回节点顺序与平台展示顺序一致。
// 平台没有该 API 或当前不可用时返回 ErrNotSupported。
type ForwardResolver interface {
	ResolveForward(ctx context.Context, forwardID string) ([]effect.ForwardNode, error)
}

// GroupFile 是群文件条目。
//
// Uploader 优先是上传者 ID；平台只返回昵称时退化为昵称。
// 文件夹不在 GroupFile 中表示，ListGroupFiles 只返回文件。
type GroupFile struct {
	ID         string
	Name       string
	Size       int64
	Uploader   string
	UploadTime time.Time
	// BusID 是部分 OneBot 实现（如 NapCat/LLB）用于区分文件子系统的标识。
	BusID int64
}

// GroupFileUpload 是待上传的群文件，三个来源按 Data > URL > Path 取值。
//
// Data 以 base64 发送，Name 必填；URL 的 Name 也必填；Path 的 Name 省略时
// 使用文件名。
type GroupFileUpload struct {
	Path string
	Name string
	Data []byte
	URL  string
}

// GroupFileManager 是群文件管理能力。
type GroupFileManager interface {
	// ListGroupFiles 列出群文件；folderID 为空时列出根目录。
	ListGroupFiles(ctx context.Context, groupID, folderID string) ([]GroupFile, error)
	// UploadGroupFile 上传文件到群文件根目录。
	UploadGroupFile(ctx context.Context, groupID string, file GroupFileUpload) error
	// GetGroupFileURL 返回群文件下载 URL（通常有时效）。
	GetGroupFileURL(ctx context.Context, groupID, fileID string) (string, error)
	// DeleteGroupFile 删除群文件。
	DeleteGroupFile(ctx context.Context, groupID, fileID string) error
}

// OCRService 是图片文字识别能力。
type OCRService interface {
	// OCRImage 识别图片中的文字；image 是本地路径、URL 或平台媒体 ID。
	OCRImage(ctx context.Context, image string) (string, error)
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
