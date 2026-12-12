# v1 → v2 平台实现对照（2026-12）

本表按“适配器是否具备该能力”对比 `v1-archived` 与当前 v2。v2 的公共事件模型只保留
跨平台可表达的能力；按钮、Embeds、模板卡片等平台专属 UI 不在本表“已补齐”范围。

| 平台 | v2 入站模式 | v2 出站 | 已补齐的 v1 能力 | 仍缺 |
|---|---|---|---|---|
| OneBot | reverse WS / forward WS / http_post | 文本、图片、音频、视频、文件、@、@全体、表情、引用、撤回、禁言、踢人 | `at all`、`face`、record/video 出站、本地文件 | 合并转发节点、引用消息附件补全、群文件/OCR/历史等扩展 API |
| Telegram | polling / webhook | 文本、图片、音频、视频、文件、引用、编辑、撤回、回应、禁言/踢人 | webhook、voice/audio/video/animation/sticker 入站、audio/video 出站、reply_to | 内联键盘/按钮、callback answer、投票、文件下载换链、Ephemeral |
| Milky | WS 事件 + HTTP API | 文本、图片、音频、视频、文件、@、@全体、表情、引用、撤回、回应 | record/video、mention_all/face、`upload_*_file`、群消息回应 | 群文件目录管理、合并转发、light_app/xml、完整群管理 API |
| Satori | WS / webhook | 文本、图片、音频、视频、文件、@、@全体、表情、引用、编辑、撤回、回应 | webhook、`<at type="all"/>`、emoji/face、link/sharp 降级 | 按钮/交互回执、proxy/meta 高级 API、完整 guild 管理 |
| Discord | gateway / interactions | 文本、图片、音频、视频、文件、@、@全体、引用、编辑、撤回、回应、禁言/踢人 | interactions（Ed25519 + deferred + followup）、音频/视频附件、@everyone | Ephemeral、Embeds/Buttons/Modal 回执、语音/Threads |
| QQ 官方 | webhook / WebSocket gateway | 文本、图片、文件、引用、撤回、分片媒体、WS 重连 | 分片上传（≤100MB） | Markdown/按钮/ARK、素材库 API、频道表情回应 |
| 企业微信 | 长连接 / webhook | 文本、图片、语音、视频、文件、引用、主动推送 | 长连接、分片素材、主动推送、视频/引用/aeskey、模板卡片事件 | 流式回复、模板卡片发送、入站媒体解密便捷接口 |
| Terminal | stdin | 文本 | — | — |

## 说明

- “已补齐”只表示 v2 有对应代码路径与测试；平台 UI 能力（按钮、卡片、Embed）需要先扩展
  `effect.Message`，不在本轮范围。
- 剩余的“大项”主要是平台专属 UI 与管理 API：QQ Markdown/按钮/ARK、Discord Embeds/Buttons/Modal/Ephemeral、企业微信模板卡片/流式回复；这些都需要先扩展 `effect.Message` 或增加平台可选接口。
- 平台专属管理 API（群文件、OCR、历史消息、语音频道等）未纳入适配器；需要时按账号需求以可选接口增量添加。
