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
	// OwnerID / OwnerUnionID 是群主标识（平台提供时填充，QQ 官方文档 20261211 新增）。
	OwnerID      string
	OwnerUnionID string
	// Category / Tags 是平台提供的群分类与标签（QQ 官方 group_class_text/group_tags）。
	Category string
	Tags     []string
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

// GroupBotPermission 是机器人在群内的管理员权限项及群主授权状态。
type GroupBotPermission struct {
	Permission      string
	GroupAuthorized bool
}

// GroupBotState 是机器人在群内的状态信息（QQ 官方 bot_state 接口）。
type GroupBotState struct {
	MemberID          string
	JoinedAt          time.Time
	AllowProactiveMsg bool
	RecvMsgSetting    string
	Role              event.GroupRole
	AdminPermissions  []GroupBotPermission
}

// GroupBotStateProvider 是机器人群内状态查询能力。
type GroupBotStateProvider interface {
	GetGroupBotState(ctx context.Context, groupID string) (GroupBotState, error)
}

// GroupAnnouncement 是群公告或入群须知条目。
type GroupAnnouncement struct {
	Content       string
	PublishTime   time.Time
	Pinned        bool
	PublisherID   string
	PublisherName string
	ReadCount     int
	Images        []string
	Type          string
}

// GroupAnnouncementProvider 是群公告列表查询能力（实现方负责分页并返回全部条目）。
type GroupAnnouncementProvider interface {
	ListGroupAnnouncements(ctx context.Context, groupID string) ([]GroupAnnouncement, error)
}

// GroupBlacklistEntry 是群黑名单中的成员信息。
type GroupBlacklistEntry struct {
	UserID      string
	UnionID     string
	DisplayName string
	BannedAt    time.Time
	IsBot       bool
}

// GroupBlacklistManager 是群黑名单查询与操作能力。
type GroupBlacklistManager interface {
	// ListGroupBlacklist 返回完整群黑名单（实现方自动分页）。
	ListGroupBlacklist(ctx context.Context, groupID string) ([]GroupBlacklistEntry, error)
	// UpdateGroupBlacklist 将 userIDs 加入（add=true）或移出（add=false）黑名单；
	// 返回平台报告的失败 openid 列表。单次最多 20 个由实现方按平台约束处理。
	UpdateGroupBlacklist(ctx context.Context, groupID string, userIDs []string, add bool) (failed []string, err error)
}

// GroupMuteScheduleRule 是定时全员禁言规则。
type GroupMuteScheduleRule struct {
	TaskID  string
	StartAt time.Time
	EndAt   time.Time
	Enabled bool
}

// GroupMuteRecurringRule 是周期性全员禁言规则。
type GroupMuteRecurringRule struct {
	TaskID    string
	Weekdays  []int
	StartTime string
	EndTime   string
	Enabled   bool
}

// GroupGlobalMuteRule 是群级全员禁言配置。
type GroupGlobalMuteRule struct {
	Mode           string
	ScheduleRules  []GroupMuteScheduleRule
	RecurringRules []GroupMuteRecurringRule
}

// GroupMemberMuteState 是处于禁言中的成员状态。
type GroupMemberMuteState struct {
	UserID       string
	DisplayName  string
	UnionID      string
	MuteExpireAt time.Time
}

// GroupMuteState 是群禁言状态（全员规则 + 成员级禁言）。
type GroupMuteState struct {
	GlobalRule GroupGlobalMuteRule
	Members    []GroupMemberMuteState
}

// GroupMuteStateProvider 是群禁言状态查询能力。
type GroupMuteStateProvider interface {
	GetGroupMuteState(ctx context.Context, groupID string) (GroupMuteState, error)
}

// GroupJoinRequestReviewQA 是入群申请的问答校验条目。
type GroupJoinRequestReviewQA struct {
	Question string
	Answer   string
}

// GroupJoinRequestVerifyInfo 是入群申请验证方式。
type GroupJoinRequestVerifyInfo struct {
	Method        string
	VerifyMessage string
	ReviewQA      []GroupJoinRequestReviewQA
}

// GroupJoinRequest 是入群申请条目。
type GroupJoinRequest struct {
	ID                     string
	UserID                 string
	UnionID                string
	DisplayName            string
	RiskTips               string
	ApplyAt                time.Time
	ApplySource            string
	InvitedBy              string
	IsBot                  bool
	VerifyInfo             GroupJoinRequestVerifyInfo
	AutoApprovedStrategyID string
}

// GroupJoinDecision 是群入群申请审批参数。
type GroupJoinDecision struct {
	RequestID      string
	RejectReason   string
	Approve        bool
	AddToBlacklist bool
}

// GroupJoinRequestManager 是入群申请查询与审批能力。
type GroupJoinRequestManager interface {
	// ListGroupJoinRequests 返回完整入群申请列表（实现方自动分页）。
	ListGroupJoinRequests(ctx context.Context, groupID string) ([]GroupJoinRequest, error)
	// DecideGroupJoinRequest 审批 memberID 的入群申请（approve/decline）。
	DecideGroupJoinRequest(ctx context.Context, groupID, memberID string, decision GroupJoinDecision) error
}

// JoinApprovalStrategy 是 QQ 群入群自动审批策略。
type JoinApprovalStrategy struct {
	ID                 string
	GroupOpenIDs       []string
	GroupIDs           []string
	WhitelistUserCount int
	Enabled            bool
	ExpireAt           time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
	Remark             string
}

// JoinApprovalStrategyCreate 是创建入群自动审批策略的参数。
// GroupOpenIDs 与 GroupIDs 必须二选一，各最多 100 个。
type JoinApprovalStrategyCreate struct {
	GroupOpenIDs []string
	GroupIDs     []string
	Enabled      *bool
	ExpireAt     *time.Time
	Remark       string
}

// JoinApprovalGroupAction 是修改策略时增删关联群的操作。
// GroupOpenIDs 与 GroupIDs 必须二选一，各最多 100 个。
type JoinApprovalGroupAction struct {
	Add          bool
	GroupOpenIDs []string
	GroupIDs     []string
}

// JoinApprovalStrategyPatch 是修改入群自动审批策略的参数（nil 字段不修改）。
type JoinApprovalStrategyPatch struct {
	Enabled     *bool
	ExpireAt    *time.Time
	GroupAction *JoinApprovalGroupAction
	Remark      *string
}

// JoinApprovalWhitelistResult 是修改策略白名单后的返回结果。
type JoinApprovalWhitelistResult struct {
	StrategyID         string
	WhitelistUserCount int
	UpdatedAt          time.Time
}

// JoinApprovalStrategyManager 是入群自动审批策略管理能力。
type JoinApprovalStrategyManager interface {
	ListJoinApprovalStrategies(ctx context.Context) ([]JoinApprovalStrategy, error)
	CreateJoinApprovalStrategy(ctx context.Context, input JoinApprovalStrategyCreate) (JoinApprovalStrategy, error)
	UpdateJoinApprovalStrategy(ctx context.Context, strategyID string, patch JoinApprovalStrategyPatch) (JoinApprovalStrategy, error)
	DeleteJoinApprovalStrategy(ctx context.Context, strategyID string) error
	ExecuteJoinApprovalStrategy(ctx context.Context, strategyID string) error
	UpdateJoinApprovalWhitelist(ctx context.Context, strategyID string, users []string, add bool) (JoinApprovalWhitelistResult, error)
}

// BotMenuSwitch 是 QQ 自定义菜单开关配置。
type BotMenuSwitch struct {
	SwitchID string `json:"switch_id"`
	Default  bool   `json:"default"`
}

// BotSubMenuItem 是 QQ 自定义菜单二级项。
type BotSubMenuItem struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	SendMessage string `json:"send_message,omitempty"`
	Link        string `json:"link,omitempty"`
}

// BotMenuItem 是 QQ 自定义菜单一级项。
type BotMenuItem struct {
	Name         string           `json:"name"`
	Type         string           `json:"type"`
	SubMenuItems []BotSubMenuItem `json:"sub_menu_items,omitempty"`
	SendMessage  string           `json:"send_message,omitempty"`
	Link         string           `json:"link,omitempty"`
	Switch       *BotMenuSwitch   `json:"switch,omitempty"`
}

// BotMenu 是 QQ 全局自定义菜单配置。
type BotMenu struct {
	Items []BotMenuItem `json:"items"`
}

// BotMenuState 是查询到的菜单状态；未设置菜单时 Menu 为 nil。
type BotMenuState struct {
	Version int
	Menu    *BotMenu
}

// BotMenuManager 是全局自定义菜单管理能力（QQ 仅 C2C）。
type BotMenuManager interface {
	GetBotMenu(ctx context.Context) (BotMenuState, error)
	SetBotMenu(ctx context.Context, menu BotMenu) (version int, err error)
}

// CommandPanelItem 是指令面板中的元素。
type CommandPanelItem struct {
	Name      string `json:"name,omitempty"`
	Desc      string `json:"desc,omitempty"`
	Type      string `json:"type,omitempty"`
	OnlyAdmin bool   `json:"only_admin,omitempty"`
	Link      string `json:"link,omitempty"`
}

// CommandPanel 是指令面板配置内容。
type CommandPanel struct {
	Items   []CommandPanelItem `json:"items,omitempty"`
	Remark  string             `json:"remark,omitempty"`
	Version int                `json:"version,omitempty"`
}

// CommandPanelRecord 是指令面板记录。
type CommandPanelRecord struct {
	ID           string
	Scope        string
	TargetType   string
	Panel        CommandPanel
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Version      int
	UserOpenIDs  []string
	GroupOpenIDs []string
}

// CommandPanelCreate 是创建指令面板的参数。
type CommandPanelCreate struct {
	Scope        string
	TargetType   string
	UserOpenIDs  []string
	GroupOpenIDs []string
	Panel        CommandPanel
}

// CommandPanelTargetPatch 是指令面板关联对象增删参数。
type CommandPanelTargetPatch struct {
	Add          bool
	UserOpenIDs  []string
	GroupOpenIDs []string
}

// CommandPanelManager 是指令面板管理能力。
type CommandPanelManager interface {
	ListCommandPanels(ctx context.Context, scope string) ([]CommandPanelRecord, error)
	CreateCommandPanel(ctx context.Context, input CommandPanelCreate) (panelID string, err error)
	GetCommandPanel(ctx context.Context, panelID string) (CommandPanelRecord, error)
	UpdateCommandPanel(ctx context.Context, panelID string, panel CommandPanel) (version int, err error)
	DeleteCommandPanel(ctx context.Context, panelID string) error
	UpdateCommandPanelTargets(ctx context.Context, panelID string, patch CommandPanelTargetPatch) error
}

// BotProfile 是机器人自身资料（QQ 官方 /users/@me）。
type BotProfile struct {
	ID           string
	DisplayName  string
	AvatarURL    string
	IsBot        bool
	UnionID      string
	UnionAccount string
	// ShareURL / WelcomeMessage 来自平台响应示例的可选字段。
	ShareURL       string
	WelcomeMessage string
}

// BotInfoProvider 是机器人自身资料查询能力。
type BotInfoProvider interface {
	GetBotInfo(ctx context.Context) (BotProfile, error)
}

// GuildInfo 是频道（guild）基本信息。
type GuildInfo struct {
	ID          string
	Name        string
	IconURL     string
	OwnerID     string
	Owner       bool
	MemberCount int
	MaxMembers  int
	Description string
	JoinedAt    time.Time
}

// GuildChannel 是频道下的子频道。
type GuildChannel struct {
	ID              string
	GuildID         string
	Name            string
	Type            int
	SubType         int
	Position        int
	ParentID        string
	OwnerID         string
	PrivateType     int
	SpeakPermission int
	ApplicationID   string
	Permissions     string
}

// GuildChannelCreate 是创建子频道的参数。
type GuildChannelCreate struct {
	Name            string
	Type            int
	SubType         int
	Position        int
	ParentID        string
	PrivateType     int
	PrivateUserIDs  []string
	SpeakPermission int
	ApplicationID   string
}

// GuildChannelPatch 是修改子频道的参数（nil 字段不修改）。
type GuildChannelPatch struct {
	Name            *string
	Position        *int
	ParentID        *string
	PrivateType     *int
	SpeakPermission *int
}

// DirectMessageChannel 是频道私信会话（guild/channel 标识与创建时间）。
type DirectMessageChannel struct {
	GuildID   string
	ChannelID string
	CreatedAt time.Time
}

// GuildManager 是频道与子频道管理能力（QQ 官方频道 v1 接口）。
type GuildManager interface {
	// ListGuilds 返回机器人所在全部频道（实现方负责分页）。
	ListGuilds(ctx context.Context) ([]GuildInfo, error)
	GetGuild(ctx context.Context, guildID string) (GuildInfo, error)
	ListGuildChannels(ctx context.Context, guildID string) ([]GuildChannel, error)
	CreateGuildChannel(ctx context.Context, guildID string, input GuildChannelCreate) (GuildChannel, error)
	GetGuildChannel(ctx context.Context, channelID string) (GuildChannel, error)
	UpdateGuildChannel(ctx context.Context, channelID string, patch GuildChannelPatch) (GuildChannel, error)
	DeleteGuildChannel(ctx context.Context, channelID string) error
	// CreateDirectMessageChannel 创建与同频道成员的私信会话。
	CreateDirectMessageChannel(ctx context.Context, recipientID, sourceGuildID string) (DirectMessageChannel, error)
}

// ShareLinkGenerator 是机器人分享/邀请链接生成能力。
type ShareLinkGenerator interface {
	GenerateShareLink(ctx context.Context, callbackData string) (string, error)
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
// 学习缓存必须有界（TTL/容量上限，#908）：OneBot/Milky 默认 24h、4096 条；
// 缓存过期或淘汰后裸 ID 安全回落到默认群聊路由，显式前缀不受影响。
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

// GuildMember 是频道成员（QQ 官方频道 Member）。
type GuildMember struct {
	JoinedAt    time.Time
	UserID      string
	DisplayName string
	Nick        string
	AvatarURL   string
	UnionID     string
	Roles       []string
	IsBot       bool
	Deaf        bool
	Mute        bool
	Pending     bool
}

// GuildMemberRemoveOptions 是移除频道成员的附加选项。
// DeleteHistoryMsgDays 仅支持 -1（全部）、0（不删除）、3/7/15/30。
type GuildMemberRemoveOptions struct {
	AddToBlacklist       bool
	DeleteHistoryMsgDays int
}

// GuildMemberManager 是频道成员列表/详情/移除与身份组成员查询能力。
type GuildMemberManager interface {
	// ListGuildMembers 返回频道全部成员（实现方自动分页并按 user id 去重）。
	ListGuildMembers(ctx context.Context, guildID string) ([]GuildMember, error)
	GetGuildMember(ctx context.Context, guildID, userID string) (GuildMember, error)
	RemoveGuildMember(ctx context.Context, guildID, userID string, options GuildMemberRemoveOptions) error
	// ListRoleMembers 返回指定身份组下的全部成员（实现方自动分页）。
	ListRoleMembers(ctx context.Context, guildID, roleID string) ([]GuildMember, error)
}

// ChannelPermission 是子频道用户/身份组权限（QQ 权限位图字符串）。
type ChannelPermission struct {
	ChannelID   string
	UserID      string
	RoleID      string
	Permissions string
}

// ChannelPermissionManager 是子频道用户/身份组权限查询与修改能力。
type ChannelPermissionManager interface {
	GetChannelUserPermissions(ctx context.Context, channelID, userID string) (ChannelPermission, error)
	UpdateChannelUserPermissions(ctx context.Context, channelID, userID, add, remove string) error
	GetChannelRolePermissions(ctx context.Context, channelID, roleID string) (ChannelPermission, error)
	UpdateChannelRolePermissions(ctx context.Context, channelID, roleID, add, remove string) error
}

// GuildAPIPermission 是频道接口权限条目。
type GuildAPIPermission struct {
	Path        string
	Method      string
	Description string
	Authorized  bool
}

// GuildAPIPermissionDemand 是频道接口权限授权申请记录。
type GuildAPIPermissionDemand struct {
	GuildID     string
	ChannelID   string
	Path        string
	Method      string
	Title       string
	Description string
}

// GuildAPIPermissionManager 是频道 API 权限查询与授权申请能力。
type GuildAPIPermissionManager interface {
	ListGuildAPIPermissions(ctx context.Context, guildID string) ([]GuildAPIPermission, error)
	DemandGuildAPIPermission(ctx context.Context, guildID, channelID, path, method, description string) (GuildAPIPermissionDemand, error)
}

// GuildMuteSpec 是频道禁言参数：Clear 解除禁言；否则 EndAt 与 Duration 二选一。
type GuildMuteSpec struct {
	Clear    bool
	EndAt    *time.Time
	Duration time.Duration
}

// GuildMuteManager 是频道单人/批量/全员禁言能力。
type GuildMuteManager interface {
	MuteGuildMember(ctx context.Context, guildID, userID string, spec GuildMuteSpec) error
	// MuteGuildMembers 批量禁言/解禁，返回平台报告成功的 user_ids。
	MuteGuildMembers(ctx context.Context, guildID string, userIDs []string, spec GuildMuteSpec) ([]string, error)
	MuteGuild(ctx context.Context, guildID string, spec GuildMuteSpec) error
}

// PinnedMessage 是子频道精华消息列表。
type PinnedMessage struct {
	GuildID    string
	ChannelID  string
	MessageIDs []string
}

// PinnedMessageManager 是子频道精华消息查询/添加/移除能力。
type PinnedMessageManager interface {
	ListPinnedMessages(ctx context.Context, channelID string) (PinnedMessage, error)
	PinMessage(ctx context.Context, channelID, messageID string) (PinnedMessage, error)
	UnpinMessage(ctx context.Context, channelID, messageID string) error
}

// ChannelOnlineProvider 是子频道当前在线成员数查询能力。
type ChannelOnlineProvider interface {
	GetChannelOnlineCount(ctx context.Context, channelID string) (int, error)
}

// GuildMessageSetting 是频道消息频率/私信设置。
type GuildMessageSetting struct {
	DisableCreateDM   bool
	DisablePushMsg    bool
	ChannelIDs        []string
	ChannelPushMaxNum int
}

// GuildMessageSettingProvider 是频道消息设置查询能力。
type GuildMessageSettingProvider interface {
	GetGuildMessageSetting(ctx context.Context, guildID string) (GuildMessageSetting, error)
}

// ForumThread 是论坛帖子。
type ForumThread struct {
	GuildID   string
	ChannelID string
	AuthorID  string
	ThreadID  string
	Title     string
	Content   string
	DateTime  time.Time
}

// ForumThreadCreate 是创建论坛帖子的参数（Format: 1=text, 2=html, 3=markdown, 4=json）。
type ForumThreadCreate struct {
	Title   string
	Content string
	Format  int
}

// 论坛帖子内容格式常量（QQ 官方 ForumThread format）。
const (
	ForumFormatText     = 1
	ForumFormatHTML     = 2
	ForumFormatMarkdown = 3
	ForumFormatJSON     = 4
)

// ForumThreadCreateResult 是创建论坛帖子的异步任务结果。
type ForumThreadCreateResult struct {
	TaskID     string
	CreateTime time.Time
}

// ForumManager 是频道论坛帖子查询/创建/删除能力。
type ForumManager interface {
	ListForumThreads(ctx context.Context, channelID string) ([]ForumThread, bool, error)
	GetForumThread(ctx context.Context, channelID, threadID string) (ForumThread, error)
	CreateForumThread(ctx context.Context, channelID string, input ForumThreadCreate) (ForumThreadCreateResult, error)
	DeleteForumThread(ctx context.Context, channelID, threadID string) error
}

// ChannelAudioControl 是 QQ 频道音频控制参数（AudioControl）。
type ChannelAudioControl struct {
	// Status 是播放状态：0=开始，1=暂停，2=继续，3=停止。
	Status int
	// AudioURL 仅在 Status=AudioStatusStart 时使用。
	AudioURL string
	// Text 是可选状态文本，仅在 Status=AudioStatusStart 时使用。
	Text string
}

// 频道音频播放状态常量（QQ AudioControl.STATUS）。
const (
	AudioStatusStart  = 0
	AudioStatusPause  = 1
	AudioStatusResume = 2
	AudioStatusStop   = 3
)

// ChannelAudioManager 是 QQ 语音子频道音频控制与上麦/下麦能力。
type ChannelAudioManager interface {
	ControlChannelAudio(ctx context.Context, channelID string, control ChannelAudioControl) error
	JoinChannelMic(ctx context.Context, channelID string) error
	LeaveChannelMic(ctx context.Context, channelID string) error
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

// ReactionUser 是频道消息表情表态的用户。
type ReactionUser struct {
	ID          string
	DisplayName string
	AvatarURL   string
}

// ReactionUserProvider 是频道消息表情表态用户列表查询能力。
//
// emojiType：1=系统表情，2=emoji；emojiID 为对应表情 ID。实现方自动分页
// 返回完整列表，或在平台只支持单页时返回当前可获取结果（按适配器文档）。
type ReactionUserProvider interface {
	ListReactionUsers(ctx context.Context, channelID, messageID string, emojiType int, emojiID string) ([]ReactionUser, error)
}

// As 是可选接口断言的泛型辅助。
func As[T any](v any) (T, bool) {
	t, ok := v.(T)
	return t, ok
}
