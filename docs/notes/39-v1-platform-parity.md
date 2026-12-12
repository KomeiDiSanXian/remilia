# v1 → v2 平台实现对照（2026-12）

> **状态：当前平台对照（部分为两代都缺）**。Telegram 投票/Ephemeral、Discord Modal/语音/Threads 不是 v1→v2 回归；详见 [40](40-v1-v2-parity-audit.md)。

本表按“适配器是否具备该能力”对比 `v1-archived` 与当前 v2。v2 的公共出站消息模型已包含
按钮、Embeds 与 Ephemeral 标志，平台按能力映射或降级。

| 平台 | v2 入站模式 | v2 出站 | 已补齐的 v1 能力 | 仍缺 |
|---|---|---|---|---|
| OneBot | reverse WS / forward WS / http_post | 文本、图片、音频、视频、文件、@、@全体、表情、引用、合并转发、撤回、禁言、踢人 | `at all`、`face`、record/video 出站、本地文件、forward 入站/发送/展开、引用附件回查、群/成员/用户管理、历史消息、群文件、OCR、Embeds 文本降级 | — |
| Telegram | polling / webhook | 文本、图片、音频、视频、文件、引用、编辑、撤回、回应、禁言/踢人、内联键盘 | webhook、voice/audio/video/animation/sticker 入站、audio/video 出站、reply_to、inline keyboard、callback answer、getFile 换链、用户资料/头像、输入中、Embeds 文本降级 | 投票、Ephemeral |
| Milky | WS 事件 + HTTP API | 文本、图片、音频、视频、文件、@、@全体、表情、引用、撤回、回应 | record/video、mention_all/face、`upload_*_file`、群消息回应、群/成员/用户管理、历史消息、Embeds 文本降级 | 群文件目录管理、合并转发、light_app/xml |
| Satori | WS / webhook | 文本、图片、音频、视频、文件、@、@全体、表情、引用、编辑、撤回、回应、按钮 | webhook、`<at type="all"/>`、emoji/face、link/sharp 降级、button/embed 元素、群/成员/用户查询、历史消息、主动推送 | 角色管理、proxy/meta 高级 API |
| Discord | gateway / interactions | 文本、图片、音频、视频、文件、@、@全体、引用、编辑、撤回、回应、禁言/踢人、Embeds、Buttons、Ephemeral followup | interactions（Ed25519 + deferred + followup）、音频/视频附件、@everyone、Embeds/Buttons/Ephemeral、服务器/成员/用户查询、历史消息、主动推送、输入中 | Modal 响应、语音/Threads |
| QQ 官方 | webhook / WebSocket gateway | 文本、图片、文件、引用、撤回、分片媒体、WS 重连、内联键盘 | 分片上传（≤100MB）、按钮键盘、群/成员/用户管理、群主/管理员角色解析、Embeds 文本降级 | Markdown/ARK、素材库 API、频道表情回应、已加入群列表 |
| 企业微信 | 长连接 / webhook | 文本、图片、语音、视频、文件、引用、主动推送、模板卡片 | 长连接、分片素材、主动推送、视频/引用/aeskey、模板卡片事件与发送、`DownloadMedia` 解密 | 流式回复、群/成员管理（平台无接口） |
| Terminal | stdin | 文本 | — | — |

## 管理接口

v2 在 `transport/management.go` 提供可选接口，适配器按能力实现：

- `GroupManager`：踢人、禁言、设置管理员
- `AutoModerator`：删除他人消息、全员禁言
- `GroupInfoProvider`：群信息、成员列表/详情、已加入群
- `UserInfoProvider`：用户资料、头像
- `SessionNotifier`：主动私聊/群推送
- `MessageHistoryProvider`：单条消息、历史消息
- `ForwardResolver`：展开合并转发（OneBot `get_forward_msg`）
- `GroupFileManager`：群文件列表/上传/下载链接/删除
- `OCRService`：图片文字识别
- `TypingNotifier`：正在输入

账号 Host 会通过 `Context.Services["platform"]` 注入当前账号的平台适配器；插件可用
`transport.As[transport.GroupManager](pctx.Services["platform"])` 获取能力，不支持时返回
`transport.ErrNotSupported`。

## 说明

- “已补齐”只表示 v2 有对应代码路径与测试；不支持的平台会对 Buttons/Embeds 做忽略或文本降级。
- 剩余“大项”主要是平台专属 UI 与管理 API：QQ Markdown/ARK、素材库、频道表情；Discord Modal/语音/Threads；
  企业微信流式回复；Telegram 投票；Milky 群文件目录/合并转发。
- 管理接口已覆盖群成员管理、群信息、用户资料、历史消息与主动推送；更细的平台专属 API
  （群文件目录、精华消息、公告、权限策略等）仍按账号需求增量实现。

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
