package transport

// 平台可选接口：群/用户管理、群文件、角色、资源代理、元信息与原生透传。
// 适配器按能力实现，调用方用类型断言或 As 获取。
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
//
// chatID 约定（#545）：优先接受 Decode 得到的 event.Chat.ID；不同平台无法仅从
// 数字 ID 区分群/私聊时，适配器从已解码事件/历史响应学习会话类型，并保留显式
// `private:<id>` / `group:<id>` 前缀用于确定路由（未知裸 ID 默认按群聊处理）。
// 历史事件必须携带稳定唯一的 ID/DedupKey，OccurredAt 在平台提供消息时间时取
// 平台时间而不是编码时的当前时间；不支持的平台/参数返回明确错误。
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

// Material 是平台素材库中的一项。
//
// 素材与消息媒体不同：它先上传到平台换取可复用的引用（QQ 的
// qqbot-media:// 图片），随后在 Markdown 等富文本中引用。具体支持的素材
// 类型由平台决定，QQ 目前只支持图片。
type Material struct {
	ID   string
	URL  string
	Name string
	MIME string
	Size int64
	// CreatedAt / ExpiresAt 由平台返回时填充；未知时为零值。
	CreatedAt time.Time
	ExpiresAt time.Time
}

// MaterialUpload 是待上传的平台素材。
//
// Data 必填；Name 用于平台校验扩展名与 MIME，MIME 留空时由适配器嗅探。
type MaterialUpload struct {
	Data []byte
	Name string
	MIME string
}

// MaterialManager 是平台素材库能力。
//
// 平台没有素材库或当前账号缺少权限时返回 transport.ErrNotSupported。
type MaterialManager interface {
	// UploadMaterial 上传素材并返回平台引用。
	UploadMaterial(ctx context.Context, material MaterialUpload) (Material, error)
	// ListMaterials 列出当前账号的有效素材。
	ListMaterials(ctx context.Context) ([]Material, error)
	// GetMaterial 按平台素材 ID 查询单项素材；平台没有单项接口时由
	// 实现方在列表中查找。
	GetMaterial(ctx context.Context, materialID string) (Material, error)
	// DeleteMaterial 删除素材并释放配额。
	DeleteMaterial(ctx context.Context, materialID string) error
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
	// FolderID 是目标文件夹 ID；空表示根目录。不支持文件夹的适配器忽略它。
	FolderID string
}

// GroupFolder 是群文件目录中的文件夹条目。
//
// 文件夹不是 GroupFile；只有实现 GroupFolderManager 的适配器才返回它。
type GroupFolder struct {
	ID        string
	Name      string
	ParentID  string
	FileCount int
	// Creator 优先是创建者 ID；平台只返回昵称时退化为昵称。
	Creator   string
	CreatedAt time.Time
}

// GroupFileManager 是群文件管理能力。
type GroupFileManager interface {
	// ListGroupFiles 列出群文件；folderID 为空时列出根目录。
	ListGroupFiles(ctx context.Context, groupID, folderID string) ([]GroupFile, error)
	// UploadGroupFile 上传文件到群文件；GroupFileUpload.FolderID 为空时是根目录。
	UploadGroupFile(ctx context.Context, groupID string, file GroupFileUpload) error
	// GetGroupFileURL 返回群文件下载 URL（通常有时效）。
	GetGroupFileURL(ctx context.Context, groupID, fileID string) (string, error)
	// DeleteGroupFile 删除群文件。
	DeleteGroupFile(ctx context.Context, groupID, fileID string) error
}

// GroupFolderManager 是群文件夹管理能力，是 GroupFileManager 的可选增量。
//
// 实现方不支持文件夹时不要实现该接口（而不是返回空列表），调用方据此降级。
type GroupFolderManager interface {
	// ListGroupFolders 列出 folderID 下的文件夹；folderID 为空时列出根目录。
	ListGroupFolders(ctx context.Context, groupID, folderID string) ([]GroupFolder, error)
	// CreateGroupFolder 在群文件根目录下创建文件夹，返回新文件夹 ID。
	CreateGroupFolder(ctx context.Context, groupID, name string) (string, error)
	// RenameGroupFolder 重命名文件夹。
	RenameGroupFolder(ctx context.Context, groupID, folderID, name string) error
	// DeleteGroupFolder 删除文件夹。
	DeleteGroupFolder(ctx context.Context, groupID, folderID string) error
}

// GroupFileMover 是群文件移动/重命名能力，是 GroupFileManager 的可选增量。
type GroupFileMover interface {
	// MoveGroupFile 把文件从 parentFolderID 移到 targetFolderID；空 ID 表示根目录。
	MoveGroupFile(ctx context.Context, groupID, fileID, parentFolderID, targetFolderID string) error
	// RenameGroupFile 重命名文件；parentFolderID 为空表示根目录。
	RenameGroupFile(ctx context.Context, groupID, fileID, parentFolderID, name string) error
}

// GuildRole 是服务器/频道中的成员角色。
//
// 字段是各平台能力的并集：Satori 只表达 ID/Name，Discord 才区分颜色、位置
// 与权限位。实现方对无法表达的字段按自身文档忽略或返回 ErrNotSupported。
type GuildRole struct {
	ID       string
	Name     string
	Color    int
	Position int
	// Permissions 是平台权限名列表（如 "manage_messages"），不是位图。
	Permissions []string
	Hoist       bool
	Mentionable bool
}

// RolePatch 是角色更新字段；nil 表示不修改该字段。
type RolePatch struct {
	Name        *string
	Color       *int
	Position    *int
	Permissions []string
	Hoist       *bool
	Mentionable *bool
}

// RoleManager 是服务器/频道角色管理能力。
//
// guildID 对 Satori 是 guild ID；对只有群角色的平台（如 OneBot）不适用，
// 适配器不实现该接口。
type RoleManager interface {
	// ListGuildRoles 返回服务器角色；平台分页时实现方返回单页。
	ListGuildRoles(ctx context.Context, guildID string) ([]GuildRole, error)
	// CreateGuildRole 创建角色；返回平台补全后的角色（至少包含 ID）。
	CreateGuildRole(ctx context.Context, guildID string, role GuildRole) (GuildRole, error)
	// UpdateGuildRole 按 patch 更新角色；patch 为空返回 ErrNotSupported。
	UpdateGuildRole(ctx context.Context, guildID, roleID string, patch RolePatch) error
	// DeleteGuildRole 删除角色。
	DeleteGuildRole(ctx context.Context, guildID, roleID string) error
	// SetMemberRole 给成员赋予角色。
	SetMemberRole(ctx context.Context, guildID, userID, roleID string) error
	// UnsetMemberRole 移除成员的角色。
	UnsetMemberRole(ctx context.Context, guildID, userID, roleID string) error
}

// ProxyResponse 是代理下载的结果。
type ProxyResponse struct {
	StatusCode int
	// ContentType 是响应 Content-Type 的快捷方式，等价于 Headers["Content-Type"]。
	ContentType string
	// Headers 是响应头；同名多值按 ", " 合并，避免把 net/http 类型暴露给
	// 平台无关的调用方。
	Headers map[string]string
	Body    []byte
}

// ProxyFetcher 是通过平台代理路由下载资源的能力。
//
// 平台常要求带鉴权/防盗链/内部链接（Satori 的 proxy 路由）才能取到媒体；
// headers 是调用方附加的请求头（可为 nil）。平台没有该路由时返回 ErrNotSupported。
type ProxyFetcher interface {
	ProxyFetch(ctx context.Context, url string, headers map[string]string) (ProxyResponse, error)
}

// MetaProvider 是 SDK/平台元信息查询能力。
//
// 返回值保持平台原始 JSON 结构（如 Satori 的 logins/proxy_urls），因此用
// map[string]any 而不是固定结构体；调用方自行按平台取值。
type MetaProvider interface {
	Meta(ctx context.Context) (map[string]any, error)
}

// InternalCaller 是平台原生 API 透传能力（逃生通道）。
//
// method 是平台原生接口路径（Satori 为 /{version}/internal/ 之后的路径，
// 如 "channels/111222333"），params 是原生 JSON 请求体。实现方按平台约定
// 选择 HTTP 方法与鉴权头；返回值是解码后的 JSON，非 JSON 响应退化为 string。
//
// 该接口刻意不进入 effect 模型：它返回平台相关数据，只有明确知道目标平台
// 的调用方才会使用。
type InternalCaller interface {
	InternalCall(ctx context.Context, method string, params map[string]any) (any, error)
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
