# 46 — QQ 官方 Bot API 重新整理与 v2 覆盖对照（2026-12）

> 参考官方文档：<https://bot.q.qq.com/wiki/develop/api-v2/>（2026-12-28 全量复核 api-v2 共 198 个页面）。
> 本文把分散的历史页面/autogen 页面按实现主题重新组织，并记录 v2 适配器 `transport/qq` 的实现位置、回归测试以及不实现项与平台边界。
> 能力位/接口/模式差异的机器可读来源仍是 [44 — 适配器能力矩阵](44-capability-matrix.md)（`cmd/transport-matrix` 生成，CI 校验），本文不替代它。

## 1. 接入与鉴权

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| 启动接入（getting-started） | AppID / AppSecret；Token 鉴权已废弃，使用 Access Token | `transport/qq.Config.AppID/AppSecret`；`New` 派生 Ed25519 密钥 | 已实现 |
| 获取访问凭证（access-token） | `POST https://api.bot.qq.com/app/getAppAccessToken`；HTTP 200 业务错误在响应体 `code`；有效期 7200s，过期前 60s 刷新；并发不应重复获取；`100001`/HTTP 429 可退避重试 | `defaultTokenURL`、`accessToken`、`fetchAccessToken`、`tokenFetch` singleflight；token 端点 100001/429 有界重试（#868） | 已修复 #823（PR #831）；重试策略测试 `api_retry_test.go::TestQQTokenRetry868`；`token_errors_test.go::TestQQToken*823` |
| API 调用指南（api-call-guide） | Base URL `https://api.bot.qq.com`；`Authorization: QQBot <token>`；错误以响应体 `err_code` 为准；`40011027` 刷新 token 后重试（最多一次）；`50000000~59999999` 指数退避+抖动+次数上限；其它错误不重试 | `doAPI`、`apiRequest`、`parseQQAPIError`、`qqAPIError`；`maxQQRetries=2` 共享 3 次尝试预算、250ms 指数退避+50% 抖动（#868） | 已修复 #823/#868；重试测试 `api_retry_test.go::TestQQAPIRetryServerErrors868`、`TestQQAPIError*823` |
| 唯一身份机制 | 不同 AppID 下 user/group/member openid 不同 | Decode 保留平台字段，不自行跨 AppID 合并 | 已实现（平台语义） |
| 全链路追踪 | 响应头 `X-Tps-trace-ID` / body `trace_id` | `qqAPIError.TraceID` 解析保留 | 已实现（#823） |

## 2. 事件订阅与通知

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| Webhook 签名校验 | Ed25519；`X-Signature-Ed25519` / `X-Signature-Timestamp`；`timestamp+body` 验签 | `verifySignature`、`webhooktime.Check`（`ReplayWindow` 默认前后 5 分钟） | 已实现（#682 回归测试 `replay_window_test.go`） |
| Webhook 回调地址验证（op=13） | `plain_token`/`event_ts` 返回 `plain_token` + Ed25519 签名 | `handleWebhook` op=13 分支 | 已实现（`TestWebhookValidationAndDispatch`） |
| Webhook Dispatch（op=0）/心跳（op=1） | op=0 事件；回 op=12 ACK；op=1 回 op=11 | `handleWebhook`；先 spool durable append 再 ACK，失败 503 | 已实现（#349/#537） |
| WebSocket Gateway | `GET /gateway`（分片用 `GET /gateway/bot`）获取 wss；op10 Hello；op2 Identify（含 `shard:[id,count]`）；op1 客户端/服务端心跳；op6 Resume；op7/op9 处理 | `ws.go`：`connectWS`、`authFrameWithShard`、`gatewayURL`、`wsSession`、durable 序号提交；`Config.ShardID/ShardCount` + `Shard()`/`Shardable`（ws） | 已实现（#219/#537；#853 分片与服务端 op1 心跳；测试 `ws_*_test.go`、`ws_sharding_test.go`） |
| WebSocket 错误码 | 4006/4007 重新 Identify；4008/4009 可继续 Resume；4900–4913 重新 Identify；4001/4002/4010–4014、4914/4915 不可重试 | `ws.go` close code 分类：保留/重置 session、永久错误停止后台重连并记录 gateway 错误 | 已实现 #853（`TestQQWSCloseCodeHandling853`） |
| Intents | GUILDS 1<<0、GUILD_MEMBERS 1<<1、GUILD_MESSAGES 1<<9、GUILD_MESSAGE_REACTIONS 1<<10、DIRECT_MESSAGE 1<<12、GROUP_MEMBER_EVENT 1<<24（事件页）、GROUP_AND_C2C_EVENT 1<<25、INTERACTION 1<<26、MESSAGE_AUDIT 1<<27、FORUMS_EVENT 1<<28、AUDIO_ACTION 1<<29、PUBLIC_GUILD_MESSAGES 1<<30 | `Config.Intents`；默认值包含 INTERACTION 1<<26（回调按钮依赖，默认掩码 1191182339）并排除其余特权位、移除废弃 1<<18/1<<19；显式配置原样使用，缺少权限的账号可去掉 1<<26，4014 错误附带可操作提示 | 已修复 #877（默认包含 1<<26、4014 指引）；#219/#853 精简默认值；测试 `ws_intents_877_test.go::TestQQWSDefaultIntentsInteraction877`、`ws_sharding_test.go::TestQQWSIntents853` |
| 通用载荷/opcode | `id/op/d/s/t`；opcode 0/1/2/6/7/9/10/11/12/13 | `envelope` / `wsPayload` / `wsAuthFrame` | 已实现 |
| 事件类型：C2C/群聊/好友/权限 | C2C_MESSAGE_CREATE、GROUP_AT/GROUP_MESSAGE_CREATE、FRIEND_ADD/DEL、C2C_MSG_RECEIVE/REJECT、GROUP_ADD/DEL_ROBOT、GROUP_MEMBER_ADD/REMOVE、GROUP_JOIN_REQUEST、GROUP_BOT_*、GROUP_MEMBER_ROLE_CHANGE、INTERACTION_CREATE、SUBSCRIBE_MESSAGE_STATUS | `Decode` 事件分类与 chat/sender/role/union/avatar 映射；`classify` 会话 ID | 已修复/补齐 #827（PR #834）；测试 `TestQQNewEventClassification827` |
| 事件类型：频道/频道私信/表态/审核 | AT_MESSAGE_CREATE、MESSAGE_CREATE、DIRECT_MESSAGE_CREATE、MESSAGE_DELETE、MESSAGE_REACTION_ADD/REMOVE、GUILD_*、CHANNEL_*、MESSAGE_AUDIT_* | `Decode` 对应 Kind（Reaction/MessageDelete/ChannelChange/GuildChange/MessageAudit 等）；官方 reaction 嵌套 shape | 已修复 #827；测试 `TestQQDecodeOfficialReactionShape827` |
| 事件特有字段补充 | 群角色变更 previous_member_role/admin_permissions、入群申请 verify_info/auto_approved、好友 scene/scene_param/short_code、机器人权限/主动消息/接收范围变更、订阅状态 result、频道/子频道元数据、消息审核字段 | 非消息/非互动白名单事件将原始内层 d JSON 写入 `Refs["qq:event_data"]`（DLQ 脱敏剥离）；通用 Kind/Chat/Sender/NativeID 保持 | 已实现 #861；测试 `TestQQEventDataRefs*861` |

## 3. 消息收发

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| 被动消息窗口 | 单聊 60 分钟/4 次；群聊 60 分钟/5 次（管理员 50 次）；频道/频道私信 5 分钟 | `passiveTTLForEvent`、`groupC2CPassiveTTL`、ticket TTL 与 seq 缓存对齐 | 已修复 #824（PR #832）；测试 `passive_window_test.go::TestQQPassiveWindow*824` |
| 消息去重 / msg_seq | 相同 msg_id+msg_seq 去重；重试复用同一序号；重复被动回复返回 err_code=40054005 | `seqForEffectLocked`、`passiveSeqIdentity`、`rollbackSeqAssignmentLocked`；`qqDuplicatePassiveReply` 把带 msg_id+msg_seq 的 40054005 归一化为幂等成功（覆盖发送/媒体/流式/typing），其它业务码与主动消息保持错误 | 已修复 #878；#592 回归测试、#824 对齐窗口；测试 `passive_dedup_test.go::TestQQDuplicatePassiveReplyIdempotent878`、`TestQQPassiveDedupOutboxNoDeadLetter878` |
| 发送单聊/群聊消息 | `/v2/users/{openid}/messages`、`/v2/groups/{openid}/messages`；msg_type 0/2/3/7/8；主动消息（无 msg_id/event_id）与被动 msg_id/event_id/msg_seq；`message_reference` 引用回复（含 `ignore_get_message_error`）；单聊 `msg_type=6` 输入中；`card` 图文卡片、`suggest_prompt`、`is_wakeup`、`force_verify_image_resource` | `Encode` 单聊/群聊分支；`marshalPassiveReply`；主动/被动由 `ReplyTo` 区分；`qqTuwenCard`、`qqSuggestPrompts`、`qqMessageReference`；`typing.go::SendTyping`（`TypingNotifier` + `CapTyping`） | 已实现；#825 修复 event_id ticket；#845 补齐引用回复与输入中；#847 补齐主动消息与发送选项；#867 补齐引用忽略详情错误标记 |
| 发送频道消息 | `POST /channels/{channel_id}/messages`；被动 `msg_id`/`event_id` | `Encode` 频道分支 + `marshalChannelPassiveReply` | 已修复 #825（PR #833，频道回复此前未带被动标记） |
| 频道私信 | `POST /dms/{guild_id}/messages`、`DELETE /dms/{guild_id}/messages/{message_id}` | `qqChannelMessagePath`、`Encode`/`ActionDelete` dm 分支 | 已修复 #825（此前误用 `/channels`） |
| 撤回消息 | 单聊/群聊/频道/频道私信撤回；超过 2 分钟不可撤回 | `ActionDelete` 四条路径 | 已实现（平台时限由 API 返回） |
| 频道表情表态 | `PUT/DELETE /channels/{channel_id}/messages/{message_id}/reactions/{type}/{id}`；用户列表 `GET .../reactions/{type}/{id}?cookie=&limit=` | `ActionReact`、`qqReaction`；事件解码 #827；`ReactionUserProvider.ListReactionUsers` 自动分页/游标转义/循环与上限保护 | 已实现（#183/#369/#827）；#857 补齐表态用户列表 |
| 富媒体消息 / 分片上传 | 整文件 ≤5MB；分片 `upload_prepare`（block_size 字符串）→ PUT → `upload_part_finish`（block_size/md5）→ `/files` 合并（file_name）；硬限制 200MB；图片/视频/语音/文件 file_type 1/2/3/4；`srv_send_msg=false` 仅取 file_info | `sendMedia`、`uploadChunked`、`uploadChunked` 解析、`mediaOf`、`mediaContentType`、`maxMediaBytes=200MiB` | 已修复 #826（PR #835）；测试 `rich_media_test.go::*826` |
| 素材库（Markdown 图片） | `/v2/media-images` prepare/complete/list/delete；10MB、png/jpeg/gif/webp；最长 90 天滑动过期；list 的 `total` 返回 JSON 字符串 | `material.go`：`UploadMaterial/ListMaterials/GetMaterial/DeleteMaterial`；列表忽略未使用的 `total` 字段，兼容字符串/数字/缺省 | 已实现（#183；#875 修复字符串 total；测试 `material_total_test.go::TestQQMaterialListTotalString875`） |
| Markdown / ARK / Embed | 单聊/群聊自定义 Markdown 已开放；ARK 模板 23/24/37；频道 embed/markdown/ark；Markdown 模板 `custom_template_id` + `params`（当前 autogen 文档标注【已废弃】但仍兼容存量账号） | `qqMarkdown`、`qqMarkdownTemplate`、`qqARK`、按钮/Embeds 降级；超长降级纯文本 | 已实现（#183）；#867 补齐 `effect.MarkdownTemplate` 模板参数映射与校验（`template_id` 整数旧字段未建模） |
| 消息按钮 / 文本交互 | keyboard `<qqbot-at-user id="" />`、`<qqbot-at-everyone />`；旧 `<@id>`/`@everyone` 即将弃用；按钮 action type 0/1/2；`visited_label`/style 0,1,3、`group_id`、`enter`/`reply`/`anchor`、`modal`、`permission{type,specify_user_ids,specify_role_ids}`；**按钮仅 Markdown 消息渲染** | `qqKeyboard`/`qqButtonModal` 映射与校验；`effect.Button` 高级字段；`textOf` 生成新 mention 格式；`Decode` 解析 mentions 数组/@all；带按钮纯文本自动升级 `msg_type=2` Markdown，卡片/媒体/ARK/流式+按钮返回 `ErrNotSupported` | 已修复 mention 新格式 #827；#847 补齐按钮高级字段；#876 约束按钮仅 Markdown（测试 `buttons_test.go::TestQQButtonsRequireMarkdown876`、conformance buttons） |
| 流式发送单聊消息 | `POST /v2/users/{openid}/stream_messages`：首片返回 `id` 为 `stream_msg_id`；index 递增；input_mode replace/append；input_state 1/10/20（20 携带 `suggest_prompt`）；`is_wakeup` 不校验 msg_id/event_id；content_type text/markdown；msg_id/event_id/msg_seq | `stream.go`：`encodeStream`、`sendStream`、stream binding 缓存、wakeup 逻辑流绑定；`Capabilities.Stream=true` | 已实现 #829（PR #838）；#867 补齐 `suggest_prompt`/`is_wakeup`（测试 `message_gaps_test.go::TestQQStreamOptions867`），`stream_test.go::TestQQStream*829` |
| 入站附件/引用/卡片/戳一戳/合并转发 | attachments（image/voice/video/file，视频可能以 `content_type=file`+`.mp4` 下发）；message_scene ext（msg_idx/ref_msg_idx/auth_token）；ark_data；nudge；递归 msg_elements（含嵌套 ark_data/attachments）；内联 `<faceType=...>`；`message_type=102` 扁平聊天记录；103 引用 102 | 附件类型映射（file+视频扩展名推断 `SegmentVideo`/视频 MIME #881）、当前 msg_elements 选择、Caps.Mentions；#849 `ark_data`/`nudge`/`message_type` 与 scene ext 写入 `Event.Refs`；#845 `ref_msg_idx` 生成 `SegmentReply`；#867 完整 `msg_elements` 原始 JSON 写入 `Refs["qq:msg_elements"]`；#879 内联 face 解析为 `SegmentFace`；#882 合并转发解析为 `SegmentForward`（`Extra["forward_nodes"]`/`title`/`summary`）与 reply.Extra `quote_forward` | 已修复 #879/#881/#882；测试 `inline_face_test.go::TestQQInlineFaceDecode879`、`inbound_video_test.go::TestQQInboundVideoFileLiveShapes881`、`forward_test.go::TestQQForward*882` |
| 入站 @ 与 Caps | `mentions` 数组含 member_openid/is_you/scope=all/member_role；`content` 中 `<@id>`/`<@all>` | `Decode` mentions/Caps 构建、SegmentMentionAll、去 token 正文 | 已修复 #827；测试 `TestQQGroupMentionsAndAll827` |

> **戳一戳（`message_type=104` / `nudge`）注意**：2026-12-25 官方新增字段（`C2C_MESSAGE_CREATE`、`GROUP_AT_MESSAGE_CREATE`、`GROUP_MESSAGE_CREATE` 的 `nudge.from/to/action` 与 `content` 戳一戳文案）在 v2 中按普通消息事件解码（`KindPrivateMessage`/`KindGroupMessage`），**不会**生成独立的 Kind 或 typed Nudge 段/字段；`message_type=104` 与完整 `nudge` 原始 JSON 分别保留在 `Refs["qq:message_type"]`、`Refs["qq:nudge"]`（DLQ 脱敏整体剥离 Refs），正文 Segment 是平台戳一戳文案。
>
> - 识别/优先处理戳一戳请读取 `Refs["qq:message_type"]==104` 或解析 `Refs["qq:nudge"]`；**不要依赖 `Caps.DirectedAtBot`**——戳一戳没有 @ mention，该字段保持 `false`，`Caps.Mentions` 也为空。群戳一戳用 `nudge.to.is_you==true` 判断目标是当前机器人；单聊 `nudge` 按官方文档不带 `bot`/`is_you`。
> - 真实平台群戳一戳的 `author` 可能缺少 `member_role`/`avatar`/`bot`（2026-12-31 真机报文实测），因此 `Sender.GroupRole` 会保持 `unknown`、`Sender.AvatarURL` 为空；适配器不会臆造这些字段，调用方不要用戳一戳事件的 `GroupRole`/头像做权限或展示判断。
> - 真机 ws 验证（2026-12-31）：C2C 与群全量均收到 `message_type=104`/`nudge`，`from`/`to`/`action` 完整；戳一戳事件的 `msg_id`（`d.id`）可用于被动回复（C2C/群聊均成功）。

## 4. 互动事件（INTERACTION_CREATE）

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| 互动事件响应 | 仅 type=11（消息按钮）/12（快捷菜单）需在 3 秒内 `PUT /interactions/{interaction_id}` body `{"code":0}`；同 id 只能回应一次；id 取内层 d.id | `interaction.go::AckInteraction`（`transport.InteractionAcker`）、`Capabilities.AckDeadline=3s`、幂等/并发合并缓存；#855 按 `Refs["qq:interaction_type"]` 门控，已知 type 13–19 no-op | 已实现 #828；#855 补齐类型门控；测试 `interaction_ack_test.go`、`interaction_fields_test.go` |
| 互动事件字段 | type 11 按钮、12 快捷菜单 `feature_id`、13 反馈 `feedback_opt`/`checked`/`message_scene.ext`、14 清空、15 故事集 `action`、16 切换模型 `action`、18/19 授权 `authorize_data` | `Decode` 生成路由文本段（button_data 优先、缺失回退 feature_id）+ 完整段 Extra；`Refs[qq:interaction_type]`/`Refs[qq:interaction_data]` 保留类型与原始内层 data JSON（type 14/15/16/18/19 无 token 时不强造段，字段从 raw data 读取） | 已实现（#828；#855 补齐 type 12–19 字段与 ACK 门控；测试 `TestQQInteractionFields*855`、`TestQQInteractionAckTypeGate855`） |

## 5. 群管理与机器人信息

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| 获取群基本信息 | group_openid/name/finger_memo/class_text/tags/member_num/union_group_openid/owner_openid/owner_union_openid | `GetGroupInfo` + `transport.GroupInfo` 扩展 | 已补齐 #830（PR #837） |
| 群成员列表/详情 | 游标分页、member_openid/username/member_role/bot/joined_at/union_openid | `GetGroupMemberList`、`GetGroupMember`（游标转义/循环/上限 #595） | 已实现；#830 路径转义 |
| 群成员批量移除 / 黑名单 | `batch_remove_members` 仅 `member_openids`；黑名单 `GET/POST member_blacklist`（add/del，≤20） | `KickMember`（permanent 走黑名单）、`ListGroupBlacklist`、`UpdateGroupBlacklist` | 已修复/补齐 #830 |
| 群禁言状态/设置 | `GET/POST restrict_chat_setting`：global_rule/members；单成员最大 30 天 | `BanMember`（30 天上限 + 注入时钟 + del 空到期）、`GetGroupMuteState` | 已修复/补齐 #830 |
| 机器人群内状态 | `GET bot_state`：role/recv_msg_setting/allow_proactive_msg/admin_permissions | `GetGroupBotState`（`transport.GroupBotStateProvider`） | 已补齐 #830 |
| 群公告 | `GET announces`（游标分页，公告+入群须知） | `ListGroupAnnouncements` | 已补齐 #830 |
| 入群申请 | `GET join_request_list`；`POST approval_join_request/{member_openid}` approve/decline | `ListGroupJoinRequests`、`DecideGroupJoinRequest` | 已补齐 #830 |
| 入群自动审批策略 | `/v2/groups/join_approval_strategy` CRUD/execute/whitelist | `JoinApprovalStrategyManager`（策略 CRUD、execute、白名单用户更新） | 已实现（#841/PR #842；测试 `join_approval_strategy_test.go`） |
| 好友/用户信息 | `/v2/users/{openid}/info`（username/avatar/union_openid/allow_proactive_msg） | `GetUserInfo`、`GetUserAvatarURL` | 已实现；#830 路径转义 |

## 6. 机器人 / 频道 / 用户 / 菜单面板与其他接口

| 官方文档接口组 | v2 状态 |
|---|---|
| 获取机器人详情 `/users/@me`、频道列表 `/users/@me/guilds`、频道详情/子频道 CRUD `/guilds/...`、私信创建 `/users/@me/dms`、分享链接 `/v2/generate_url_link` | 已实现（#851/PR #852：`GetBotInfo`、`ListGuilds`、`GetGuild`、`ListGuildChannels`、`CreateGuildChannel`、`GetGuildChannel`、`UpdateGuildChannel`、`DeleteGuildChannel`、`CreateDirectMessageChannel`、`GenerateShareLink`；列表兼容数组/对象两种响应 shape；测试 `guild_test.go`） |
| 频道成员与身份组 | 已实现（#859/PR #860：`GuildMemberManager` 成员列表 after 分页去重/详情/移除/身份组成员分页 + `RoleManager` 角色列表/创建/更新/删除、成员角色 PUT/DELETE；`body` 仅允许 name/color/hoist，不支持字段/空 patch 返回 `ErrNotSupported`；测试 `guild_members_test.go`） |
| 频道权限/禁言/API 权限/精华消息 | 已实现（#863/PR #864：子频道用户/身份组权限查询与修改、频道 API 权限列表/申请、单人/批量/全员禁言（Clear/EndAt/Duration）、精华消息列表/添加/移除（all 清空）；测试 `channel_admin_test.go`） |
| 子频道在线人数、频道消息设置、论坛帖子 | 已实现（#865/PR #866：`ChannelOnlineProvider`、`GuildMessageSettingProvider`、`ForumManager` 论坛帖子列表/详情/创建/删除、论坛/开放论坛/语音成员事件原始 `Refs["qq:event_data"]`；测试 `channel_extras_test.go`） |
| 频道消息表情表态用户列表 | 已实现（#857/PR #858：`ReactionUserProvider.ListReactionUsers`，自动分页/游标转义/循环与页数上限；测试 `reaction_users_test.go`） |
| 频道音频控制、机器人上麦/下麦 | 已实现（#871/PR #872：`ChannelAudioManager`，`POST /channels/{id}/audio` 状态 0..3 与 START 参数校验、`PUT/DELETE /channels/{id}/mic`；需音频类机器人平台权限；测试 `channel_audio_test.go`） |
| 频道公告/日程/小程序 | 已下线旧频道公告/子频道公告、日程接口不计划实现；小程序页面仅为前端占位符/开放数据域说明，无后端 OpenAPI 接口（见 §9） |
| 自定义菜单 `/v2/menu` GET/PUT、指令面板 `/v2/panels` CRUD + target | 已实现（#843/PR #844：`BotMenuManager`、`CommandPanelManager`；测试 `menu_panel_test.go`） |
| 群管理（公告/机器人状态/黑名单/禁言/入群申请/自动审批策略/好友用户信息） | 已实现（#830/PR #837、#841/PR #842；测试 `group_management_test.go`、`join_approval_strategy_test.go`） |
| 素材库 / 群聊与单聊富媒体上传 / 流式消息 / 互动 ACK | 已实现（#183 / #826 / #829 / #828；测试 `rich_test.go`、`rich_media_test.go`、`stream_test.go`、`interaction_ack_test.go`） |

## 7. 修复与回归证据索引

| Issue | PR | 主题 | 主要测试 |
|---|---|---|---|
| #823 | #831 | token 端点/业务错误/并发刷新、OpenAPI `err_code` 与 40011027 重试、默认域名 | `transport/qq/token_errors_test.go`、`doctor/qq_token_url_test.go` |
| #824 | #832 | 被动回复窗口按场景 60m/5m、seq 缓存对齐 | `transport/qq/passive_window_test.go` |
| #825 | #833 | 频道/频道私信被动回复与 `/dms` 路径、事件 event_id ticket | `transport/qq/channel_dm_test.go` |
| #826 | #835 | 分片上传 block_size/file_name/md5、200MB、音视频类型、srv_send_msg | `transport/qq/rich_media_test.go` |
| #827 | #834 | 官方 reaction 嵌套 shape、mentions/@all、附件类型、新事件分类、出站 mention | `transport/qq/inbound_decode_test.go` |
| #828 | #836 | 互动事件 ACK `PUT /interactions/{id}` 与 3s AckDeadline | `transport/qq/interaction_ack_test.go` |
| #829 | #838 | 单聊流式消息 `stream_messages` 与 stream_msg_id 绑定 | `transport/qq/stream_test.go`、conformance stream |
| #830 | #837 | 群管理接口补齐、Kick/Ban 契约、GroupInfo 新字段 | `transport/qq/group_management_test.go` |
| #839 | #840 | QQ 官方文档重组与全量覆盖对照 | docs build / 文档测试 |
| #841 | #842 | 入群自动审批策略 CRUD/execute/whitelist | `transport/qq/join_approval_strategy_test.go` |
| #843 | #844 | 全局自定义菜单与指令面板管理 | `transport/qq/menu_panel_test.go` |
| #845 | #846 | 引用回复 `message_reference`/入站 `ref_msg_idx` 与单聊输入中 | `transport/qq/reply_typing_test.go` |
| #847 | #848 | 主动消息、图文卡片/suggest_prompt/is_wakeup/force_verify、按钮高级字段 | `transport/qq/send_options_test.go`、`effect/send_options_test.go` |
| #849 | #850 | 入站 ARK/nudge/message_scene ext 写入 `Event.Refs` | `transport/qq/inbound_refs_test.go` |
| #851 | #852 | 机器人信息、频道/子频道 CRUD、频道私信创建、分享链接 | `transport/qq/guild_test.go` |
| #853 | #854 | WS 分片 `/gateway/bot`、close code 分类、服务端 op1 心跳、默认 intents 精简 | `transport/qq/ws_sharding_test.go`、`internal/app/qq_shard_config_test.go` |
| #855 | #856 | 互动事件 type 12–19 字段写入 Extra/Refs、快捷菜单 feature_id 路由、ACK 仅 11/12 | `transport/qq/interaction_fields_test.go` |
| #857 | #858 | 频道消息表情表态用户列表（分页/游标/边界） | `transport/qq/reaction_users_test.go` |
| #859 | #860 | 频道成员管理（列表/详情/移除/角色成员）与 RoleManager（角色 CRUD/成员角色） | `transport/qq/guild_members_test.go` |
| #861 | #862 | 非消息/互动事件原始字段保留到 `Refs["qq:event_data"]` | `transport/qq/event_data_refs_test.go` |
| #863 | #864 | 子频道权限、API 权限、频道禁言（单人/批量/全员）、精华消息 | `transport/qq/channel_admin_test.go` |
| #865 | #866 | 子频道在线人数、频道消息设置、论坛帖子 CRUD、论坛/语音事件原始 Refs | `transport/qq/channel_extras_test.go` |
| #867 | #870 | 流式 suggest_prompt/is_wakeup（state 20）、Markdown 模板参数、引用 ignore_get_message_error、入站完整 msg_elements Refs | `transport/qq/message_gaps_test.go`、`effect/markdown_template_test.go` |
| #868 | #869 | OpenAPI 5xx err_code 有界指数退避+抖动重试、token 100001/429 重试、不可重试错误立即失败 | `transport/qq/api_retry_test.go` |
| #871 | #872 | 频道音频控制（START/PAUSE/RESUME/STOP）与机器人上麦/下麦 | `transport/qq/channel_audio_test.go` |
| #875 | #883 | 素材列表字符串 total 兼容 | `transport/qq/material_total_test.go` |
| #876 | #883 | 消息按钮仅 Markdown：纯文本自动升级、不支持组合返回 ErrNotSupported | `transport/qq/buttons_test.go`、`transport/conformance/conformance_test.go` |
| #877 | #883 | WS 默认 intents 包含 INTERACTION 1<<26、4014 可操作错误 | `transport/qq/ws_intents_877_test.go` |
| #878 | #883 | 被动回复 40054005 去重幂等成功、outbox 不死信 | `transport/qq/passive_dedup_test.go` |
| #879 | #883 | 入站内联 face 标记解析为 SegmentFace | `transport/qq/inline_face_test.go` |
| #880 | #883 | `/users/@me` 缺 bot 字段时 IsBot=true | `transport/qq/botinfo_regression_test.go` |
| #881 | #883 | 入站视频 content_type=file + .mp4 归一化为 SegmentVideo | `transport/qq/inbound_video_test.go` |
| #882 | #883 | 入站合并转发 102/103 结构化解析与兜底 | `transport/qq/forward_test.go` |

## 8. 一致性校验

- `go test -count=1 -race ./transport/qq ./transport/conformance`
- `go run ./cmd/transport-matrix -check`（矩阵漂移校验；更改能力声明/接口时必须重新生成 `docs/notes/44-capability-matrix.md`）
- `go test -count=1 -race ./...`（PR 合并前必须全绿；Redis/etcd 测试在 CI 服务容器中执行）

## 9. 仍未覆盖 / 不实现项（诚实说明）

截至 2026-12-28 全量复核，官方 api-v2 文档中的活跃 OpenAPI 接口、事件订阅与消息字段均已有实现或明确的平台限制说明，**没有未跟踪的活跃接口缺口**。以下为不实现项、平台限制或有意保留的原始数据边界：

1. **已下线接口不计划实现**：`server-inter/channel/content/announces`（频道公告/子频道公告）与 `server-inter/channel/content/schedule`（日程）在官方文档中标注【已下线】，仅保留历史资料，不提供适配器方法。
2. **频道小程序**：`server-inter/channel/miniapp/*` 仅为前端占位符/开放数据域说明，无后端 OpenAPI 接口，适配器无可实现项。
3. **已废弃 Markdown 整数 `template_id`**：`custom_template_id` + `params` 已由 `effect.MarkdownTemplate` 支持（#867）；旧整数 `template_id` 在当前文档中标注已废弃，未建模。
4. **流式消息 `input_state=11`**：`input_state=1/10/20` 与 state 20 的 `suggest_prompt`/`is_wakeup` 已实现（#829/#867）；中间自动建议态 `input_state=11` 未单独暴露。
5. **入站 `msg_elements` 嵌套元素**：完整原始 JSON 已保留在 `Refs["qq:msg_elements"]`（#867，DLQ 脱敏剥离）；嵌套元素的 typed 模型未单独暴露，消费者按需解析原始 JSON。
6. **互动事件 type 17**：文档未定义 type 17 语义，仅保留原始 `Refs["qq:interaction_data"]`；type 11–16/18/19 已解析（#855），ACK 仅 type 11/12（#828/#855）。
7. **多分片实例的上层调度**：适配器提供 `/gateway/bot`、`shard_id`/`shard_count`、`Shard()/Shardable`（#853）；多分片进程/实例的上层调度由部署层按 shard 启动多个实例完成，不在单适配器内实现。
8. **平台限制**：QQ 频道仅支持图片 URL，频道本地图片/文件返回 `ErrNotSupported`；频道音频控制/上麦/下麦需要音频类机器人平台权限（#871）。
9. **官方 SDK demo**：getting-started 仅提供 botgo/botpy/bot-node-sdk 链接，无额外协议要求；v2 使用自有实现。
