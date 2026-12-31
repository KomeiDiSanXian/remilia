// Package conformance 提供适配器一致性套件与能力矩阵的数据源（#240）。
//
// 本文件只做声明：每个平台/接入模式如何在不联网的前提下构造，入站样本是什么，
// 哪些能力无法用 mock 验证。真正的断言在 conformance_test.go，矩阵由
// cmd/transport-matrix 从 Matrix() 生成到 docs/notes/44-capability-matrix.md。
//
// 新增适配器时：在 Adapters() 里登记一行（每个能力不同的模式各一行）、补一条
// Decode 样本，并在 conformance_test.go 的 typed-unsupported 表里登记平台明确
// 不支持的调用。步骤见 transport/conformance/README.md。
package conformance

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
	"github.com/KomeiDiSanXian/remilia/v2/transport/milky"
	"github.com/KomeiDiSanXian/remilia/v2/transport/onebot"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
	"github.com/KomeiDiSanXian/remilia/v2/transport/telegram"
	"github.com/KomeiDiSanXian/remilia/v2/transport/terminal"
	"github.com/KomeiDiSanXian/remilia/v2/transport/wechat"
)

// Handle 是一致性套件与矩阵需要的最小适配器接口。
//
// 能力矩阵不依赖 Source/Sink：它检查的是 Codec 的编解码行为与 CapabilityReporter
// 的声明是否自洽；可选管理接口用类型断言探测。
type Handle interface {
	transport.Codec
	transport.CapabilityReporter
}

// Env 允许测试注入本地 mock 端点。
//
// 零值表示使用描述符内置的不可达地址：Matrix() 生成文档时不发起任何连接，
// 因此也不需要真实服务。URL 对 HTTP 适配器是 API 基址，对 WebSocket 适配器
// 是连接地址；具体含义由各描述符的构造函数决定。
type Env struct {
	URL string
}

// SegmentExpect 是 fixture 对单个入站消息段的字段级断言。
//
// Extra 里的值按 JSON 字符串解码后比较（例如 telegram_file_id -> "big"）。
type SegmentExpect struct {
	Type      event.SegmentType
	Text      string
	URL       string
	Name      string
	ReplyToID string
	UserID    string
	FaceID    string
	Extra     map[string]string
}

// Fixture 是一条入站 wire 样本及其期望解码结果。
//
// OccurredAt 为零时只要求解码后的时间非零（例如 terminal 使用当前时间）；
// SenderName 为空表示不检查昵称；DedupKey 必须等于 Delivery.Receipt。
type Fixture struct {
	OccurredAt    time.Time
	Name          string
	Payload       string
	Kind          event.Kind
	ChatID        string
	ParentID      string
	SenderID      string
	SenderName    string
	SenderRole    event.GroupRole
	FirstSegment  event.SegmentType
	NativeID      string
	Mentions      []event.User
	Segments      []SegmentExpect
	SegmentCount  int
	ChatIsGroup   bool
	MentionAware  bool
	DirectedAtBot bool
}

// Unverified 记录“已声明，但 mock 无法验证”的能力。
//
// 只允许两种原因：结果依赖真实服务端的返回值（如被动回复窗口时长），或依赖
// 适配器配置项（如 onebot.enrich_quote）。声明与 Encode 直接矛盾不算 unverified，
// 必须让套件失败。
type Unverified struct {
	Capability string
	Reason     string
}

// Adapter 是一个平台接入模式的描述符。
type Adapter struct {
	// Name 是平台名，同一平台多个模式时共用。
	Name string
	// Mode 是接入模式；能力不随模式变化的平台写其默认模式即可。
	Mode string
	// New 构造适配器；不得监听端口或拨号。
	New func(Env) (Handle, error)
	// Decode 是入站样本；每条样本都必须解出期望的事件。
	Decode []Fixture
	// MediaFixtures 是入站媒体下载/解密样本；声明 MediaDownload 的适配器
	// 至少登记一条，未声明能力的适配器不得登记。
	MediaFixtures []MediaFixture
	// Unverified 是无法用 mock 验证的已声明能力。
	Unverified []Unverified
	// Note 是矩阵附注（配置相关项、模式差异说明）。
	Note string
}

// Undeclared 是“Encode 能完成但没有声明能力位”的动作，供矩阵与快照测试使用。
//
// 允许存在：能力位用于门控命令，少声明是保守的、不会发出无法完成的操作；但
// 必须显式记录，避免声明与实现继续漂移。要移除一项就修正 Capabilities() 或
// Encode，不要改这里。
type Undeclared struct {
	Action string
	Reason string
}

// Row 是能力矩阵的一行。
type Row struct {
	Adapter    string
	Mode       string
	Caps       transport.Capabilities
	Actions    []string
	Flags      []string
	Interfaces []string
	Undeclared []Undeclared
	Unverified []Unverified
	Note       string
}

// actionSpecs 是 ActionMask 的展示顺序与名字。
var actionSpecs = []struct {
	name string
	mask transport.ActionMask
}{
	{"send", transport.CapSend},
	{"edit", transport.CapEdit},
	{"delete", transport.CapDelete},
	{"react", transport.CapReact},
	{"mute", transport.CapMute},
	{"kick", transport.CapKick},
}

// flagSpecs 是 Capabilities 布尔位的展示顺序。
var flagSpecs = []struct {
	name string
	get  func(transport.Capabilities) bool
}{
	{"media_upload", func(c transport.Capabilities) bool { return c.MediaUpload }},
	{"media_download", func(c transport.Capabilities) bool { return c.MediaDownload }},
	{"multi_media", func(c transport.Capabilities) bool { return c.MultiMedia }},
	{"buttons", func(c transport.Capabilities) bool { return c.Buttons }},
	{"embeds", func(c transport.Capabilities) bool { return c.Embeds }},
	{"ephemeral", func(c transport.Capabilities) bool { return c.Ephemeral }},
	{"markdown", func(c transport.Capabilities) bool { return c.Markdown }},
	{"ark", func(c transport.Capabilities) bool { return c.ARK }},
	{"materials", func(c transport.Capabilities) bool { return c.Materials }},
	{"channel_reactions", func(c transport.Capabilities) bool { return c.ChannelReactions }},
	{"shardable", func(c transport.Capabilities) bool { return c.Shardable }},
	{"forward", func(c transport.Capabilities) bool { return c.Forward }},
	{"stream", func(c transport.Capabilities) bool { return c.Stream }},
	{"quote_enrich", func(c transport.Capabilities) bool { return c.QuoteEnrich }},
	{"group_files", func(c transport.Capabilities) bool { return c.GroupFiles }},
	{"group_folders", func(c transport.Capabilities) bool { return c.GroupFolders }},
	{"guild_roles", func(c transport.Capabilities) bool { return c.GuildRoles }},
	{"proxy_fetch", func(c transport.Capabilities) bool { return c.ProxyFetch }},
	{"meta_api", func(c transport.Capabilities) bool { return c.MetaAPI }},
	{"internal_api", func(c transport.Capabilities) bool { return c.InternalAPI }},
	{"ocr", func(c transport.Capabilities) bool { return c.OCR }},
}

// interfaceSpecs 是可选接口的展示顺序。
var interfaceSpecs = []struct {
	name  string
	check func(any) bool
}{
	{"MediaUploader", func(v any) bool { _, ok := v.(transport.MediaUploader); return ok }},
	{"MediaResolver", func(v any) bool { _, ok := v.(transport.MediaResolver); return ok }},
	{"MediaDownloader", func(v any) bool { _, ok := v.(transport.MediaDownloader); return ok }},
	{"GroupManager", func(v any) bool { _, ok := v.(transport.GroupManager); return ok }},
	{"AutoModerator", func(v any) bool { _, ok := v.(transport.AutoModerator); return ok }},
	{"GroupInfoProvider", func(v any) bool { _, ok := v.(transport.GroupInfoProvider); return ok }},
	{"GroupBotStateProvider", func(v any) bool { _, ok := v.(transport.GroupBotStateProvider); return ok }},
	{"GroupAnnouncementProvider", func(v any) bool { _, ok := v.(transport.GroupAnnouncementProvider); return ok }},
	{"GroupBlacklistManager", func(v any) bool { _, ok := v.(transport.GroupBlacklistManager); return ok }},
	{"GroupMuteStateProvider", func(v any) bool { _, ok := v.(transport.GroupMuteStateProvider); return ok }},
	{"GroupJoinRequestManager", func(v any) bool { _, ok := v.(transport.GroupJoinRequestManager); return ok }},
	{"JoinApprovalStrategyManager", func(v any) bool { _, ok := v.(transport.JoinApprovalStrategyManager); return ok }},
	{"BotMenuManager", func(v any) bool { _, ok := v.(transport.BotMenuManager); return ok }},
	{"CommandPanelManager", func(v any) bool { _, ok := v.(transport.CommandPanelManager); return ok }},
	{"BotInfoProvider", func(v any) bool { _, ok := v.(transport.BotInfoProvider); return ok }},
	{"GuildManager", func(v any) bool { _, ok := v.(transport.GuildManager); return ok }},
	{"ShareLinkGenerator", func(v any) bool { _, ok := v.(transport.ShareLinkGenerator); return ok }},
	{"UserInfoProvider", func(v any) bool { _, ok := v.(transport.UserInfoProvider); return ok }},
	{"SessionNotifier", func(v any) bool { _, ok := v.(transport.SessionNotifier); return ok }},
	{"MessageHistoryProvider", func(v any) bool { _, ok := v.(transport.MessageHistoryProvider); return ok }},
	{"ForwardResolver", func(v any) bool { _, ok := v.(transport.ForwardResolver); return ok }},
	{"MaterialManager", func(v any) bool { _, ok := v.(transport.MaterialManager); return ok }},
	{"GroupFileManager", func(v any) bool { _, ok := v.(transport.GroupFileManager); return ok }},
	{"GroupFolderManager", func(v any) bool { _, ok := v.(transport.GroupFolderManager); return ok }},
	{"GroupFileMover", func(v any) bool { _, ok := v.(transport.GroupFileMover); return ok }},
	{"RoleManager", func(v any) bool { _, ok := v.(transport.RoleManager); return ok }},
	{"GuildMemberManager", func(v any) bool { _, ok := v.(transport.GuildMemberManager); return ok }},
	{"ChannelPermissionManager", func(v any) bool { _, ok := v.(transport.ChannelPermissionManager); return ok }},
	{"GuildAPIPermissionManager", func(v any) bool { _, ok := v.(transport.GuildAPIPermissionManager); return ok }},
	{"GuildMuteManager", func(v any) bool { _, ok := v.(transport.GuildMuteManager); return ok }},
	{"PinnedMessageManager", func(v any) bool { _, ok := v.(transport.PinnedMessageManager); return ok }},
	{"ChannelOnlineProvider", func(v any) bool { _, ok := v.(transport.ChannelOnlineProvider); return ok }},
	{"GuildMessageSettingProvider", func(v any) bool { _, ok := v.(transport.GuildMessageSettingProvider); return ok }},
	{"ForumManager", func(v any) bool { _, ok := v.(transport.ForumManager); return ok }},
	{"ChannelAudioManager", func(v any) bool { _, ok := v.(transport.ChannelAudioManager); return ok }},
	{"ProxyFetcher", func(v any) bool { _, ok := v.(transport.ProxyFetcher); return ok }},
	{"MetaProvider", func(v any) bool { _, ok := v.(transport.MetaProvider); return ok }},
	{"InternalCaller", func(v any) bool { _, ok := v.(transport.InternalCaller); return ok }},
	{"OCRService", func(v any) bool { _, ok := v.(transport.OCRService); return ok }},
	{"TypingNotifier", func(v any) bool { _, ok := v.(transport.TypingNotifier); return ok }},
	{"ReactionUserProvider", func(v any) bool { _, ok := v.(transport.ReactionUserProvider); return ok }},
	{"CursorCommitter", func(v any) bool { _, ok := v.(transport.CursorCommitter); return ok }},
}

// Actions 返回 caps 声明的动作名（稳定顺序）。
//
// CapTyping 没有对应的 effect.Action（由 transport.TypingNotifier 承担），
// 因此单独追加。
func actions(caps transport.Capabilities) []string {
	out := make([]string, 0, len(actionSpecs)+1)
	for _, spec := range actionSpecs {
		if caps.Actions.Supports(spec.mask) {
			out = append(out, spec.name)
		}
	}
	if caps.Actions.Supports(transport.CapTyping) {
		out = append(out, "typing")
	}
	return out
}

// Flags 返回 caps 声明的布尔能力名（稳定顺序）。
func flags(caps transport.Capabilities) []string {
	out := make([]string, 0, len(flagSpecs))
	for _, spec := range flagSpecs {
		if spec.get(caps) {
			out = append(out, spec.name)
		}
	}
	return out
}

// Interfaces 返回 v 实现的可选接口名（稳定顺序）。
func interfaces(v any) []string {
	out := make([]string, 0, len(interfaceSpecs))
	for _, spec := range interfaceSpecs {
		if spec.check(v) {
			out = append(out, spec.name)
		}
	}
	return out
}

// ActionEffect 构造一个只检验“该动作是否能编码”的最小效果。
//
// 同时带群聊、父频道、目标用户与消息 ID，让各平台按自己的前置条件取用；
// 平台缺失前置条件而报错时，只能说明该动作未实现。
func actionEffect(action string) (effect.Effect, error) {
	var act effect.Action
	switch action {
	case "send":
		act = effect.ActionSend
	case "edit":
		act = effect.ActionEdit
	case "delete":
		act = effect.ActionDelete
	case "react":
		act = effect.ActionReact
	case "mute":
		act = effect.ActionMute
	case "kick":
		act = effect.ActionKick
	default:
		return effect.Effect{}, fmt.Errorf("conformance: unknown action %q", action)
	}
	return effect.Effect{
		ID:       "conformance-effect",
		DedupKey: "conformance-effect",
		ShardKey: "conformance-shard",
		Action:   act,
		// 使用数值用户 ID，兼容要求 user_id 为数字的适配器（如 Telegram，#373）。
		Target: "10001",
		Chat:   event.Chat{ID: "conformance-chat", IsGroup: true, ParentID: "conformance-guild"},
		Message: effect.Message{
			MessageID: "conformance-message",
			Duration:  time.Minute,
			Segments:  []event.Segment{{Type: event.SegmentText, Text: "conformance"}},
		},
	}, nil
}

// EncodeDropsUnsupported 报告 err 是否表示“平台不支持该动作”。
func encodeDropsUnsupported(err error) bool { return errors.Is(err, transport.ErrNotSupported) }

func account(platform string) identity.AccountRef {
	return identity.AccountRef{Tenant: "conformance", Platform: platform, Account: "1"}
}

// 企业微信 webhook 样本使用的固定凭据；测试用它们生成加密回调。
const wechatConformanceToken = "conformance-token"

// wechatConformanceAESKey 是 32 字节全 7 的 base64：企业微信要求 AES-256 密钥。
var wechatConformanceAESKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))

// Adapters 返回全部平台/模式描述符。
func Adapters() []Adapter {
	return []Adapter{
		oneBotAdapter(),
		oneBotForwardAdapter(),
		oneBotHTTPPostAdapter(),
		telegramAdapter(),
		telegramWebhookAdapter(),
		discordGatewayAdapter(),
		discordInteractionsAdapter(),
		milkyAdapter(),
		satoriWSAdapter(),
		satoriWebhookAdapter(),
		qqWebhookAdapter(),
		qqWSAdapter(),
		wechatWSAdapter(),
		wechatWebhookAdapter(),
		terminalAdapter(),
	}
}

// Matrix 生成能力矩阵。它只构造适配器、读取声明并做一次不联网的 Encode，
// 不会启动监听、拨号或访问平台 API。
func Matrix() ([]Row, error) {
	adapters := Adapters()
	rows := make([]Row, 0, len(adapters))
	for _, a := range adapters {
		h, err := a.New(Env{})
		if err != nil {
			return nil, fmt.Errorf("conformance: %s/%s: %w", a.Name, a.Mode, err)
		}
		caps := h.Capabilities()
		undeclared, err := undeclaredActions(h, caps)
		if err != nil {
			return nil, fmt.Errorf("conformance: %s/%s: %w", a.Name, a.Mode, err)
		}
		rows = append(rows, Row{
			Adapter:    a.Name,
			Mode:       a.Mode,
			Caps:       caps,
			Actions:    actions(caps),
			Flags:      flags(caps),
			Interfaces: interfaces(h),
			Undeclared: undeclared,
			Unverified: append([]Unverified(nil), a.Unverified...),
			Note:       a.Note,
		})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Adapter != rows[j].Adapter {
			return rows[i].Adapter < rows[j].Adapter
		}
		return rows[i].Mode < rows[j].Mode
	})
	return rows, nil
}

func undeclaredActions(h Handle, caps transport.Capabilities) ([]Undeclared, error) {
	var out []Undeclared
	for _, spec := range actionSpecs {
		if caps.Actions.Supports(spec.mask) {
			continue
		}
		e, err := actionEffect(spec.name)
		if err != nil {
			return nil, err
		}
		if _, err := h.Encode(e); err == nil {
			out = append(out, Undeclared{
				Action: spec.name,
				Reason: "Encode 实现但未声明能力位（保守声明，命令门控会拒绝该动作）",
			})
		}
	}
	return out, nil
}

// oneBotAdapter：reverse 模式（本地监听）。
func oneBotAdapter() Adapter {
	return Adapter{
		Name: "onebot",
		Mode: "reverse",
		Note: "forward/http_post 模式的能力声明与 reverse 相同；QuoteEnrich 跟随 onebot.enrich_quote 配置（默认关闭）；MediaDownload 支持事件 URL 直接下载与 get_file/get_image/get_record API 解析（50MiB 上限，错误脱敏 access token）。",
		New: func(Env) (Handle, error) {
			a, err := onebot.New(onebot.Config{
				Account:    account("onebot"),
				ListenAddr: "127.0.0.1:0",
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{oneBotGroupFixture},
		MediaFixtures: onebotMediaFixtures(false),
	}
}

func oneBotForwardAdapter() Adapter {
	return Adapter{
		Name: "onebot",
		Mode: "forward",
		Note: "正向 WS 模式，能力声明与 reverse 相同；MediaDownload 支持事件 URL 直接下载与 API 解析。",
		New: func(env Env) (Handle, error) {
			endpoint := env.URL
			if endpoint == "" {
				endpoint = "ws://127.0.0.1:1/"
			}
			a, err := onebot.New(onebot.Config{
				Account: account("onebot"),
				Mode:    "forward",
				WSURL:   endpoint,
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{oneBotGroupFixture},
		MediaFixtures: onebotMediaFixtures(false),
	}
}

func oneBotHTTPPostAdapter() Adapter {
	return Adapter{
		Name: "onebot",
		Mode: "http_post",
		Note: "HTTP POST 事件模式，能力声明与 reverse 相同；MediaDownload 支持事件 URL 直接下载与 get_file API 解析。",
		New: func(env Env) (Handle, error) {
			apiURL := env.URL
			if apiURL == "" {
				apiURL = "http://127.0.0.1:1"
			}
			a, err := onebot.New(onebot.Config{
				Account:    account("onebot"),
				Mode:       "http_post",
				ListenAddr: "127.0.0.1:0",
				APIURL:     apiURL,
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{oneBotGroupFixture},
		MediaFixtures: onebotMediaFixtures(true),
	}
}

func telegramAdapter() Adapter {
	return Adapter{
		Name: "telegram",
		Mode: "polling",
		Note: "webhook 模式的能力声明与 polling 相同；Mute/Kick 的 Encode 已实现但未声明 CapMute/CapKick；MediaDownload 通过 getFile 解析 file_id 后下载（50MiB 上限，错误脱敏 bot token）。",
		New: func(env Env) (Handle, error) {
			baseURL := env.URL
			if baseURL == "" {
				baseURL = "http://127.0.0.1:1"
			}
			a, err := telegram.New(telegram.Config{
				Account: account("telegram"),
				Token:   "conformance-token",
				BaseURL: baseURL,
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{telegramGroupFixture},
		MediaFixtures: []MediaFixture{telegramMediaFixture()},
	}
}

func telegramWebhookAdapter() Adapter {
	return Adapter{
		Name: "telegram",
		Mode: "webhook",
		Note: "webhook 模式的能力声明与 polling 相同，差别只在入站传输；Mute/Kick 仍为保守未声明；MediaDownload 与 polling 相同。",
		New: func(env Env) (Handle, error) {
			baseURL := env.URL
			if baseURL == "" {
				baseURL = "http://127.0.0.1:1"
			}
			a, err := telegram.New(telegram.Config{
				Account:    account("telegram"),
				Token:      "conformance-token",
				BaseURL:    baseURL,
				Mode:       "webhook",
				ListenAddr: "127.0.0.1:0",
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{telegramGroupFixture},
		MediaFixtures: []MediaFixture{telegramMediaFixture()},
	}
}

func discordGatewayAdapter() Adapter {
	return Adapter{
		Name: "discord",
		Mode: "gateway",
		Note: "gateway 支持分片（Shardable）：未连接时 Shard() 返回 0/1/false，连上后才有真实 shard；interactions 模式没有 shard。两种模式都有交互入站，Buttons/Ephemeral 一致；消息 Decode 设置 MentionAware 并按机器人用户 ID 标记 mention 的 IsSelf/DirectedAtBot（gateway 从 READY 学习，interactions 可用 BotUserID 配置提供）；ActionSend 将文本与 URL 媒体按行合并进 content，本地 file_path 媒体作为同一条消息的 multipart 附件按顺序全部发送（单条最多 10 个，超限/空路径/缺文件返回错误；同一段同时提供 file_path 与 URL 时本地文件优先）；MediaDownload 使用附件 CDN URL（不向第三方发送 bot token，30s/8MiB 上限，错误脱敏 token）。",
		New: func(Env) (Handle, error) {
			a, err := discord.New(discord.Config{
				Account:   account("discord"),
				Token:     "conformance-token",
				Mode:      "gateway",
				BotUserID: "bot",
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{discordGroupFixture, discordMentionFixture},
		MediaFixtures: discordMediaFixtures(),
		Unverified: []Unverified{
			{"ack_deadline", "Discord 要求 3 秒内 ACK；gateway 入站调用 InteractionRespond 完成 deferred 响应，mock 无法验证平台侧计时，只能验证 AckInteraction 幂等"},
		},
	}
}

func discordInteractionsAdapter() Adapter {
	return Adapter{
		Name: "discord",
		Mode: "interactions",
		Note: "ActionSend/followup 与 gateway 一致：文本与 URL 进入 content，本地 file_path 作为 multipart 附件按顺序全部发送（单条最多 10 个，超限/空路径/缺文件返回错误）；消息 Decode 设置 MentionAware 并按 BotUserID 标记 mention IsSelf/DirectedAtBot；MediaDownload 与 gateway 一致（附件 CDN URL，错误脱敏 token）。",
		New: func(Env) (Handle, error) {
			a, err := discord.New(discord.Config{
				Account:    account("discord"),
				Token:      "conformance-token",
				Mode:       "interactions",
				ListenAddr: "127.0.0.1:0",
				// 32 字节全零 Ed25519 公钥；只用于构造，不校验任何请求。
				PublicKey: strings.Repeat("0", 64),
				BotUserID: "bot",
				Now:       func() time.Time { return time.Unix(1700000000, 0) },
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{discordInteractionFixture, discordMentionFixture},
		MediaFixtures: discordMediaFixtures(),
		Unverified: []Unverified{
			{"ack_deadline", "Discord 要求 3 秒内 ACK；webhook 入站直接写 type=5 deferred 响应，mock 无法验证平台侧计时，只能验证 AckInteraction 幂等"},
		},
	}
}

func milkyAdapter() Adapter {
	return Adapter{
		Name: "milky",
		Mode: "ws",
		Note: "Milky 固定使用 WS 事件 + HTTP API，没有第二种接入模式；ActionSend 的 image/record/video 段使用官方 uri 字段（http(s):// 直接透传，本地 file_path 在 Encode 阶段读取并编码为 base64://，缺失/不可读/空/超限路径在发送前返回错误），SegmentFile 仍走 upload_*_file；MediaDownload 支持 temp_url 直接下载与 resource_id 经 get_resource_temp_url API 解析（100MiB/60s 上限，错误脱敏 access token）。",
		New: func(env Env) (Handle, error) {
			baseURL := env.URL
			if baseURL == "" {
				baseURL = "http://127.0.0.1:1"
			}
			a, err := milky.New(milky.Config{
				Account:     account("milky"),
				BaseURL:     baseURL,
				AccessToken: conformanceMilkyToken,
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{milkyGroupFixture},
		MediaFixtures: milkyMediaFixtures(),
	}
}

func satoriWSAdapter() Adapter {
	return Adapter{
		Name: "satori",
		Mode: "ws",
		Note: "ws 与 webhook 的能力声明相同（都不随接入方式变化）；网关事件靠 CommitCursor 提交 SN；MediaDownload 通过 Satori proxy 路由（Bearer 鉴权、30MiB 上限、错误脱敏 token）。",
		New: func(env Env) (Handle, error) {
			serverURL := env.URL
			if serverURL == "" {
				serverURL = "http://127.0.0.1:1"
			}
			a, err := satori.New(satori.Config{
				Account:   account("satori"),
				ServerURL: serverURL,
				Token:     "conformance-token",
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{satoriMessageFixture},
		MediaFixtures: []MediaFixture{satoriMediaFixture()},
	}
}

func satoriWebhookAdapter() Adapter {
	return Adapter{
		Name: "satori",
		Mode: "webhook",
		Note: "MediaDownload 与 ws 相同，通过 Satori proxy 路由下载。",
		New: func(env Env) (Handle, error) {
			serverURL := env.URL
			if serverURL == "" {
				serverURL = "http://127.0.0.1:1"
			}
			a, err := satori.New(satori.Config{
				Account:    account("satori"),
				ServerURL:  serverURL,
				Token:      "conformance-token",
				Mode:       "webhook",
				ListenAddr: "127.0.0.1:0",
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{satoriMessageFixture},
		MediaFixtures: []MediaFixture{satoriMediaFixture()},
	}
}

func qqWebhookAdapter() Adapter {
	return Adapter{
		Name: "qq",
		Mode: "webhook",
		Note: "webhook 与 ws 的能力声明相同，差别只在入站传输；CapReact 仅在频道消息有效（ChannelReactions）。频道图片通过 image URL 发送，频道本地图片/文件返回 ErrNotSupported（#371）；MediaDownload 通过附件 URL + QQBot access token 下载（200MiB/60s 上限，错误脱敏 token/app secret）；富媒体上传支持 ≤5MB 直传与 ≤200MB 分片上传（图片/视频/语音/文件）。",
		New: func(env Env) (Handle, error) {
			baseURL := env.URL
			if baseURL == "" {
				baseURL = "http://127.0.0.1:1"
			}
			a, err := qq.New(qq.Config{
				Account:           account("qq"),
				AppID:             "conformance-app",
				AppSecret:         "conformance-secret",
				Mode:              "webhook",
				BaseURL:           baseURL,
				TokenURL:          baseURL + "/token",
				ListenAddr:        "127.0.0.1:0",
				Now:               func() time.Time { return time.Unix(1700000000, 0) },
				TrustedMediaHosts: conformanceTrustedMediaHosts(baseURL),
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{qqGroupFixture},
		MediaFixtures: qqMediaFixtures(),
		Unverified: []Unverified{
			{"passive_window", "QQ 被动回复窗口由平台文档定义：单聊 60 分钟/4 次、群聊 60 分钟/5 次（管理员 50 次）、频道与频道私信 5 分钟；Capabilities 报告最大窗口 60 分钟，mock 只能验证 ticket 存在与过期"},
			{"ack_deadline", "QQ 互动事件要求 3 秒内 PUT /interactions/{id} 回应；mock 只能验证请求路径/幂等与 AckDeadline 声明"},
		},
	}
}

func qqWSAdapter() Adapter {
	return Adapter{
		Name: "qq",
		Mode: "ws",
		Note: "MediaDownload 与 webhook 相同（附件 URL + QQBot access token 下载，错误脱敏）；网关事件序号只在 spool durable append 后通过 Ack/CommitCursor 推进，Nack/失败触发重连并向平台发 op6 Resume 从最后已提交序号重放（#537）。",
		New: func(env Env) (Handle, error) {
			baseURL := env.URL
			if baseURL == "" {
				baseURL = "http://127.0.0.1:1"
			}
			a, err := qq.New(qq.Config{
				Account:           account("qq"),
				AppID:             "conformance-app",
				AppSecret:         "conformance-secret",
				Mode:              "ws",
				BaseURL:           baseURL,
				TokenURL:          baseURL + "/token",
				TrustedMediaHosts: conformanceTrustedMediaHosts(baseURL),
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{qqGroupFixture},
		MediaFixtures: qqMediaFixtures(),
		Unverified: []Unverified{
			{"passive_window", "QQ 被动回复窗口由平台文档定义：单聊 60 分钟/4 次、群聊 60 分钟/5 次（管理员 50 次）、频道与频道私信 5 分钟；Capabilities 报告最大窗口 60 分钟，mock 只能验证 ticket 存在与过期"},
			{"ack_deadline", "QQ 互动事件要求 3 秒内 PUT /interactions/{id} 回应；mock 只能验证请求路径/幂等与 AckDeadline 声明"},
		},
	}
}

func conformanceTrustedMediaHosts(rawURL string) []string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" {
		return nil
	}
	return []string{parsed.Hostname()}
}

func wechatWSAdapter() Adapter {
	return Adapter{
		Name: "wechat",
		Mode: "ws",
		Note: "只有长连接模式声明 MediaUpload/Stream；两者都要求入站回调的 req_id 作为回复授权；MediaDownload 两种模式都支持（入站 URL + aeskey 解密）；每 ticket 被动回复至多一帧，媒体与文本/按钮组合在发送前返回 typed ErrNotSupported（#542）；媒体上传缓存按 (platform, account, kind, filename, sha256) 隔离并校验 kind/name 元数据，旧的无元数据条目按未命中重新上传（#594）。",
		New: func(env Env) (Handle, error) {
			endpoint := env.URL
			if endpoint == "" {
				endpoint = "ws://127.0.0.1:1/"
			}
			a, err := wechat.New(wechat.Config{
				Account:        account("wechat"),
				BotID:          "conformance-bot",
				Mode:           wechat.ModeWS,
				Secret:         "conformance-secret",
				Endpoint:       endpoint,
				ReconnectDelay: time.Hour,
				DialTimeout:    time.Second,
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{wechatGroupFixture},
		MediaFixtures: append([]MediaFixture{wechatMediaFixture()}, wechatMediaDecryptFailureFixture()),
		Unverified: []Unverified{
			{"passive_window", "被动回复窗口（1 小时/1 条）是平台文档定义，mock 只能验证 ticket 存在与组合编码拒绝，无法验证平台侧过期"},
			{"ack_deadline", "企业微信要求 5 秒内响应；长连接入站已回帧，mock 无法验证平台侧计时，只能验证 AckInteraction 幂等"},
		},
	}
}

func wechatWebhookAdapter() Adapter {
	return Adapter{
		Name: "wechat",
		Mode: "webhook",
		Note: "webhook 模式只有被动回复：必须带入站回调的 response_url 才能发送，且不声明 MediaUpload/Stream；MediaDownload 仍支持入站 URL + aeskey 解密；每 ticket 被动回复至多一帧，媒体与文本/按钮组合在发送前返回 typed ErrNotSupported（#542）。",
		New: func(Env) (Handle, error) {
			a, err := wechat.New(wechat.Config{
				Account:        account("wechat"),
				BotID:          "conformance-bot",
				Mode:           wechat.ModeWebhook,
				Token:          wechatConformanceToken,
				EncodingAESKey: wechatConformanceAESKey,
				ListenAddr:     "127.0.0.1:0",
				Now:            func() time.Time { return time.Unix(1700000001, 0) },
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode:        []Fixture{wechatGroupFixture},
		MediaFixtures: append([]MediaFixture{wechatMediaFixture()}, wechatMediaDecryptFailureFixture()),
		Unverified: []Unverified{
			{"passive_window", "被动回复窗口（1 小时/1 条）是平台文档定义，mock 只能验证 ticket 存在与组合编码拒绝，无法验证平台侧过期"},
			{"ack_deadline", "企业微信要求 5 秒内响应；webhook 入站立即返回 HTTP 200，mock 无法验证平台侧计时，只能验证 AckInteraction 幂等"},
		},
	}
}

func terminalAdapter() Adapter {
	return Adapter{
		Name: "terminal",
		Mode: "stdin",
		Note: "本地调试终端：只有文本发送，没有平台管理接口；不支持统一入站媒体下载（返回 ErrNotSupported）。",
		New: func(Env) (Handle, error) {
			a, err := terminal.New(terminal.Config{
				Account: account("terminal"),
				Input:   strings.NewReader(""),
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Decode: []Fixture{terminalFixture},
	}
}

// 入站样本：全部来自各适配器已有测试的真实 wire 形状。
var (
	fixtureTime1700000000 = time.Unix(1700000000, 0).UTC()
	fixtureTimeQQ         = time.Unix(1700028800, 0).UTC()

	oneBotGroupFixture = Fixture{
		Name: "group-message",
		Payload: `{
  "post_type":"message",
  "message_type":"group",
  "sub_type":"normal",
  "time":1700000000,
  "self_id":10001,
  "message_id":42,
  "group_id":20002,
  "user_id":30003,
  "raw_message":"hello",
  "message":[
    {"type":"text","data":{"text":"hello "}},
    {"type":"at","data":{"qq":"10001"}},
    {"type":"image","data":{"url":"https://example.com/a.png"}},
    {"type":"reply","data":{"id":"41"}}
  ],
  "sender":{"user_id":30003,"nickname":"alice","card":"alice-card","role":"admin"}
}`,
		Kind:          event.KindGroupMessage,
		ChatID:        "20002",
		ChatIsGroup:   true,
		SenderID:      "30003",
		SenderName:    "alice-card",
		SenderRole:    event.GroupRoleAdmin,
		SegmentCount:  4,
		FirstSegment:  event.SegmentText,
		OccurredAt:    fixtureTime1700000000,
		NativeID:      "42",
		MentionAware:  true,
		DirectedAtBot: true,
		Mentions:      []event.User{{ID: "10001", IsSelf: true}},
		Segments: []SegmentExpect{
			{Type: event.SegmentText, Text: "hello "},
			{Type: event.SegmentMention, UserID: "10001"},
			{Type: event.SegmentImage, URL: "https://example.com/a.png"},
			{Type: event.SegmentReply, ReplyToID: "41"},
		},
	}

	telegramGroupFixture = Fixture{
		Name: "supergroup-photo",
		Payload: `{"update_id":7,"message":{"message_id":42,"date":1700000000,` +
			`"chat":{"id":-1001,"type":"supergroup","title":"g"},` +
			`"from":{"id":5,"first_name":"Alice","username":"alice"},` +
			`"text":"hi","photo":[{"file_id":"small"},{"file_id":"big"}]}}`,
		Kind:         event.KindGroupMessage,
		ChatID:       "-1001",
		ChatIsGroup:  true,
		SenderID:     "5",
		SenderName:   "alice",
		SegmentCount: 2,
		FirstSegment: event.SegmentText,
		OccurredAt:   fixtureTime1700000000,
		NativeID:     "42",
		MentionAware: true,
		Segments: []SegmentExpect{
			{Type: event.SegmentText, Text: "hi"},
			{Type: event.SegmentImage, Extra: map[string]string{"telegram_file_id": "big"}},
		},
	}

	discordGroupFixture = Fixture{
		Name: "guild-message-create",
		Payload: `{"type":"message_create","channel_id":"c1","guild_id":"g1",` +
			`"occurred_at":"2023-11-14T22:13:20Z",` +
			`"message":{"id":"m1","channel_id":"c1","guild_id":"g1","content":"hello",` +
			`"author":{"id":"u1","username":"alice"}}}`,
		Kind:         event.KindGroupMessage,
		ChatID:       "c1",
		ChatIsGroup:  true,
		ParentID:     "g1",
		SenderID:     "u1",
		SenderName:   "alice",
		SegmentCount: 1,
		FirstSegment: event.SegmentText,
		OccurredAt:   fixtureTime1700000000,
		NativeID:     "m1",
		MentionAware: true,
		Segments: []SegmentExpect{
			{Type: event.SegmentText, Text: "hello"},
		},
	}

	discordMentionFixture = Fixture{
		Name: "guild-message-mentions",
		Payload: `{"type":"message_create","channel_id":"c1","guild_id":"g1",` +
			`"occurred_at":"2023-11-14T22:13:20Z",` +
			`"message":{"id":"m2","channel_id":"c1","guild_id":"g1",` +
			`"content":"<@bot> /mute <@u2>",` +
			`"author":{"id":"u1","username":"alice"},` +
			`"mentions":[{"id":"bot","username":"Remilia","bot":true},{"id":"u2","username":"alice"}]}}`,
		Kind:          event.KindGroupMessage,
		ChatID:        "c1",
		ChatIsGroup:   true,
		ParentID:      "g1",
		SenderID:      "u1",
		SenderName:    "alice",
		SegmentCount:  1,
		FirstSegment:  event.SegmentText,
		OccurredAt:    fixtureTime1700000000,
		NativeID:      "m2",
		MentionAware:  true,
		DirectedAtBot: true,
		Mentions: []event.User{
			{ID: "bot", DisplayName: "Remilia", IsBot: true, IsSelf: true},
			{ID: "u2", DisplayName: "alice"},
		},
		Segments: []SegmentExpect{
			{Type: event.SegmentText, Text: "<@bot> /mute <@u2>"},
		},
	}

	discordInteractionFixture = Fixture{
		Name: "interaction-create",
		Payload: `{"type":"interaction_create","channel_id":"c1","guild_id":"g1",` +
			`"occurred_at":"2023-11-14T22:13:20Z",` +
			`"interaction":{"id":"i1","type":2,"channel_id":"c1","guild_id":"g1",` +
			`"token":"tok","data":{"name":"ping","custom_id":"btn"},"member":{"user":{"id":"u1","username":"alice"}}}}`,
		Kind:         event.KindInteraction,
		ChatID:       "c1",
		ChatIsGroup:  true,
		ParentID:     "g1",
		SenderID:     "u1",
		OccurredAt:   fixtureTime1700000000,
		NativeID:     "i1",
		SegmentCount: 1,
		FirstSegment: event.SegmentText,
		Segments: []SegmentExpect{
			{Type: event.SegmentText, Text: "/ping"},
		},
	}

	milkyGroupFixture = Fixture{
		Name: "message-receive-group",
		Payload: `{
  "event_type":"message_receive",
  "time":1700000000,
  "data":{
    "message_scene":"group",
    "peer_id":20002,
    "message_seq":42,
    "sender_id":30003,
    "segments":[
      {"type":"text","data":{"text":"hello "}},
      {"type":"mention","data":{"user_id":10001}},
      {"type":"image","data":{"resource_id":"img-1"}}
    ],
    "group":{"group_name":"g"},
    "group_member":{"nickname":"alice","card":"alice-card","role":"admin"}
  }
}`,
		Kind:         event.KindGroupMessage,
		ChatID:       "20002",
		ChatIsGroup:  true,
		SenderID:     "30003",
		SenderName:   "alice-card",
		SenderRole:   event.GroupRoleAdmin,
		SegmentCount: 3,
		FirstSegment: event.SegmentText,
		OccurredAt:   fixtureTime1700000000,
		NativeID:     "42",
		MentionAware: true,
		Mentions:     []event.User{{ID: "10001"}},
		Segments: []SegmentExpect{
			{Type: event.SegmentText, Text: "hello "},
			{Type: event.SegmentMention, UserID: "10001"},
			{Type: event.SegmentImage, URL: "img-1"},
		},
	}

	satoriMessageFixture = Fixture{
		Name: "message-created",
		Payload: `{
  "sn": 11,
  "type": "message-created",
  "timestamp": 1700000000,
  "message": {
    "id": "m1",
    "content": "<at id=\"10001\"/> hello <img src=\"https://example.com/a.png\"/>",
    "channel": {"id": "c1", "type": 0, "name": "general"},
    "guild": {"id": "g1", "name": "guild"},
    "user": {"id": "u1", "name": "alice"}
  }
}`,
		Kind:         event.KindGroupMessage,
		ChatID:       "c1",
		ChatIsGroup:  true,
		ParentID:     "g1",
		SenderID:     "u1",
		SenderName:   "alice",
		SegmentCount: 3,
		FirstSegment: event.SegmentMention,
		OccurredAt:   fixtureTime1700000000,
		NativeID:     "m1",
		MentionAware: true,
		Mentions:     []event.User{{ID: "10001"}},
		Segments: []SegmentExpect{
			{Type: event.SegmentMention, UserID: "10001"},
			{Type: event.SegmentText, Text: " hello "},
			{Type: event.SegmentImage, URL: "https://example.com/a.png"},
		},
	}

	qqGroupFixture = Fixture{
		Name: "group-at-message-create",
		Payload: `{"t":"GROUP_AT_MESSAGE_CREATE","id":"evt-1","d":{"id":"msg-1",` +
			`"content":"<@!bot> /ping","timestamp":"2023-11-15T06:13:20Z","group_openid":"g1",` +
			`"author":{"member_openid":"u1","member_nickname":"alice","member_role":"admin"}}}`,
		Kind:          event.KindGroupMessage,
		ChatID:        "g1",
		ChatIsGroup:   true,
		SenderID:      "u1",
		SenderName:    "alice",
		SenderRole:    event.GroupRoleAdmin,
		SegmentCount:  2,
		FirstSegment:  event.SegmentMention,
		OccurredAt:    fixtureTimeQQ,
		NativeID:      "msg-1",
		MentionAware:  true,
		DirectedAtBot: true,
		Mentions:      []event.User{{ID: "bot", IsSelf: true}},
		Segments: []SegmentExpect{
			{Type: event.SegmentMention, UserID: "bot"},
			{Type: event.SegmentText, Text: "/ping"},
		},
	}

	wechatGroupFixture = Fixture{
		Name: "group-text",
		Payload: `{"msgid":"m1","create_time":1700000000,"chatid":"g1","chattype":"group",` +
			`"from":{"userid":"u1"},"msgtype":"text","text":{"content":"/ping"}}`,
		Kind:         event.KindGroupMessage,
		ChatID:       "g1",
		ChatIsGroup:  true,
		SenderID:     "u1",
		SegmentCount: 1,
		FirstSegment: event.SegmentText,
		OccurredAt:   fixtureTime1700000000,
		NativeID:     "m1",
		Segments: []SegmentExpect{
			{Type: event.SegmentText, Text: "/ping"},
		},
	}

	terminalFixture = Fixture{
		Name:         "local-line",
		Payload:      `{"text":"hello"}`,
		Kind:         event.KindGroupMessage,
		ChatID:       "terminal",
		ChatIsGroup:  true,
		SenderID:     "local",
		SenderName:   "local",
		SegmentCount: 1,
		FirstSegment: event.SegmentText,
		NativeID:     "",
		Segments: []SegmentExpect{
			{Type: event.SegmentText, Text: "hello"},
		},
	}
)
