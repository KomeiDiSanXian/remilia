# 46 — QQ 官方 Bot API 重新整理与 v2 覆盖对照（2026-12）

> 参考官方文档：<https://bot.q.qq.com/wiki/develop/api-v2/>（2026-12-27 抓取 api-v2 共 198 个页面做全量对照）。
> 本文把分散的历史页面/autogen 页面按实现主题重新组织，并记录 v2 适配器 `transport/qq` 的实现位置、回归测试和剩余缺口。
> 能力位/接口/模式差异的机器可读来源仍是 [44 — 适配器能力矩阵](44-capability-matrix.md)（`cmd/transport-matrix` 生成，CI 校验），本文不替代它。

## 1. 接入与鉴权

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| 启动接入（getting-started） | AppID / AppSecret；Token 鉴权已废弃，使用 Access Token | `transport/qq.Config.AppID/AppSecret`；`New` 派生 Ed25519 密钥 | 已实现 |
| 获取访问凭证（access-token） | `POST https://api.bot.qq.com/app/getAppAccessToken`；HTTP 200 业务错误在响应体 `code`；有效期 7200s，过期前 60s 刷新；并发不应重复获取；`100001`/HTTP 429 可退避重试 | `defaultTokenURL`、`accessToken`、`fetchAccessToken`、`tokenFetch` singleflight；token 端点 100001/429 有界重试（#868） | 本轮修复 #823（PR #831）；重试策略测试 `api_retry_test.go::TestQQTokenRetry868`；`token_errors_test.go::TestQQToken*823` |
| API 调用指南（api-call-guide） | Base URL `https://api.bot.qq.com`；`Authorization: QQBot <token>`；错误以响应体 `err_code` 为准；`40011027` 刷新 token 后重试（最多一次）；`50000000~59999999` 指数退避+抖动+次数上限；其它错误不重试 | `doAPI`、`apiRequest`、`parseQQAPIError`、`qqAPIError`；`maxQQRetries=2` 共享 3 次尝试预算、250ms 指数退避+50% 抖动（#868） | 本轮修复 #823/#868；重试测试 `api_retry_test.go::TestQQAPIRetryServerErrors868`、`TestQQAPIError*823` |
| 唯一身份机制 | 不同 AppID 下 user/group/member openid 不同 | Decode 保留平台字段，不自行跨 AppID 合并 | 已实现（平台语义） |
| 全链路追踪 | 响应头 `X-Tps-trace-ID` / body `trace_id` | `qqAPIError.TraceID` 解析保留 | 已实现（#823） |

## 2. 事件订阅与通知

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| Webhook 签名校验 | Ed25519；`X-Signature-Ed25519` / `X-Signature-Timestamp`；`timestamp+body` 验签 | `verifySignature`、`webhooktime.Check`（`ReplayWindow` 默认前后 5 分钟） | 已实现（#682 回归测试 `replay_window_test.go`） |
| Webhook 回调地址验证（op=13） | `plain_token`/`event_ts` 返回 `plain_token` + Ed25519 签名 | `handleWebhook` op=13 分支 | 已实现（`TestWebhookValidationAndDispatch`） |
| Webhook Dispatch（op=0）/心跳（op=1） | op=0 事件；回 op=12 ACK；op=1 回 op=11 | `handleWebhook`；先 spool durable append 再 ACK，失败 503 | 已实现（#349/#537） |
| WebSocket Gateway | `GET /gateway`（分片用 `GET /gateway/bot`）获取 wss；op10 Hello；op2 Identify（含 `shard:[id,count]`）；op1 客户端/服务端心跳；op6 Resume；op7/op9 处理 | `ws.go`：`connectWS`、`authFrameWithShard`、`gatewayURL`、`wsSession`、durable 序号提交；`Config.ShardID/ShardCount` + `Shard()`/`Shardable`（ws） | 已实现（#219/#537；#853 分片与服务端 op1 心跳；测试 `ws_*_test.go`、`ws_sharding_test.go`） |
| WebSocket 错误码 | 4006/4007 重新 Identify；4008/4009 可继续 Resume；4900–4913 重新 Identify；4001/4002/4010–4014、4914/4915 不可重试 | `ws.go` close code 分类：保留/重置 session、永久错误停止后台重连并记录 gateway 错误 | 本轮实现 #853（`TestQQWSCloseCodeHandling853`） |
| Intents | GUILDS 1<<0、GUILD_MEMBERS 1<<1、GUILD_MESSAGES 1<<9、GUILD_MESSAGE_REACTIONS 1<<10、DIRECT_MESSAGE 1<<12、GROUP_MEMBER_EVENT 1<<24（事件页）、GROUP_AND_C2C_EVENT 1<<25、INTERACTION 1<<26、MESSAGE_AUDIT 1<<27、FORUMS_EVENT 1<<28、AUDIO_ACTION 1<<29、PUBLIC_GUILD_MESSAGES 1<<30 | `Config.Intents`；默认值排除特权位并移除废弃 1<<18/1<<19；显式配置原样使用 | 已实现（#219；#853 按官方最新 payload 表精简默认值，事件页确认 1<<24） |
| 通用载荷/opcode | `id/op/d/s/t`；opcode 0/1/2/6/7/9/10/11/12/13 | `envelope` / `wsPayload` / `wsAuthFrame` | 已实现 |
| 事件类型：C2C/群聊/好友/权限 | C2C_MESSAGE_CREATE、GROUP_AT/GROUP_MESSAGE_CREATE、FRIEND_ADD/DEL、C2C_MSG_RECEIVE/REJECT、GROUP_ADD/DEL_ROBOT、GROUP_MEMBER_ADD/REMOVE、GROUP_JOIN_REQUEST、GROUP_BOT_*、GROUP_MEMBER_ROLE_CHANGE、INTERACTION_CREATE、SUBSCRIBE_MESSAGE_STATUS | `Decode` 事件分类与 chat/sender/role/union/avatar 映射；`classify` 会话 ID | 本轮修复/补齐 #827（PR #834）；测试 `TestQQNewEventClassification827` |
| 事件类型：频道/频道私信/表态/审核 | AT_MESSAGE_CREATE、MESSAGE_CREATE、DIRECT_MESSAGE_CREATE、MESSAGE_DELETE、MESSAGE_REACTION_ADD/REMOVE、GUILD_*、CHANNEL_*、MESSAGE_AUDIT_* | `Decode` 对应 Kind（Reaction/MessageDelete/ChannelChange/GuildChange/MessageAudit 等）；官方 reaction 嵌套 shape | 本轮修复 #827；测试 `TestQQDecodeOfficialReactionShape827` |
| 事件特有字段补充 | 群角色变更 previous_member_role/admin_permissions、入群申请 verify_info/auto_approved、好友 scene/scene_param/short_code、机器人权限/主动消息/接收范围变更、订阅状态 result、频道/子频道元数据、消息审核字段 | 非消息/非互动白名单事件将原始内层 d JSON 写入 `Refs["qq:event_data"]`（DLQ 脱敏剥离）；通用 Kind/Chat/Sender/NativeID 保持 | 本轮实现 #861；测试 `TestQQEventDataRefs*861` |

## 3. 消息收发

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| 被动消息窗口 | 单聊 60 分钟/4 次；群聊 60 分钟/5 次（管理员 50 次）；频道/频道私信 5 分钟 | `passiveTTLForEvent`、`groupC2CPassiveTTL`、ticket TTL 与 seq 缓存对齐 | 本轮修复 #824（PR #832）；测试 `passive_window_test.go::TestQQPassiveWindow*824` |
| 消息去重 / msg_seq | 相同 msg_id+msg_seq 去重；重试复用同一序号 | `seqForEffectLocked`、`passiveSeqIdentity`、`rollbackSeqAssignmentLocked` | 已实现（#592 回归测试）；#824 对齐窗口 |
| 发送单聊/群聊消息 | `/v2/users/{openid}/messages`、`/v2/groups/{openid}/messages`；msg_type 0/2/3/7/8；主动消息（无 msg_id/event_id）与被动 msg_id/event_id/msg_seq；`message_reference` 引用回复（含 `ignore_get_message_error`）；单聊 `msg_type=6` 输入中；`card` 图文卡片、`suggest_prompt`、`is_wakeup`、`force_verify_image_resource` | `Encode` 单聊/群聊分支；`marshalPassiveReply`；主动/被动由 `ReplyTo` 区分；`qqTuwenCard`、`qqSuggestPrompts`、`qqMessageReference`；`typing.go::SendTyping`（`TypingNotifier` + `CapTyping`） | 已实现；#825 修复 event_id ticket；#845 补齐引用回复与输入中；#847 补齐主动消息与发送选项；#867 补齐引用忽略详情错误标记 |
| 发送频道消息 | `POST /channels/{channel_id}/messages`；被动 `msg_id`/`event_id` | `Encode` 频道分支 + `marshalChannelPassiveReply` | 本轮修复 #825（PR #833，频道回复此前未带被动标记） |
| 频道私信 | `POST /dms/{guild_id}/messages`、`DELETE /dms/{guild_id}/messages/{message_id}` | `qqChannelMessagePath`、`Encode`/`ActionDelete` dm 分支 | 本轮修复 #825（此前误用 `/channels`） |
| 撤回消息 | 单聊/群聊/频道/频道私信撤回；超过 2 分钟不可撤回 | `ActionDelete` 四条路径 | 已实现（平台时限由 API 返回） |
| 频道表情表态 | `PUT/DELETE /channels/{channel_id}/messages/{message_id}/reactions/{type}/{id}`；用户列表 `GET .../reactions/{type}/{id}?cookie=&limit=` | `ActionReact`、`qqReaction`；事件解码 #827；`ReactionUserProvider.ListReactionUsers` 自动分页/游标转义/循环与上限保护 | 已实现（#183/#369/#827）；#857 补齐表态用户列表 |
| 富媒体消息 / 分片上传 | 整文件 ≤5MB；分片 `upload_prepare`（block_size 字符串）→ PUT → `upload_part_finish`（block_size/md5）→ `/files` 合并（file_name）；硬限制 200MB；图片/视频/语音/文件 file_type 1/2/3/4；`srv_send_msg=false` 仅取 file_info | `sendMedia`、`uploadChunked`、`uploadChunked` 解析、`mediaOf`、`mediaContentType`、`maxMediaBytes=200MiB` | 本轮修复 #826（PR #835）；测试 `rich_media_test.go::*826` |
| 素材库（Markdown 图片） | `/v2/media-images` prepare/complete/list/delete；10MB、png/jpeg/gif/webp；最长 90 天滑动过期 | `material.go`：`UploadMaterial/ListMaterials/GetMaterial/DeleteMaterial` | 已实现（#183；测试 `rich_test.go::TestMaterial*`） |
| Markdown / ARK / Embed | 单聊/群聊自定义 Markdown 已开放；ARK 模板 23/24/37；频道 embed/markdown/ark；Markdown 模板 `custom_template_id` + `params`（当前 autogen 文档标注【已废弃】但仍兼容存量账号） | `qqMarkdown`、`qqMarkdownTemplate`、`qqARK`、按钮/Embeds 降级；超长降级纯文本 | 已实现（#183）；#867 补齐 `effect.MarkdownTemplate` 模板参数映射与校验（`template_id` 整数旧字段未建模） |
| 消息按钮 / 文本交互 | keyboard `<qqbot-at-user id="" />`、`<qqbot-at-everyone />`；旧 `<@id>`/`@everyone` 即将弃用；按钮 action type 0/1/2；`visited_label`/style 0,1,3、`group_id`、`enter`/`reply`/`anchor`、`modal`、`permission{type,specify_user_ids,specify_role_ids}` | `qqKeyboard`/`qqButtonModal` 映射与校验；`effect.Button` 高级字段；`textOf` 生成新 mention 格式；`Decode` 解析 mentions 数组/@all | 本轮修复 mention 新格式 #827；#847 补齐按钮高级字段 |
| 流式发送单聊消息 | `POST /v2/users/{openid}/stream_messages`：首片返回 `id` 为 `stream_msg_id`；index 递增；input_mode replace/append；input_state 1/10/20（20 携带 `suggest_prompt`）；`is_wakeup` 不校验 msg_id/event_id；content_type text/markdown；msg_id/event_id/msg_seq | `stream.go`：`encodeStream`、`sendStream`、stream binding 缓存、wakeup 逻辑流绑定；`Capabilities.Stream=true` | 本轮实现 #829（PR #838）；#867 补齐 `suggest_prompt`/`is_wakeup`（测试 `message_gaps_test.go::TestQQStreamOptions867`），`stream_test.go::TestQQStream*829` |
| 入站附件/引用/卡片/戳一戳 | attachments（image/voice/video/file）；message_scene ext（msg_idx/ref_msg_idx/auth_token）；ark_data；nudge；递归 msg_elements（含嵌套 ark_data/attachments） | 附件类型映射、当前 msg_elements 选择、Caps.Mentions；#849 `ark_data`/`nudge`/`message_type` 与 scene ext 写入 `Event.Refs`（`qq:*` 键，DLQ 脱敏剥离）；#845 `ref_msg_idx` 生成 `SegmentReply`；#867 完整 `msg_elements` 原始 JSON 写入 `Refs["qq:msg_elements"]` | 已实现原始字段保留；嵌套元素 typed 语义由消费者解析（`TestQQMsgElementsRefs867`） |
| 入站 @ 与 Caps | `mentions` 数组含 member_openid/is_you/scope=all/member_role；`content` 中 `<@id>`/`<@all>` | `Decode` mentions/Caps 构建、SegmentMentionAll、去 token 正文 | 本轮修复 #827；测试 `TestQQGroupMentionsAndAll827` |

## 4. 互动事件（INTERACTION_CREATE）

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| 互动事件响应 | 仅 type=11（消息按钮）/12（快捷菜单）需在 3 秒内 `PUT /interactions/{interaction_id}` body `{"code":0}`；同 id 只能回应一次；id 取内层 d.id | `interaction.go::AckInteraction`（`transport.InteractionAcker`）、`Capabilities.AckDeadline=3s`、幂等/并发合并缓存；#855 按 `Refs["qq:interaction_type"]` 门控，已知 type 13–19 no-op | 已实现 #828；#855 补齐类型门控；测试 `interaction_ack_test.go`、`interaction_fields_test.go` |
| 互动事件字段 | type 11 按钮、12 快捷菜单 `feature_id`、13 反馈 `feedback_opt`/`checked`/`message_scene.ext`、14 清空、15 故事集 `action`、16 切换模型 `action`、18/19 授权 `authorize_data` | `Decode` 生成路由文本段（button_data 优先、缺失回退 feature_id）+ 完整段 Extra；`Refs[qq:interaction_type]`/`Refs[qq:interaction_data]` 保留类型与原始内层 data JSON（type 14/15/16/18/19 无 token 时不强造段，字段从 raw data 读取） | 本轮实现 #855；测试 `TestQQInteractionFields*855`、`TestQQInteractionAckTypeGate855` |

## 5. 群管理与机器人信息

| 官方文档 | 关键约定 | v2 实现 | 状态 / 证据 |
|---|---|---|---|
| 获取群基本信息 | group_openid/name/finger_memo/class_text/tags/member_num/union_group_openid/owner_openid/owner_union_openid | `GetGroupInfo` + `transport.GroupInfo` 扩展 | 本轮补齐 #830（PR #837） |
| 群成员列表/详情 | 游标分页、member_openid/username/member_role/bot/joined_at/union_openid | `GetGroupMemberList`、`GetGroupMember`（游标转义/循环/上限 #595） | 已实现；#830 路径转义 |
| 群成员批量移除 / 黑名单 | `batch_remove_members` 仅 `member_openids`；黑名单 `GET/POST member_blacklist`（add/del，≤20） | `KickMember`（permanent 走黑名单）、`ListGroupBlacklist`、`UpdateGroupBlacklist` | 本轮修复/补齐 #830 |
| 群禁言状态/设置 | `GET/POST restrict_chat_setting`：global_rule/members；单成员最大 30 天 | `BanMember`（30 天上限 + 注入时钟 + del 空到期）、`GetGroupMuteState` | 本轮修复/补齐 #830 |
| 机器人群内状态 | `GET bot_state`：role/recv_msg_setting/allow_proactive_msg/admin_permissions | `GetGroupBotState`（`transport.GroupBotStateProvider`） | 本轮补齐 #830 |
| 群公告 | `GET announces`（游标分页，公告+入群须知） | `ListGroupAnnouncements` | 本轮补齐 #830 |
| 入群申请 | `GET join_request_list`；`POST approval_join_request/{member_openid}` approve/decline | `ListGroupJoinRequests`、`DecideGroupJoinRequest` | 本轮补齐 #830 |
| 入群自动审批策略 | `/v2/groups/join_approval_strategy` CRUD/execute/whitelist | 未实现 | 缺口，见 §9 |
| 好友/用户信息 | `/v2/users/{openid}/info`（username/avatar/union_openid/allow_proactive_msg） | `GetUserInfo`、`GetUserAvatarURL` | 已实现；#830 路径转义 |

## 6. 机器人 / 频道 / 用户 / 菜单面板与其他接口

| 官方文档接口组 | v2 状态 |
|---|---|
| 获取机器人详情 `/users/@me`、频道列表 `/users/@me/guilds`、频道详情/子频道 CRUD `/guilds/...`、私信创建 `/users/@me/dms`、分享链接 `/v2/generate_url_link` | 已实现（#851：`GetBotInfo`、`ListGuilds`、`GetGuild`、`ListGuildChannels`、`CreateGuildChannel`、`GetGuildChannel`、`UpdateGuildChannel`、`DeleteGuildChannel`、`CreateDirectMessageChannel`、`GenerateShareLink`；列表兼容数组/对象两种响应 shape） |
| 频道成员与身份组 | #859：`GuildMemberManager`（成员列表 after 分页去重、详情、移除、身份组成员分页）+ `RoleManager`（角色列表/创建/更新/删除、成员角色 PUT/DELETE）；`body` 仅允许 name/color/hoist，不支持字段/空 patch 返回 `ErrNotSupported` | 已实现（测试 `guild_members_test.go`） |
| 频道权限/禁言/API 权限/精华消息 | #863 补齐子频道用户/身份组权限查询与修改、频道 API 权限列表/申请、单人/批量/全员禁言（Clear/EndAt/Duration）、精华消息列表/添加/移除（all 清空） | 已实现（测试 `channel_admin_test.go`） |
| 子频道在线人数 `/channels/{id}/online_nums`、频道消息设置 `/guilds/{id}/message/setting`、论坛帖子 `/channels/{id}/threads*`、论坛/开放论坛/语音成员事件原始字段 | 已实现（#865：`ChannelOnlineProvider`、`GuildMessageSettingProvider`、`ForumManager`，`Refs["qq:event_data"]`） |
| 频道音频控制 `POST /channels/{id}/audio`、机器人上麦/下麦 `PUT/DELETE /channels/{id}/mic` | 已实现（#871：`ChannelAudioManager`，状态 0..3 与 START 参数校验；需音频类机器人平台权限） |
| 频道公告/日程/小程序 | 已下线旧公告/日程不计划实现；小程序页面仅为前端占位符/开放数据域说明，无后端 OpenAPI 接口 |
| 自定义菜单 `/v2/menu` GET/PUT、指令面板 `/v2/panels` CRUD + target | 见 #843（PR #844） |
| 群公告/机器人状态/黑名单/禁言/入群申请 | 已实现（#830） |
| 素材库 / 群聊与单聊富媒体上传 / 流式消息 | 已实现（#183 / #826 / #829） |
| 入群自动审批策略 | 已实现（#841/PR #842） |

## 7. 本轮修复与回归证据索引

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
| #839 | 本文档 PR | QQ 官方文档重组与全量覆盖对照 | docs build / 文档测试 |
| #841 | #842 | 入群自动审批策略 CRUD/execute/whitelist | `transport/qq/join_approval_strategy_test.go` |
| #843 | #844 | 全局自定义菜单与指令面板管理 | `transport/qq/menu_panel_test.go` |
| #845 | #846 | 引用回复 `message_reference`/入站 `ref_msg_idx` 与单聊输入中 | `transport/qq/reply_typing_test.go` |
| #849 | 本行 PR | 入站 ARK/nudge/message_scene ext 写入 `Event.Refs` | `transport/qq/inbound_refs_test.go` |
| #851 | 本行 PR | 机器人信息、频道/子频道 CRUD、频道私信创建、分享链接 | `transport/qq/guild_test.go` |
| #847 | 本行 PR | 主动消息、图文卡片/suggest_prompt/is_wakeup/force_verify、按钮高级字段 | `transport/qq/send_options_test.go`、`effect/send_options_test.go` |
| #853 | 本行 PR | WS 分片 `/gateway/bot`、close code 分类、服务端 op1 心跳、默认 intents 精简 | `transport/qq/ws_sharding_test.go`、`internal/app/qq_shard_config_test.go` |
| #855 | 本行 PR | 互动事件 type 12–19 字段写入 Extra/Refs、快捷菜单 feature_id 路由、ACK 仅 11/12 | `transport/qq/interaction_fields_test.go` |
| #857 | 本行 PR | 频道消息表情表态用户列表（分页/游标/边界） | `transport/qq/reaction_users_test.go` |
| #868 | 本行 PR | OpenAPI 5xx err_code 有界指数退避+抖动重试、token 100001/429 重试、不可重试错误立即失败 | `transport/qq/api_retry_test.go` |
| #867 | 本行 PR | 流式 suggest_prompt/is_wakeup（state 20）、Markdown 模板参数、引用 ignore_get_message_error、入站完整 msg_elements Refs | `transport/qq/message_gaps_test.go`、`effect/markdown_template_test.go` |
| #859 | 本行 PR | 频道成员管理（列表/详情/移除/角色成员）与 RoleManager（角色 CRUD/成员角色） | `transport/qq/guild_members_test.go` |
| #861 | 本行 PR | 非消息/互动事件原始字段保留到 `Refs["qq:event_data"]` | `transport/qq/event_data_refs_test.go` |
| #863 | 本行 PR | 子频道权限、API 权限、频道禁言（单人/批量/全员）、精华消息 | `transport/qq/channel_admin_test.go` |
| #865 | 本行 PR | 子频道在线人数、频道消息设置、论坛帖子 CRUD、论坛/语音事件原始 Refs | `transport/qq/channel_extras_test.go` |
| #871 | 本行 PR | 频道音频控制（START/PAUSE/RESUME/STOP）与机器人上麦/下麦 | `transport/qq/channel_audio_test.go` |

## 8. 一致性校验

- `go test -count=1 -race ./transport/qq ./transport/conformance`
- `go run ./cmd/transport-matrix -check`（矩阵漂移校验；更改能力声明/接口时必须重新生成 `docs/notes/44-capability-matrix.md`）
- `go test -count=1 -race ./...`（PR 合并前必须全绿；Redis/etcd 测试在 CI 服务容器中执行）

## 9. 仍未覆盖 / 后续跟踪（诚实缺口）

以下条目在 2026-12-27 全量对照中确认仍缺失或仅部分实现，**不声称已支持**；如需要可在后续 issue 中按模块拆分：

1. **入群自动审批策略**：`GET/POST/PATCH/DELETE /v2/groups/join_approval_strategy`、`.../{id}/execute`、`.../{id}/whitelist_users`。
2. **自定义菜单与指令面板**：`/v2/menu`、`/v2/panels*`。
3. **频道/频道管理 v1 长尾（剩余）**：基础机器人/频道/子频道/私信/分享链接由 #851 跟踪；成员/角色由 #859 实现；权限/API 权限/禁言/精华消息由 #863 实现；论坛帖子与在线人数/消息设置由 #865 实现；频道音频控制/上麦/下麦已由 #871 实现（需音频类机器人平台权限）；文档标注【已下线】的频道旧公告/子频道公告、日程不计划实现；小程序页面仅前端占位符/开放数据域说明，无后端 OpenAPI 接口。
4. **发送消息字段（剩余）**：图文卡片 `msg_type=8`、`suggest_prompt`、`is_wakeup`、`force_verify_image_resource`、主动消息与按钮高级字段已由 #847 补齐；`message_reference`（含 `ignore_get_message_error`）与输入中 `msg_type=6` 已由 #845/#867 补齐；流式 `suggest_prompt`/`is_wakeup` 与 Markdown 模板参数（`custom_template_id` + `params`，当前文档标注已废弃）已由 #867 补齐。剩余仅：已废弃整数 `template_id` 旧字段未建模；流式 `input_state=11` 中间自动建议态未单独暴露。
5. **入站结构化消息（剩余）**：顶层 `ark_data`/`nudge`/`message_type` 与 `message_scene.ext`（source/msg_idx/ref_msg_idx/auth_token）已由 #849 暴露到 `Event.Refs`（`qq:*` 键，DLQ 脱敏剥离），`ref_msg_idx` 引用段见 #845；#867 已将完整 `msg_elements`（含嵌套 `ark_data`/递归元素）原始 JSON 写入 `Refs["qq:msg_elements"]`；剩余：嵌套元素的 typed 模型未单独暴露，消费者按需解析原始 JSON。
6. **互动事件细分（已补齐）**：#855 已将 type 12 快捷菜单 `feature_id`、type 13 反馈 `feedback_opt`/`checked`/`message_scene.ext`、type 14/15/16 `action`、type 18/19 `authorize_data` 写入段 Extra（有路由 token 时）与 `Refs["qq:interaction_data"]`（总是保留原始内层 data），并按官方文档仅对 type 11/12 执行 ACK。剩余：文档未定义的 type 17 无专门语义，仅保留原始 Refs。
7. **WebSocket 细节（已补齐）**：#853 已实现 `/gateway/bot` 分片地址、`shard_id`/`shard_count` 配置与 `Shard()/Shardable`（ws）、4006/4007/4008/4009/4900–4913/永久码分类重试、服务端 op1 心跳回复、默认 intents 移除 1<<18/1<<19（保留事件页确认的 `GROUP_MEMBER_EVENT 1<<24`）。剩余：多分片实例的上层调度器（由部署层按 shard_id/count 启动多个进程/实例），不在单适配器内实现。
8. **频道表情表态用户列表（已补齐）**：#857 新增 `transport.ReactionUserProvider` 与 QQ `ListReactionUsers`（`GET .../reactions/{type}/{id}?cookie=&limit=`，自动分页/游标转义/循环与页数上限/ctx 取消）。
9. **官方 SDK demo**：getting-started 仅提供 botgo/botpy/bot-node-sdk 链接，无额外协议要求；v2 使用自有实现。
