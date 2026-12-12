# v1 → v2 平台实现对照（2026-12）

本表按“适配器是否具备该能力”对比 `v1-archived` 与当前 v2。v2 的公共出站消息模型已包含
按钮、Embeds 与 Ephemeral 标志，平台按能力映射或降级。

| 平台 | v2 入站模式 | v2 出站 | 已补齐的 v1 能力 | 仍缺 |
|---|---|---|---|---|
| OneBot | reverse WS / forward WS / http_post | 文本、图片、音频、视频、文件、@、@全体、表情、引用、撤回、禁言、踢人 | `at all`、`face`、record/video 出站、本地文件、forward 入站、Embeds 文本降级 | 合并转发发送/展开、引用消息附件补全、群文件/OCR/历史等扩展 API |
| Telegram | polling / webhook | 文本、图片、音频、视频、文件、引用、编辑、撤回、回应、禁言/踢人、内联键盘 | webhook、voice/audio/video/animation/sticker 入站、audio/video 出站、reply_to、inline keyboard、callback answer、getFile 换链、Embeds 文本降级 | 投票、Ephemeral |
| Milky | WS 事件 + HTTP API | 文本、图片、音频、视频、文件、@、@全体、表情、引用、撤回、回应 | record/video、mention_all/face、`upload_*_file`、群消息回应、Embeds 文本降级 | 群文件目录管理、合并转发、light_app/xml、完整群管理 API |
| Satori | WS / webhook | 文本、图片、音频、视频、文件、@、@全体、表情、引用、编辑、撤回、回应、按钮 | webhook、`<at type="all"/>`、emoji/face、link/sharp 降级、button/embed 元素 | 交互回执、proxy/meta 高级 API、完整 guild 管理 |
| Discord | gateway / interactions | 文本、图片、音频、视频、文件、@、@全体、引用、编辑、撤回、回应、禁言/踢人、Embeds、Buttons、Ephemeral followup | interactions（Ed25519 + deferred + followup）、音频/视频附件、@everyone、Embeds/Buttons/Ephemeral | Modal 响应、语音/Threads |
| QQ 官方 | webhook / WebSocket gateway | 文本、图片、文件、引用、撤回、分片媒体、WS 重连、内联键盘 | 分片上传（≤100MB）、按钮键盘、Embeds 文本降级 | Markdown/ARK、素材库 API、频道表情回应 |
| 企业微信 | 长连接 / webhook | 文本、图片、语音、视频、文件、引用、主动推送、模板卡片 | 长连接、分片素材、主动推送、视频/引用/aeskey、模板卡片事件与发送、`DownloadMedia` 解密 | 流式回复 |
| Terminal | stdin | 文本 | — | — |

## 说明

- “已补齐”只表示 v2 有对应代码路径与测试；不支持的平台会对 Buttons/Embeds 做忽略或文本降级。
- 剩余“大项”主要是平台专属 UI 与管理 API：QQ Markdown/ARK、Discord Modal/语音/Threads、
  企业微信流式回复；这些需要继续扩展 `effect.Message` 或增加平台可选接口。
- 平台专属管理 API（群文件、OCR、历史消息、语音频道等）未纳入适配器；需要时按账号需求以可选接口增量添加。
