# v2 平台能力

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-28）
>
> 最终以 `transport.Capabilities()`、适配器实现与生成的 [44 — 适配器能力矩阵](../notes/44-capability-matrix.md) 为准；
> 一致性套件位于 `transport/conformance`，漂移校验命令为 `go run ./cmd/transport-matrix -check`。

v2 的平台能力分两层：

1. **平台无关能力**：`transport.CapabilityReporter` 返回的 `transport.Capabilities`，以及 `transport.MediaUploader`/`MediaResolver`/`MediaDownloader`、`transport.Source`/`Codec`/`Sink`。
2. **可选管理接口**：`GroupManager`、`AutoModerator`、`GroupInfoProvider`、`GroupBotStateProvider`、`GroupAnnouncementProvider`、`GroupBlacklistManager`、`GroupMuteStateProvider`、`GroupJoinRequestManager`、`JoinApprovalStrategyManager`、`BotMenuManager`、`CommandPanelManager`、`BotInfoProvider`、`GuildManager`、`ShareLinkGenerator`、`GuildMemberManager`、`ChannelPermissionManager`、`GuildAPIPermissionManager`、`GuildMuteManager`、`PinnedMessageManager`、`ChannelOnlineProvider`、`GuildMessageSettingProvider`、`ForumManager`、`ChannelAudioManager`、`ReactionUserProvider`、`UserInfoProvider`、`SessionNotifier`、`MessageHistoryProvider`、`TypingNotifier`、`ForwardResolver`、`MaterialManager`、`GroupFileManager`、`GroupFolderManager`/`GroupFileMover`、`RoleManager`、`ProxyFetcher`、`MetaProvider`、`InternalCaller`、`OCRService`、`CursorCommitter`、`MediaDownloader`（入站媒体下载/解密，定义见 `transport/media.go`）。

插件通过账号 Host 注入的 `pctx.Services["platform"]` 获取适配器，用 `transport.As[T]` 做能力探测；不支持时返回 `transport.ErrNotSupported`。

```go
p, _ := transport.As[transport.GroupManager](pctx.Services["platform"])
if err := p.KickMember(ctx, chatID, userID); errors.Is(err, transport.ErrNotSupported) {
    // 平台不支持
}
```

## Capabilities 字段

| 字段 | 含义 |
|---|---|
| `Actions` | 位图：`CapSend`、`CapEdit`、`CapDelete`、`CapReact`、`CapTyping`、`CapMute`、`CapKick` |
| `MaxTextBytes` | 单条文本上限，0 表示未知 |
| `MaxMediaBytes` | 单个媒体上限 |
| `MediaUpload` / `MultiMedia` | 是否支持上传媒体 / 一条消息多个附件（Discord `ActionSend` 单条最多 10 个本地附件，超限返回 typed `ErrNotSupported`；URL 与本地文件可混合） |
| `MediaDownload` | 是否实现 `transport.MediaDownloader`（入站媒体下载/解密）；未声明的适配器调用 `DownloadInboundMedia` 返回 typed `transport.ErrNotSupported` |
| `Buttons` / `Embeds` / `Ephemeral` | 按钮 / 富文本卡片 / 仅调用者可见 |
| `Markdown` / `ARK` / `Materials` / `ChannelReactions` | QQ 官方 Markdown、ARK、素材库、频道表情回应 |
| `Forward` / `Stream` / `QuoteEnrich` | 合并转发 / 原生流式消息 / 入站引用回查 |
| `GroupFiles` / `GroupFolders` / `GuildRoles` | 群文件 / 群文件目录 / 角色管理 |
| `ProxyFetch` / `MetaAPI` / `InternalAPI` / `OCR` | Satori 与 OneBot 的平台高级能力 |
| `Shardable` | 是否支持平台级 shard |
| `Passive` | 被动回复窗口（`MaxAge`/`MaxReplies`） |
| `AckDeadline` | 平台要求 ack 的截止时间（Discord 3s、企业微信 5s；对应 `transport.InteractionAcker`） |

## 平台摘要（人工摘要，以生成矩阵为准）

| 平台 | 模式 | 核心消息/能力 | 管理接口摘要 |
|---|---|---|---|
| OneBot | reverse / forward / http_post | 文本/图片/音频/视频/文件/@/@全体/引用/合并转发/群文件/OCR；撤回/禁言/踢人；入站媒体下载（事件 URL 直接下载，无 URL 时经 `get_file`/`get_image`/`get_record` 解析或 base64，50 MiB 上限，access token 脱敏；无 URL 且无活动 API 连接时返回 `ErrNotSupported`） | 群管理、群信息、用户资料、历史（裸 `event.Chat.ID` 按已解码会话类型路由，缓存 24h/4096 条，过期或淘汰后回落默认群聊，兼容 `private:`/`group:` 前缀）、主动推送、ForwardResolver、GroupFileManager、OCRService |
| Telegram | polling / webhook | 文本/图片/音频/视频/文件/引用/按钮；编辑/撤回/回应；入站媒体下载（`getFile` -> HTTP，50 MiB 上限，token 脱敏） | 用户资料、输入中、MediaResolver、MediaDownloader、CursorCommitter |
| Milky | WS + HTTP | 文本/图片/音频/视频/文件/@/@全体/引用/合并转发/群文件目录；撤回/回应；图片/语音/视频使用 `uri`（本地 `file_path` 在 Encode 阶段读取并以 `base64://` 发送，缺失/空/不可读/超限在发送前报错）；未支持的发送段（如 `forward` 直接出现在消息段中）在 Encode 阶段返回 typed `ErrNotSupported`，不静默丢弃文本/文件；入站媒体下载（`temp_url` 直接下载，`resource_id` 经 `get_resource_temp_url` 解析，100 MiB 上限，access token 脱敏） | 群管理、群信息、用户资料、历史（裸 `event.Chat.ID` 按已解码会话类型路由，缓存 24h/4096 条，过期或淘汰后回落默认群聊，兼容 `private:`/`group:` 前缀）、主动推送、ForwardResolver、GroupFileManager/GroupFolderManager/GroupFileMover |
| Satori | ws / webhook | 文本/图片/音频/视频/文件/@/@全体/引用/按钮；编辑/撤回/回应；角色/proxy/meta/internal；入站媒体经 proxy 下载（30 MiB 上限，Bearer 鉴权）；历史事件 ID 由消息 ID 派生且 OccurredAt 取平台消息时间 | 群管理、群信息、用户资料、历史、主动推送、RoleManager、ProxyFetcher、MediaDownloader、MetaProvider、InternalCaller、CursorCommitter |
| Discord | gateway / interactions | 文本/图片/音频/视频/文件/引用/@全体/多本地附件（单条最多 10 个，文本+URL+文件可混合）；编辑/撤回/回应；Buttons/Embeds/Ephemeral；消息 Decode 设置 `MentionAware` 并按机器人 ID 标记 mention `IsSelf`/`DirectedAtBot`（gateway READY 学习，interactions 可用 `BotUserID` 配置提供）；入站媒体下载（附件 CDN URL 直接下载，8 MiB/30s 上限，不向第三方发送 bot token，错误脱敏 token；仅给媒体 ID 无 URL 时返回 `ErrNotSupported`） | 群管理、AutoModerator、群信息、用户资料、历史、主动推送、输入中 |
| QQ 官方 | webhook / ws | 文本/Markdown/ARK/图片/视频/语音/文件/引用（`message_reference`，支持 `ignore_get_message_error`，入站 `ref_msg_idx` → `SegmentReply`）；Markdown 模板参数（`custom_template_id`/`params`，#867）；群/单聊主动消息与互动召回（`is_wakeup`）；图文卡片（`msg_type=8`）、`suggest_prompt`、`force_verify_image_resource`；流式消息支持 `suggest_prompt`（`input_state=20`）与 `is_wakeup`（#867）；撤回/频道表情回应（含表态用户列表查询）；按钮（含 `modal`/`permission` 等高级字段）；单聊输入中（`msg_type=6`/`TypingNotifier`）；媒体直传（≤5MB）与分片（≤200MB）与素材库；被动回复重试复用同一 `msg_seq`（#592）；WS 支持分片配置（`shard_id`/`shard_count`、`/gateway/bot`、`Shardable`/`Shard()`）、按官方 close code 分类重连/停止、服务端 op1 心跳回复（#853）；OpenAPI `50000000~59999999` err_code 有界指数退避+抖动重试、token 端点 `100001`/429 有界重试、`40011027` 刷新后最多重试一次（#868）；入站 ARK/nudge/message_type 与 message_scene ext 写入 `Event.Refs`（`qq:*` 键，完整 `msg_elements` 原始 JSON 写入 `qq:msg_elements`，DLQ 脱敏剥离）；入站互动事件 type 11–19 字段（快捷菜单 feature_id 路由、反馈/动作/授权数据写入段 Extra + `Refs["qq:interaction_type"]`/`qq:interaction_data`，仅 type 11/12 ACK，#855）；非消息/互动白名单事件原始字段保留在 `Refs["qq:event_data"]`（DLQ 脱敏剥离）；入站媒体下载（仅对可信官方/白名单 HTTPS 主机发送 `QQBot` access token，200 MiB/60s 上限，任意 `Segment.URL`/转发 URL 返回 `ErrMediaInvalid` 且不泄露凭据，错误脱敏 token/app secret；仅给媒体 ID 无 URL 时返回 `ErrNotSupported`；#902） | 群管理、群信息（群主/分类/标签）、机器人群内状态与权限、群公告、群黑名单、群禁言状态、入群申请列表/审批、入群自动审批策略与白名单、全局自定义菜单、指令面板（含关联对象与分页）、机器人自身信息、频道列表/详情、子频道列表/创建/详情/修改/删除、频道私信会话创建、分享链接生成、频道成员列表（分页去重/详情/移除/身份组成员）、频道身份组 CRUD 与成员身份组（RoleManager）、频道子频道用户/身份组权限查询与修改、频道 API 权限列表/申请、频道单人/批量/全员禁言、子频道精华消息列表/添加/移除、子频道在线人数与频道消息设置（bool/string 兼容）、论坛帖子列表/详情/创建/删除（`ForumManager`）、论坛/开放论坛/语音成员事件保留原始 `Refs`（`qq:event_data`）、频道音频控制与上麦/下麦（`ChannelAudioManager`，#871）、用户资料、MaterialManager；群成员/公告/黑名单/入群申请/自动审批策略/指令面板/表态用户列表/频道成员/频道列表分页对游标转义并限制页数/条数、检测循环（#595/#830/#841/#843/#851/#857/#859/#865）；频道本地图片/文件返回 `ErrNotSupported`（仅图片 URL 可用） |
| 企业微信 | ws / webhook | 文本/图片/语音/视频/文件/引用/模板卡片按钮；ws 支持媒体上传与流式（上传缓存按 kind/filename/内容哈希区分并校验元数据，旧无元数据条目重新上传），webhook 仅被动回复；两种模式都支持入站媒体下载 + `aeskey` 解密（20 MiB 上限）；一个被动 ticket 至多一帧，媒体与文本/按钮组合在发送前返回 typed `ErrNotSupported`（#542） | 主动推送、SessionNotifier、MediaDownloader；无群成员管理 |
| Terminal | stdin | 文本；不支持入站媒体下载 | 无 |

> 说明：按钮/Embeds 在不支持的平台会降级为文本；`Ephemeral` 只在 Discord interaction followup 等路径生效。
>
> QQ 官方戳一戳（`message_type=104` / `nudge`）：按普通消息事件解码，正文为平台戳一戳文案，`message_type` 与原始 `nudge` JSON 保留在 `Event.Refs["qq:message_type"]` / `Event.Refs["qq:nudge"]`（没有独立 Kind/typed 字段）；戳一戳没有 @ mention，`Caps.DirectedAtBot` 保持 `false`，识别请读取上述 Refs（群聊以 `nudge.to.is_you` 判断目标是当前机器人；单聊 `nudge` 不带 `bot`/`is_you`）。真实平台群戳一戳的 `author` 可能缺少 `member_role`/`avatar`/`bot`，因此 `Sender.GroupRole` 为 `unknown`、头像为空，调用方不要依赖这些字段。入站 webhook 签名时间戳防重放：Discord interactions、QQ 官方 webhook 与企业微信 POST 回调按 `replay_window`（默认前后各 5 分钟）拒绝缺失/畸形/过旧/未来时间戳（401/403，且在解析、spool append 与入队之前），企业微信 GET URL 校验豁免；OneBot `http_post` 出站使用注入 `HTTPClient` 或带 `api_timeout` 默认超时的客户端，停滞 API 会超时重试/进 DLQ 而不阻塞 outbox worker。Discord `ActionSend` 的文本/提及合并为 `content`，媒体 URL 按片段顺序以换行追加到 `content`，本地 `file_path` 媒体作为同一条 multipart 消息的全部附件按顺序发送；同一片段同时提供 `file_path` 与 URL 时本地文件优先；超过 10 个本地附件、空/非法 `file_path` 或任一文件打不开都在发出请求前失败（超限为 typed `ErrNotSupported`），不会静默丢弃第二个附件。Discord 入站附件下载不向第三方 CDN 发送 bot token；QQ 官方附件下载仅向可信官方/白名单主机携带应用 access token（任意 Segment.URL/转发 URL 不发送凭据，见 #902）；OneBot/Milky 的平台 API 解析使用各自适配器凭据且错误只保留分类/状态码。OneBot 反向 WS 默认拒绝跨源浏览器 Origin（`onebot.allowed_origins` 可配置白名单，无 Origin 的非浏览器客户端与同源放行）；所有入站 HTTP 服务器设置 Read/Idle 超时、1 MiB 请求头上限与有界请求体读取（#902）。企业微信 URL 回调模式不支持媒体上传/Stream（但支持入站媒体下载/解密）；企业微信一个被动回复 ticket 最多发送一帧，媒体与文本/按钮组合无法合入单条消息时在发送前返回 typed `ErrNotSupported`（#542），不会先发媒体再发第二帧；QQ 频道仅支持图片 URL，频道本地图片/文件返回 `ErrNotSupported`。入站媒体下载/解密的缓存集成、安全策略与限制见 [媒体缓存](../04-operations/MEDIA_CACHE.md)。逐模式能力位、声明缺口与未验证项见 [44 — 适配器能力矩阵](../notes/44-capability-matrix.md)（由 `cmd/transport-matrix` 从 `transport/conformance` 生成，CI 校验）。

## 能力探测与一致性

1. 不要假设平台支持某个动作；先查 `CapabilityReporter` 或类型断言。
2. 对 `ErrNotSupported` 做降级（文本/忽略），不要把它当成致命错误。
3. 媒体上传前检查 `MediaUpload`/`MaxMediaBytes`；需要主动拉取 URL 时检查 `MediaResolver`；需要适配器下载/解密入站媒体时检查 `MediaDownload` 并用 `transport.As[transport.MediaDownloader]` 断言，未声明能力的平台会返回 typed `ErrNotSupported`；结果应交给 `media.InboundDownloader` 落内容缓存。
4. 分片/多 source 场景检查 `Shardable` 与 `Source.Shard()`。
5. 交互按钮用 `engine.Context.OnInteraction`/`interaction.AwaitChoice`，不要解析原始文本；
   `AckDeadline > 0` 的平台由 runtime 在业务处理前调用 `transport.InteractionAcker`。
6. 新增/修改适配器时同步更新 `transport/conformance` 的登记与 fixture，并运行：
   ```bash
   go test -count=1 -race ./transport/conformance/...
   go run ./cmd/transport-matrix -check
   ```
   步骤见 `transport/conformance/README.md`。

## 相关

- [交互回调与按钮路由](../04-operations/INTERACTIONS.md)
- [44 — 适配器能力矩阵（生成）](../notes/44-capability-matrix.md)
- [transport/capabilities.go](https://github.com/KomeiDiSanXian/remilia/blob/master/transport/capabilities.go)
- [transport/management.go](https://github.com/KomeiDiSanXian/remilia/blob/master/transport/management.go)
- [v2 内置插件](../v2/builtin-plugins.md)
