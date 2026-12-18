# v1 → v2 平台实现对照（2026-12）

> **状态：当前**（v2 平台对照；适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
> **说明**：本表是手工对照，部分为两代都缺；生成的能力矩阵以 [44](44-capability-matrix.md) 为准。Telegram 投票/Ephemeral、Discord Modal/语音/Threads 不是 v1→v2 回归；详见 [40](40-v1-v2-parity-audit.md)。

本表按“适配器是否具备该能力”对比 `v1-archived` 与当前 v2。v2 的公共出站消息模型已包含
按钮、Embeds 与 Ephemeral 标志，平台按能力映射或降级。

| 平台 | v2 入站模式 | v2 出站 | 已补齐的 v1 能力 | 仍缺 |
|---|---|---|---|---|
| OneBot | reverse WS / forward WS / http_post | 文本、图片、音频、视频、文件、@、@全体、表情、引用、合并转发、撤回、禁言、踢人 | `at all`、`face`、record/video 出站、本地文件、forward 入站/发送/展开、引用附件回查、群/成员/用户管理、历史消息、群文件、OCR、Embeds 文本降级 | — |
| Telegram | polling / webhook | 文本、图片、音频、视频、文件、引用、编辑、撤回、回应、禁言/踢人、内联键盘 | webhook、voice/audio/video/animation/sticker 入站、audio/video 出站、reply_to、inline keyboard、callback answer、getFile 换链、用户资料/头像、输入中、Embeds 文本降级 | 投票、Ephemeral |
| Milky | WS 事件 + HTTP API | 文本、图片、音频、视频、文件、@、@全体、表情、引用、撤回、回应、合并转发 | record/video、mention_all/face、`upload_*_file`、群消息回应、群/成员/用户管理、历史消息、群文件目录/移动/重命名、合并转发发送/展开、Embeds 文本降级 | light_app/xml |
| Satori | WS / webhook | 文本、图片、音频、视频、文件、@、@全体、表情、引用、编辑、撤回、回应、按钮 | webhook、`<at type="all"/>`、emoji/face、link/sharp 降级、button/embed 元素、群/成员/用户查询、历史消息、主动推送、角色管理、proxy/meta/internal | 角色颜色/权限位（协议只表达 id/name） |
| Discord | gateway / interactions | 文本、图片、音频、视频、文件、@、@全体、引用、编辑、撤回、回应、禁言/踢人、Embeds、Buttons、Ephemeral followup | interactions（Ed25519 + deferred + followup）、音频/视频附件、@everyone、Embeds/Buttons/Ephemeral、服务器/成员/用户查询、历史消息、主动推送、输入中 | Modal 响应、语音/Threads |
| QQ 官方 | webhook / WebSocket gateway | 文本、图片、文件、引用、撤回、分片媒体、WS 重连、内联键盘、Markdown、ARK | 分片上传（≤100MB）、按钮键盘、群/成员/用户管理、群主/管理员角色解析、Embeds 文本降级、Markdown/ARK、素材库 API、频道表情回应 | 已加入群列表 |
| 企业微信 | 长连接 / webhook | 文本、图片、语音、视频、文件、引用、主动推送、模板卡片、流式回复（长连接） | 长连接、分片素材、主动推送、视频/引用/aeskey、模板卡片事件与发送、`DownloadMedia` 解密、流式回复（长连接；webhook 降级为 Final） | 群/成员管理（平台无接口） |
| Terminal | stdin | 文本 | — | — |

## 管理接口

v2 在 `transport/management.go` 提供可选接口，适配器按能力实现：

- `GroupManager`：踢人、禁言、设置管理员
- `AutoModerator`：删除他人消息、全员禁言
- `GroupInfoProvider`：群信息、成员列表/详情、已加入群
- `UserInfoProvider`：用户资料、头像
- `SessionNotifier`：主动私聊/群推送
- `MessageHistoryProvider`：单条消息、历史消息
- `ForwardResolver`：展开合并转发（OneBot `get_forward_msg`、Milky `get_forwarded_messages`）
- `GroupFileManager`：群文件列表/上传/下载链接/删除
- `GroupFolderManager`：群文件夹列表/创建/重命名/删除（`GroupFileManager` 的增量）
- `GroupFileMover`：群文件移动/重命名（`GroupFileManager` 的增量）
- `RoleManager`：服务器角色列表/创建/更新/删除、成员角色授予/移除
- `ProxyFetcher`：经平台代理路由下载资源
- `MetaProvider`：SDK/平台元信息
- `InternalCaller`：平台原生 API 透传（逃生通道，返回 `any`，不进入 effect 模型）
- `OCRService`：图片文字识别
- `TypingNotifier`：正在输入

账号 Host 会通过 `Context.Services["platform"]` 注入当前账号的平台适配器；插件可用
`transport.As[transport.GroupManager](pctx.Services["platform"])` 获取能力，不支持时返回
`transport.ErrNotSupported`。

## 说明

- “已补齐”只表示 v2 有对应代码路径与测试；不支持的平台会对 Buttons/Embeds 做忽略或文本降级。
- 剩余“大项”主要是平台专属 UI 与管理 API：Discord Modal/语音/Threads；
  企业微信流式回复；Telegram 投票；Milky light_app/xml。
- 管理接口已覆盖群成员管理、群信息、用户资料、历史消息、群文件目录与主动推送；更细的平台专属 API
  （精华消息、公告、权限策略等）仍按账号需求增量实现。

## 2026-12 增补：OneBot 合并转发 / 引用附件 / 群文件 / OCR（#182）

- **出站合并转发**：`effect.Message.Forward []effect.ForwardNode` 是平台无关模型；
  OneBot 编码为 `send_group_forward_msg` / `send_private_forward_msg` 的 `messages`
  node 段。节点有 `Segments` 时按段发送，否则用 `Name` 作为单条文本兜底。
  不支持的平台仍只消费 `Message.Segments`（文本降级由调用方或适配器决定）。
- **展开**：`transport.ForwardResolver.ResolveForward(ctx, forwardID)`；OneBot 调
  `get_forward_msg`，兼容 `{"type":"node","data":{...}}` 与 go-cqhttp 扁平节点，
  `content` 支持消息段数组与 CQ 码字符串。
- **引用附件回查**：适配器配置 `onebot.enrich_quote: true`（默认 `false`）时，
  `Decode` 用 `get_msg` 回查被引用消息，把结果写入首个 reply 段的
  `Extra["quoted"]`（规范 JSON 的消息段数组），并附 `Extra["quoted_sender"]`
  （`event.User`）与 `Extra["quoted_time"]`（RFC3339 UTC）。回查超时 1s，
  失败静默丢弃附件，不影响事件投递。
- **群文件/OCR**：`transport.GroupFileManager`（`get_group_root_files` /
  `get_group_files_by_folder`、`upload_group_file`、`get_group_file_url`、
  `delete_group_file`）与 `transport.OCRService`（`ocr_image`）。上传支持
  `Path`（本地路径）、`URL`、`Data`（`base64://`）三种来源。
- **能力声明**：`transport.Capabilities` 新增 `Forward`、`QuoteEnrich`、
  `GroupFiles`、`OCR`；OneBot 声明 `Forward`/`GroupFiles`/`OCR` 为 true，
  `QuoteEnrich` 跟随 `onebot.enrich_quote` 配置。
- **错误语义**：未连接、未配置 API、HTTP 404/501，或实现方返回
  `retcode=1404/404`（及 unsupported/not found 文案）时，可选 API 返回
  `transport.ErrNotSupported`；调用方用 `errors.Is` 做能力降级。

## 2026-12 增补：Milky 群文件/合并转发与 Satori 角色/proxy/meta/internal（#185）

- **Milky 群文件**：实现 `transport.GroupFileManager`（`get_group_files`、
  `upload_group_file`、`get_group_file_download_url`、`delete_group_file`），
  并按 v1 补齐文件夹与文件移动/重命名：新增可选接口
  `transport.GroupFolderManager`（`create_group_folder` / `rename_group_folder` /
  `delete_group_folder`）与 `transport.GroupFileMover`（`move_group_file` /
  `rename_group_file`）。`GroupFileUpload.FolderID` 映射到
  `parent_folder_id`（OneBot 映射到 `upload_group_file.folder`）。
  `get_group_files` 一次返回 files/folders，`ListGroupFiles` 与
  `ListGroupFolders` 各自调用一次，不缓存。
- **Milky 合并转发**：`effect.Message.Forward` 编码为 `send_group_message` /
  `send_private_message` 的 `forward` 消息段（`data.messages` 内每条节点带
  `user_id`/`sender_name`/`segments`），没有独立 action；节点没有 `Segments`
  时用 `Name` 作文本兜底。`transport.ForwardResolver` 用
  `get_forwarded_messages`，Milky 只回 `sender_name`，因此
  `ForwardNode.UserID` 为空。
- **Satori 角色管理**：`transport.RoleManager` 映射 `guild.role.list`、
  `guild.role.create`、`guild.role.update`、`guild.role.delete` 与
  `guild.member.role.set`、`guild.member.role.unset`。Satori 角色对象只有
  `id`/`name`，`GuildRole` 的 Color/Position/Permissions/Hoist/Mentionable
  无法表达：创建/列表时忽略，更新时若 patch 没有 `Name` 返回
  `transport.ErrNotSupported`（不发空更新）。列表是单页（Satori 用 `next`）。
- **Satori proxy/meta/internal**：`transport.ProxyFetcher` 走
  `GET /{version}/proxy/{url}`（url 原样拼接，支持 `internal:` 链接，带
  `Authorization`，响应体上限 32 MiB）；`transport.MetaProvider` 走
  `POST /{version}/meta`；`transport.InternalCaller` 走
  `POST /{version}/internal/{path}`，`method` 是原生路径、`params` 是原生 JSON
  体，可带 `Satori-Platform`/`Satori-User-ID`（`satori.Config.Platform` /
  `satori.Config.UserID`，分发配置对应 `satori.platform` / `satori.user_id`；
  留空则不发送）。返回值是解码后的 JSON，非 JSON 响应退化为 `string`。该接口
  刻意返回 `any`，不进入 effect 模型；平台无关签名只覆盖 POST + JSON body，
  v1 的任意原生 HTTP 方法尚未提供入口。
- **能力声明**：`transport.Capabilities` 新增 `GroupFolders`、`GuildRoles`、
  `ProxyFetch`、`MetaAPI`、`InternalAPI`；Milky 声明
  `Forward`/`GroupFiles`/`GroupFolders`，Satori 声明
  `GuildRoles`/`ProxyFetch`/`MetaAPI`/`InternalAPI`。
- **错误语义**：两个适配器的 HTTP 失败都改成带状态码的错误类型
  （Milky `apiError`、Satori `callError`），Unwrap 在 404/501 或
  “unsupported/not implemented/不支持”文案时返回 `transport.ErrNotSupported`；
  普通业务错误保持原样。

## 2026-12 增补：QQ Markdown/ARK、素材库与频道表情（#183）

- **出站模型**：`effect.Message` 新增 `Markdown string`、`ARK *effect.ARKCard`
  与 `ReactionRemove bool`。Markdown 是平台无关正文，支持时按富文本渲染；
  不支持的平台按 `Segments` 或 `effect.PlainTextFromMarkdown` 降级。
  `ARK` 是刻意保留的 QQ 专属 typed extra（ARK 没有其他平台等价物），其他
  平台必须忽略它并按 Markdown/`Segments`/`Embeds` 降级，不得把 QQ 字段
  扩散到 `event`/`effect` 的其他类型。
- **QQ Markdown**：群/单聊使用 `msg_type=2` + `markdown.content`，频道消息
  没有 `msg_type`，使用顶层 `markdown` 字段；按钮随 Markdown 走 `keyboard`。
  Markdown 超过 4000 字节或为空时降级为纯文本（`msg_type=0` + `content`），
  并截断到平台上限。
- **QQ ARK**：`ARKCard{TemplateID, Fields}` 编码为 `ark.template_id` 与
  `kv`/`obj_kv` 数组（保留模板字段顺序）；群/单聊使用 `msg_type=3`，频道
  使用顶层 `ark` 字段。ARK 与富媒体互斥，存在图片/文件媒体时正文降级为
  纯文本并走 `msg_type=7`。无效 ARK（无模板 ID 且无字段）自动忽略。
- **素材库**：新增可选接口 `transport.MaterialManager`
  （`UploadMaterial`/`ListMaterials`/`GetMaterial`/`DeleteMaterial`）与
  `transport.Capabilities.Materials`。QQ 映射官方 Markdown 图片素材
  `POST /v2/media-images/prepare` → PUT 预签名 URL → `POST
  /v2/media-images/complete`，列表 `GET /v2/media-images`（跟随
  `next_cursor`），删除 `DELETE /v2/media-images/{image_id}/delete`。平台没有
  单项查询接口，`GetMaterial` 在列表结果中按 ID 查找。图片仅接受
  png/jpeg/gif/webp，单图 ≤10MB；文件名扩展名会按内容嗅探结果校正。
  缺少 `app_id`/`app_secret` 或接口 404/501 时返回
  `transport.ErrNotSupported`。
- **频道表情**：`effect.ActionReact` 在 QQ 频道消息上映射
  `PUT/DELETE /channels/{channel_id}/messages/{message_id}/reactions/{type}/{id}`；
  `SegmentFace.FaceID` 是系统表情（type=1），文本段是 Unicode emoji
  （type=2）。`Message.ReactionRemove=true` 使用 DELETE。群聊/单聊没有
  表情表态接口，返回 `transport.ErrNotSupported`。
- **能力声明**：`transport.Capabilities` 新增 `Markdown`、`ARK`、
  `Materials`、`ChannelReactions`；QQ 两种模式都声明为 true，并在
  `Actions` 中声明 `CapReact`（仅频道，`ChannelReactions` 标明限制）。
- **文本兜底**：`Runtime.Emit` 在入队前对没有文本段的 Markdown 消息调用
  `Message.WithTextFallback`，追加 `PlainTextFromMarkdown` 的纯文本投影；
  认识 Markdown 的适配器优先使用 Markdown，不会重复正文，不认识的适配器
  按 Segment 文本发送。`PlainTextFromMarkdown` 处理标题、引用、链接、图片、
  强调与行内代码。
- **测试**：`TestEncodeMarkdownModes`、`TestEncodeARKModes`、
  `TestEncodeMarkdownOversizeFallsBackToText`、`TestEncodeARKFallsBackWhenInvalid`、
  `TestEncodeReactionGuild`、`TestSendChannelReaction`、
  `TestQQCapabilitiesRichFields`、`TestMaterialUploadListGetDelete`、
  `TestMaterialRejectsUnsupportedAndOversize`、`TestMaterialTypedNotSupported`、
  `TestRuntimeEmitAddsMarkdownTextFallback`、`TestTerminalMarkdownFallsBackToText`。

## 2026-12 增补：企业微信流式回复（#184）

> 完整语义（顺序、去重、终结、失败与降级）见 [43](43-outbound-streaming.md)。

- **出站模型**：`effect.Message.Stream *effect.StreamSpec{ID, Seq, Final}` 是
  平台无关的流式分片标识，正文仍在 `Segments`/`Markdown`，且是**累计快照**
  （Seq=2 的分片包含 Seq=0、1 的全部正文）。累计快照让丢中间帧、乱序和降级
  都能以最终快照为准；企业微信 `stream.content` 本身就是全量内容。
- **API**：`engine.Context.Stream(id, seq, final, text)` /
  `StreamTo(chat, ...)` 产出 `ActionSend` + `Stream` 效果。同一
  `(stream, seq)` 的 `DedupKey` 由 `effect.MakeStreamDedupKey` 生成，不含
  ordinal，因此重复产出会被 outbox 去重；修正内容请使用新的 seq。
- **顺序**：同一会话的流式效果与普通效果共享 shard FIFO，outbox 按入队顺序
  发送；企业微信适配器另外按 `(chat, stream.id)` 缓冲超前分片，缺口补齐后
  按 seq 发送。Final 不会无限等待缺口：超时或收到 Final 时按序冲刷已缓存
  分片，最终展示仍是最新快照。
- **去重**：outbox 用 `(stream, seq)` 的 DedupKey 去重；适配器忽略
  `seq <= 已发送序号` 的重复分片，并在 Final 之后的 `streamDoneTTL` 内忽略
  同一 stream 的所有迟到分片，避免重试把已结束的流再次 finish。
- **终结**：Final 映射企业微信 `stream.finish=true`；平台在首次推送后 10 分钟
  内必须 finish，否则消息过期。handler 必须始终产出 Final，否则不支持流式
  的平台不会发送任何内容（避免逐片刷屏），支持流式的平台会留下未结束气泡。
- **失败**：每帧都等待平台回执，失败由 outbox 重试；同一 `stream.id` 的全量
  刷新是幂等的，重试不会产生重复气泡。中间分片永久失败进 DLQ 不影响后续
  分片和 Final（有 `TestOutboxStreamFinalAfterMiddleFailure` 覆盖）。进程重启
  后适配器的 seq 去重状态丢失，重放可能刷新或重复 finish，属于 at-least-once
  语义的已知边界。
- **降级**：`transport.Capabilities.Stream` 由适配器声明；未声明时
  `transport.StreamFallback` 丢弃非 Final 分片，并把 Final 清除 `Stream` 标记
  后作为普通消息发送完整快照。企业微信只有在长连接模式声明 `Stream`；
  webhook 模式没有主动刷新通道，自动走 Final-only 且非 Final 分片按成功丢弃。
  其他平台后续只需实现 `Message.Stream` 的 Encode 并声明能力即可 opt-in。
- **企业微信编码**：`aibot_respond_msg` + `msgtype=stream`，`stream.id` 由
  账号/会话/req_id/逻辑 ID 哈希得到，同一事件重试复用；快照超过 20480 字节时
  保留最新尾部并按 UTF-8 边界截断。流式与媒体、按钮互斥，主动推送不支持流式。
- **测试**：`TestMessageStreamJSON`、`TestValidateStreamSpec`、
  `TestMakeStreamDedupKey`、`TestStreamFallback`、`TestCapabilitiesOf`、
  `TestContextStreamEmitsSnapshots`、`TestContextStreamValidation`、
  `TestWechatStreamCapability`、`TestEncodeStreamFrames`、
  `TestWebhookStreamFinalOnly`、`TestWechatStreamOutOfOrderAndDedup`、
  `TestWechatStreamFinalFlushesGap`、`TestClampStreamContent`、
  `TestOutboxStreamOrderingAndDedup`、`TestOutboxStreamFinalAfterMiddleFailure`。
