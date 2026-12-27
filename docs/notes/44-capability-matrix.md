<!-- 代码生成文件，请勿手工编辑。重新生成：go run ./cmd/transport-matrix -->
# 适配器能力矩阵（生成，v2）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）
>
> **本文件由 `cmd/transport-matrix` 从 `transport/conformance` 的适配器声明生成，不要手工编辑。**
> 手工对照表见 [39-v1-platform-parity.md](39-v1-platform-parity.md)；本表只描述当前 v2 代码里
> `Capabilities()` 的声明与 `Encode`/可选接口的实际能力。

重新生成：

```bash
go run ./cmd/transport-matrix                     # 重写本文件
go run ./cmd/transport-matrix -check              # 校验是否最新（CI 同款）
go test -count=1 -race ./transport/conformance/... # 一致性套件
```

新增/修改适配器的步骤见 `transport/conformance/README.md`。

## 动作与能力位

| 适配器 | 模式 | 动作（ActionMask） | 能力位 | 文本上限 | 媒体上限 | 被动窗口 |
|---|---|---|---|---|---|---|
| discord | gateway | send, edit, delete, react, mute, kick | media_upload, media_download, multi_media, buttons, embeds, ephemeral, shardable | 2000 字节 | 8 MiB | — |
| discord | interactions | send, edit, delete, react, mute, kick | media_upload, media_download, multi_media, buttons, embeds, ephemeral | 2000 字节 | 8 MiB | — |
| milky | ws | send, delete, react | media_upload, media_download, forward, group_files, group_folders | 4500 字节 | 100 MiB | — |
| onebot | forward | send, delete, mute, kick | media_upload, media_download, forward, group_files, ocr | 4500 字节 | — | — |
| onebot | http_post | send, delete, mute, kick | media_upload, media_download, forward, group_files, ocr | 4500 字节 | — | — |
| onebot | reverse | send, delete, mute, kick | media_upload, media_download, forward, group_files, ocr | 4500 字节 | — | — |
| qq | webhook | send, delete, react, typing | media_upload, media_download, buttons, markdown, ark, materials, channel_reactions, stream | 4000 字节 | 200 MiB | 1h |
| qq | ws | send, delete, react, typing | media_upload, media_download, buttons, markdown, ark, materials, channel_reactions, shardable, stream | 4000 字节 | 200 MiB | 1h |
| satori | webhook | send, edit, delete, react | media_upload, media_download, buttons, guild_roles, proxy_fetch, meta_api, internal_api | 4000 字节 | 30 MiB | — |
| satori | ws | send, edit, delete, react | media_upload, media_download, buttons, guild_roles, proxy_fetch, meta_api, internal_api | 4000 字节 | 30 MiB | — |
| telegram | polling | send, edit, delete, react | media_upload, media_download, buttons | 4096 字节 | 50 MiB | — |
| telegram | webhook | send, edit, delete, react | media_upload, media_download, buttons | 4096 字节 | 50 MiB | — |
| terminal | stdin | send | — | 不限/未知 | — | — |
| wechat | webhook | send | media_download, buttons | 20480 字节 | — | 1h / 1 条 |
| wechat | ws | send | media_upload, media_download, buttons, stream | 20480 字节 | 20 MiB | 1h / 1 条 |

## 可选管理接口

接口定义见 `transport/management.go` 与 `transport/media.go`；能力位为 true 时适配器
必须实现对应接口（见一致性套件）。

| 适配器 | 模式 | 已实现的接口 |
|---|---|---|
| discord | gateway | MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, UserInfoProvider, SessionNotifier, MessageHistoryProvider, TypingNotifier |
| discord | interactions | MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, UserInfoProvider, SessionNotifier, MessageHistoryProvider, TypingNotifier |
| milky | ws | MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, UserInfoProvider, SessionNotifier, MessageHistoryProvider, ForwardResolver, GroupFileManager, GroupFolderManager, GroupFileMover |
| onebot | forward | MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, UserInfoProvider, SessionNotifier, MessageHistoryProvider, ForwardResolver, GroupFileManager, OCRService |
| onebot | http_post | MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, UserInfoProvider, SessionNotifier, MessageHistoryProvider, ForwardResolver, GroupFileManager, OCRService |
| onebot | reverse | MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, UserInfoProvider, SessionNotifier, MessageHistoryProvider, ForwardResolver, GroupFileManager, OCRService |
| qq | webhook | MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, GroupBotStateProvider, GroupAnnouncementProvider, GroupBlacklistManager, GroupMuteStateProvider, GroupJoinRequestManager, JoinApprovalStrategyManager, BotMenuManager, CommandPanelManager, BotInfoProvider, GuildManager, ShareLinkGenerator, UserInfoProvider, MaterialManager, RoleManager, GuildMemberManager, ChannelPermissionManager, GuildAPIPermissionManager, GuildMuteManager, PinnedMessageManager, ChannelOnlineProvider, GuildMessageSettingProvider, ForumManager, ChannelAudioManager, TypingNotifier, ReactionUserProvider, CursorCommitter |
| qq | ws | MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, GroupBotStateProvider, GroupAnnouncementProvider, GroupBlacklistManager, GroupMuteStateProvider, GroupJoinRequestManager, JoinApprovalStrategyManager, BotMenuManager, CommandPanelManager, BotInfoProvider, GuildManager, ShareLinkGenerator, UserInfoProvider, MaterialManager, RoleManager, GuildMemberManager, ChannelPermissionManager, GuildAPIPermissionManager, GuildMuteManager, PinnedMessageManager, ChannelOnlineProvider, GuildMessageSettingProvider, ForumManager, ChannelAudioManager, TypingNotifier, ReactionUserProvider, CursorCommitter |
| satori | webhook | MediaUploader, MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, UserInfoProvider, SessionNotifier, MessageHistoryProvider, RoleManager, ProxyFetcher, MetaProvider, InternalCaller, CursorCommitter |
| satori | ws | MediaUploader, MediaDownloader, GroupManager, AutoModerator, GroupInfoProvider, UserInfoProvider, SessionNotifier, MessageHistoryProvider, RoleManager, ProxyFetcher, MetaProvider, InternalCaller, CursorCommitter |
| telegram | polling | MediaResolver, MediaDownloader, UserInfoProvider, TypingNotifier, CursorCommitter |
| telegram | webhook | MediaResolver, MediaDownloader, UserInfoProvider, TypingNotifier, CursorCommitter |
| terminal | stdin | MediaDownloader |
| wechat | webhook | MediaUploader, MediaDownloader, SessionNotifier |
| wechat | ws | MediaUploader, MediaDownloader, SessionNotifier |

## 声明缺口与未验证项

"未声明但可编码"是保守声明：`Encode` 能完成动作，但 `Capabilities()` 没有置位，
命令门控会拒绝该动作。它被快照测试锁定，修正声明或据实记录都可以，但不能静默漂移。

| 适配器 | 模式 | 未声明但可编码 | 未验证 | 备注 |
|---|---|---|---|---|
| discord | gateway | — | ack_deadline: Discord 要求 3 秒内 ACK；gateway 入站调用 InteractionRespond 完成 deferred 响应，mock 无法验证平台侧计时，只能验证 AckInteraction 幂等 | gateway 支持分片（Shardable）：未连接时 Shard() 返回 0/1/false，连上后才有真实 shard；interactions 模式没有 shard。两种模式都有交互入站，Buttons/Ephemeral 一致；消息 Decode 设置 MentionAware 并按机器人用户 ID 标记 mention 的 IsSelf/DirectedAtBot（gateway 从 READY 学习，interactions 可用 BotUserID 配置提供）；ActionSend 将文本与 URL 媒体按行合并进 content，本地 file_path 媒体作为同一条消息的 multipart 附件按顺序全部发送（单条最多 10 个，超限/空路径/缺文件返回错误；同一段同时提供 file_path 与 URL 时本地文件优先）；MediaDownload 使用附件 CDN URL（不向第三方发送 bot token，30s/8MiB 上限，错误脱敏 token）。 |
| discord | interactions | — | ack_deadline: Discord 要求 3 秒内 ACK；webhook 入站直接写 type=5 deferred 响应，mock 无法验证平台侧计时，只能验证 AckInteraction 幂等 | ActionSend/followup 与 gateway 一致：文本与 URL 进入 content，本地 file_path 作为 multipart 附件按顺序全部发送（单条最多 10 个，超限/空路径/缺文件返回错误）；消息 Decode 设置 MentionAware 并按 BotUserID 标记 mention IsSelf/DirectedAtBot；MediaDownload 与 gateway 一致（附件 CDN URL，错误脱敏 token）。 |
| milky | ws | — | — | Milky 固定使用 WS 事件 + HTTP API，没有第二种接入模式；ActionSend 的 image/record/video 段使用官方 uri 字段（http(s):// 直接透传，本地 file_path 在 Encode 阶段读取并编码为 base64://，缺失/不可读/空/超限路径在发送前返回错误），SegmentFile 仍走 upload_*_file；MediaDownload 支持 temp_url 直接下载与 resource_id 经 get_resource_temp_url API 解析（100MiB/60s 上限，错误脱敏 access token）。 |
| onebot | forward | — | — | 正向 WS 模式，能力声明与 reverse 相同；MediaDownload 支持事件 URL 直接下载与 API 解析。 |
| onebot | http_post | — | — | HTTP POST 事件模式，能力声明与 reverse 相同；MediaDownload 支持事件 URL 直接下载与 get_file API 解析。 |
| onebot | reverse | — | — | forward/http_post 模式的能力声明与 reverse 相同；QuoteEnrich 跟随 onebot.enrich_quote 配置（默认关闭）；MediaDownload 支持事件 URL 直接下载与 get_file/get_image/get_record API 解析（50MiB 上限，错误脱敏 access token）。 |
| qq | webhook | — | passive_window: QQ 被动回复窗口由平台文档定义：单聊 60 分钟/4 次、群聊 60 分钟/5 次（管理员 50 次）、频道与频道私信 5 分钟；Capabilities 报告最大窗口 60 分钟，mock 只能验证 ticket 存在与过期<br>ack_deadline: QQ 互动事件要求 3 秒内 PUT /interactions/{id} 回应；mock 只能验证请求路径/幂等与 AckDeadline 声明 | webhook 与 ws 的能力声明相同，差别只在入站传输；CapReact 仅在频道消息有效（ChannelReactions）。频道图片通过 image URL 发送，频道本地图片/文件返回 ErrNotSupported（#371）；MediaDownload 通过附件 URL + QQBot access token 下载（200MiB/60s 上限，错误脱敏 token/app secret）；富媒体上传支持 ≤5MB 直传与 ≤200MB 分片上传（图片/视频/语音/文件）。 |
| qq | ws | — | passive_window: QQ 被动回复窗口由平台文档定义：单聊 60 分钟/4 次、群聊 60 分钟/5 次（管理员 50 次）、频道与频道私信 5 分钟；Capabilities 报告最大窗口 60 分钟，mock 只能验证 ticket 存在与过期<br>ack_deadline: QQ 互动事件要求 3 秒内 PUT /interactions/{id} 回应；mock 只能验证请求路径/幂等与 AckDeadline 声明 | MediaDownload 与 webhook 相同（附件 URL + QQBot access token 下载，错误脱敏）；网关事件序号只在 spool durable append 后通过 Ack/CommitCursor 推进，Nack/失败触发重连并向平台发 op6 Resume 从最后已提交序号重放（#537）。 |
| satori | webhook | — | — | MediaDownload 与 ws 相同，通过 Satori proxy 路由下载。 |
| satori | ws | — | — | ws 与 webhook 的能力声明相同（都不随接入方式变化）；网关事件靠 CommitCursor 提交 SN；MediaDownload 通过 Satori proxy 路由（Bearer 鉴权、30MiB 上限、错误脱敏 token）。 |
| telegram | polling | mute, kick | — | webhook 模式的能力声明与 polling 相同；Mute/Kick 的 Encode 已实现但未声明 CapMute/CapKick；MediaDownload 通过 getFile 解析 file_id 后下载（50MiB 上限，错误脱敏 bot token）。 |
| telegram | webhook | mute, kick | — | webhook 模式的能力声明与 polling 相同，差别只在入站传输；Mute/Kick 仍为保守未声明；MediaDownload 与 polling 相同。 |
| terminal | stdin | — | — | 本地调试终端：只有文本发送，没有平台管理接口；不支持统一入站媒体下载（返回 ErrNotSupported）。 |
| wechat | webhook | — | passive_window: 被动回复窗口（1 小时/1 条）是平台文档定义，mock 只能验证 ticket 存在与组合编码拒绝，无法验证平台侧过期<br>ack_deadline: 企业微信要求 5 秒内响应；webhook 入站立即返回 HTTP 200，mock 无法验证平台侧计时，只能验证 AckInteraction 幂等 | webhook 模式只有被动回复：必须带入站回调的 response_url 才能发送，且不声明 MediaUpload/Stream；MediaDownload 仍支持入站 URL + aeskey 解密；每 ticket 被动回复至多一帧，媒体与文本/按钮组合在发送前返回 typed ErrNotSupported（#542）。 |
| wechat | ws | — | passive_window: 被动回复窗口（1 小时/1 条）是平台文档定义，mock 只能验证 ticket 存在与组合编码拒绝，无法验证平台侧过期<br>ack_deadline: 企业微信要求 5 秒内响应；长连接入站已回帧，mock 无法验证平台侧计时，只能验证 AckInteraction 幂等 | 只有长连接模式声明 MediaUpload/Stream；两者都要求入站回调的 req_id 作为回复授权；MediaDownload 两种模式都支持（入站 URL + aeskey 解密）；每 ticket 被动回复至多一帧，媒体与文本/按钮组合在发送前返回 typed ErrNotSupported（#542）；媒体上传缓存按 (platform, account, kind, filename, sha256) 隔离并校验 kind/name 元数据，旧的无元数据条目按未命中重新上传（#594）。 |

## 一致性断言

`go test ./transport/conformance/...` 对每一行执行以下检查：

1. **动作**：`Capabilities().Actions` 声明的动作必须能被 `Encode` 完成；声明的动作不得返回
   `transport.ErrNotSupported`；缺少 message_id/target/group/emoji 或空正文必须失败；
   不支持动作与未知动作必须返回 typed `transport.ErrNotSupported`；未声明却可编码的动作与快照一致。
2. **能力位 ↔ 路径**：`MediaUpload` 必须按平台把媒体 URL 编码到正确 JSON 字段/headers（群聊与频道
   都验证，`MediaUploader` 是可选预上传接口）；`MultiMedia` 必须保留全部媒体（URL、本地文件与
   文本/URL/本地混合场景），且能力位声明必须与本地多附件编码能力一致；
   `Buttons`/`Embeds`/`Ephemeral`/`Markdown`/`ARK`/`Forward`/`Stream` 必须按平台解码出的结构化字段
   校验（回调 ID、embed 字段、forward 节点、stream seq/final）；`GroupFiles`/`GroupFolders`/
   `GuildRoles`/`ProxyFetch`/`MetaAPI`/`InternalAPI`/`OCR`/`Materials` 必须实现对应接口；
   `MediaDownload` 必须实现 `transport.MediaDownloader`、通过 `MediaFixtures` 本地样本，未声明能力的
   适配器调用必须返回 typed `ErrNotSupported`；
   `Shardable` 与 `Shard()` 自洽且未连接不得报告 sharded；`ChannelReactions` 频道可编码、群聊返回 `ErrNotSupported`。
3. **入站样本**：每个模式至少解码一条真实 wire 样本，字段级校验 Schema/Validate、OccurredAt、NativeID、
   DedupKey、会话、发送者/角色、Mention 能力与每个消息段（文本/URL/Extra）。
4. **typed unsupported**：平台明确不支持的管理调用必须能用 `errors.Is(err, transport.ErrNotSupported)`
   识别；需要服务端返回 404/501 的路径由本地 mock server 提供。
5. **被动窗口与限制**：声明被动窗口的适配器无 ticket 返回 `ErrReplyWindowExpired`（或明确主动推送）；
   声明 `AckDeadline` 必须实现幂等 `InteractionAcker`；`MaxTextBytes`/`MaxMediaBytes` 边界可编码或显式拒绝。
6. **模式差异**：WeChat ws/webhook、Discord gateway/interactions、OneBot reverse/forward/http_post、
   Telegram polling/webhook 等全部模式分别验证，不能只测默认模式。

生成的矩阵行数：15（平台：discord, milky, onebot, qq, satori, telegram, terminal, wechat）。

_生成时间不写入文件，保证 CI 可以逐字节比对。_
