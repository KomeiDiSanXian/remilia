package transport

import (
	"context"
	"time"
)

// ActionMask 是平台支持的效果动作位图。
type ActionMask uint32

const (
	CapSend ActionMask = 1 << iota
	CapEdit
	CapDelete
	// CapReact 表示 ActionReact 的添加与取消回应（ReactionRemove）均可用。
	CapReact
	CapTyping
	// CapMute / CapKick 是群管动作。适配器只有真正实现对应 effect.Action
	// 的 Encode 才能声明，否则能力门控命令会发出无法完成的操作（#278）。
	CapMute
	CapKick
)

// Supports 报告是否支持某个动作。
func (m ActionMask) Supports(action ActionMask) bool { return m&action != 0 }

// PassiveLimits 描述被动回复窗口。
type PassiveLimits struct {
	// MaxAge 是 ticket 的最长有效期；0 表示平台没有被动窗口。
	MaxAge time.Duration
	// MaxReplies 是同一入口事件允许的回复条数；0 表示平台不限制/未知。
	MaxReplies int
}

// Capabilities 是账号级平台能力声明。
//
// 适配器实现 CapabilityReporter 即可让控制面/插件查询；不属于 Source/Codec/Sink
// 的必需接口，避免破坏已有实现。
type Capabilities struct {
	Actions       ActionMask
	MaxTextBytes  int
	MaxMediaBytes int64
	MediaUpload   bool
	// MediaDownload 表示适配器实现 transport.MediaDownloader，支持把入站媒体
	// 下载（并按平台规则解密）为内容寻址引用（#433）。未声明的适配器调用
	// DownloadInboundMedia 必须返回 typed ErrNotSupported。
	MediaDownload bool
	MultiMedia    bool
	Buttons       bool
	Embeds        bool
	Ephemeral     bool
	// Markdown 表示适配器接受 effect.Message.Markdown 并按 Markdown 渲染。
	Markdown bool
	// ARK 表示适配器接受 effect.Message.ARK（目前仅 QQ 官方）。
	ARK bool
	// Materials 表示适配器实现 transport.MaterialManager。
	Materials bool
	// ChannelReactions 表示 ActionReact 仅在频道/服务器消息上有效
	// （QQ 官方频道）。普通群聊回应仍由 CapReact 声明。
	ChannelReactions bool
	Shardable        bool
	// Forward 表示适配器接受 effect.Message.Forward 并发送合并转发。
	Forward bool
	// Stream 表示适配器接受 effect.Message.Stream 并发送平台原生流式消息。
	// 未声明时，transport.StreamFallback 会丢弃非 Final 分片，只把 Final
	// 分片作为普通消息发送；其他平台可以后续逐账号开启（#184）。
	Stream bool
	// QuoteEnrich 表示入站引用段会附带被引用消息内容
	// （event.Segment.Extra["quoted"] 等），通常是适配器可选配置。
	QuoteEnrich bool
	// GroupFiles 表示适配器实现 transport.GroupFileManager。
	GroupFiles bool
	// GroupFolders 表示适配器实现 transport.GroupFolderManager / GroupFileMover。
	GroupFolders bool
	// GuildRoles 表示适配器实现 transport.RoleManager。
	GuildRoles bool
	// ProxyFetch 表示适配器实现 transport.ProxyFetcher。
	ProxyFetch bool
	// MetaAPI 表示适配器实现 transport.MetaProvider。
	MetaAPI bool
	// InternalAPI 表示适配器实现 transport.InternalCaller。
	InternalAPI bool
	// OCR 表示适配器实现 transport.OCRService。
	OCR         bool
	Passive     PassiveLimits
	AckDeadline time.Duration
}

// CapabilityReporter 由平台适配器实现。
type CapabilityReporter interface {
	Capabilities() Capabilities
}

// Media 是待上传的媒体。
type Media struct {
	Data []byte
	URL  string
	MIME string
	Name string
	Size int64
	// Hash 是内容的 sha256 引用（#238）。media.Uploader 会用它从缓存取回
	// 字节，避免重新下载已过期/不可达的平台 URL。
	Hash string
}

// MediaUploader 由支持上传的平台实现；返回平台媒体 ID 或可发送 URL。
//
// 实现必须按内容哈希幂等：outbox 重试不能重复上传。
type MediaUploader interface {
	UploadMedia(ctx context.Context, media Media) (string, error)
}

// MediaResolver 由支持把平台媒体 ID 换成可下载 URL 的平台实现。
type MediaResolver interface {
	ResolveMedia(ctx context.Context, mediaID string) (string, error)
}
