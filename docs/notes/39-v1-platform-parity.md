# v1 → v2 平台实现对照（2026-12）

> **状态：当前平台对照（部分为两代都缺）**。Telegram 投票/Ephemeral、Discord Modal/语音/Threads 不是 v1→v2 回归；详见 [40](40-v1-v2-parity-audit.md)。

本表按“适配器是否具备该能力”对比 `v1-archived` 与当前 v2。v2 的公共出站消息模型已包含
按钮、Embeds 与 Ephemeral 标志，平台按能力映射或降级。

| 平台 | v2 入站模式 | v2 出站 | 已补齐的 v1 能力 | 仍缺 |
|---|---|---|---|---|
| OneBot | reverse WS / forward WS / http_post | 文本、图片、音频、视频、文件、@、@全体、表情、引用、撤回、禁言、踢人 | `at all`、`face`、record/video 出站、本地文件、forward 入站、群/成员/用户管理、历史消息、Embeds 文本降级 | 合并转发发送/展开、引用消息附件、群文件/OCR |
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
- `TypingNotifier`：正在输入

账号 Host 会通过 `Context.Services["platform"]` 注入当前账号的平台适配器；插件可用
`transport.As[transport.GroupManager](pctx.Services["platform"])` 获取能力，不支持时返回
`transport.ErrNotSupported`。

## 说明

- “已补齐”只表示 v2 有对应代码路径与测试；不支持的平台会对 Buttons/Embeds 做忽略或文本降级。
- 剩余“大项”主要是平台专属 UI 与管理 API：QQ Markdown/ARK、素材库、频道表情；Discord Modal/语音/Threads；
  企业微信流式回复；Telegram 投票；OneBot 合并转发/引用附件/群文件/OCR；Milky 群文件目录/合并转发。
- 管理接口已覆盖群成员管理、群信息、用户资料、历史消息与主动推送；更细的平台专属 API
  （群文件目录、精华消息、公告、权限策略等）仍按账号需求增量实现。
