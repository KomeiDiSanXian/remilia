# v2 平台能力

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）
> 这是人工摘要；最终以 `transport.Capabilities()` 和适配器实现为准。长期由 #240 的 conformance 套件生成矩阵。

v2 的平台能力分两层：

1. **平台无关能力**：`transport.CapabilityReporter` 返回的 `transport.Capabilities`，以及 `transport.MediaUploader`/`MediaResolver`、`transport.Source`/`Codec`/`Sink`。
2. **可选管理接口**：`GroupManager`、`AutoModerator`、`GroupInfoProvider`、`UserInfoProvider`、`SessionNotifier`、`MessageHistoryProvider`、`TypingNotifier`。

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
| `Actions` | 位图：`CapSend`、`CapEdit`、`CapDelete`、`CapReact`、`CapTyping` |
| `MaxTextBytes` | 单条文本上限，0 表示未知 |
| `MaxMediaBytes` | 单个媒体上限 |
| `MediaUpload` | 是否支持上传媒体 |
| `MultiMedia` | 是否支持一条消息多个附件 |
| `Buttons` / `Embeds` | 是否支持按钮/富文本卡片 |
| `Ephemeral` | 是否支持仅调用者可见 |
| `Shardable` | 是否支持平台级 shard |
| `Passive` | 被动回复窗口（`MaxAge`/`MaxReplies`） |
| `AckDeadline` | 平台要求 ack 的截止时间（Discord 3s、企业微信 5s；对应 `transport.InteractionAcker`） |

## 平台摘要

| 平台 | 核心消息 | 编辑/撤回/回应 | 按钮/Embeds | 媒体上传 | 管理接口 |
|---|---|---|---|---|---|
| OneBot | 文本/图片/音频/视频/文件/@/@全体/引用 | 撤回 | 按钮降级、Embeds 文本 | ✅ 本地文件/URL | 群管理、群信息、用户资料、历史、主动推送 |
| Telegram | 文本/图片/音频/视频/文件/引用/投票入站 | 编辑/撤回/回应 | 按钮、Embeds 文本降级 | ✅ | 踢禁、用户资料/头像、输入中 |
| Milky | 文本/图片/音频/视频/文件/@/@全体/引用 | 撤回/回应 | 按钮降级、Embeds 文本 | ✅ | 群管理、群信息、用户资料、历史、主动推送 |
| Satori | 文本/图片/音频/视频/文件/@/@全体/引用 | 编辑/撤回/回应 | 按钮/Embeds | ✅ | 群管理、群信息、用户资料、历史、主动推送 |
| Discord | 文本/图片/音频/视频/文件/引用/@全体 | 编辑/撤回/回应 | Buttons/Embeds/Ephemeral | ✅ | 群管理、群信息、用户资料、历史、主动推送、输入中 |
| QQ 官方 | 文本/Markdown/ARK/图片/文件/引用 | 撤回/频道表情回应 | 按钮、Embeds 文本降级 | ✅ 分片（≤100MB）、素材库 | 群管理、群信息、用户资料 |
| 企业微信 | 文本/图片/语音/视频/文件/引用 | 引用（不能指定编辑/撤回） | 模板卡片按钮 | ✅ 仅长连接 | 主动推送；无群成员管理 |
| Terminal | 文本 | ❌ | ❌ | ❌ | ❌ |

> 说明：按钮/Embeds 在不支持的平台会降级为文本；`Ephemeral` 只在 Discord interaction followup 等路径生效。企业微信 URL 回调模式不支持媒体上传；QQ 官方的 Markdown/ARK、素材库与频道表情已由 #183 补齐，OneBot 合并转发/群文件在 #182，Milky/Satori 高级 API 在 #185，WeChat 流式在 #184。

## 能力探测建议

1. 不要假设平台支持某个动作；先查 `CapabilityReporter` 或类型断言。
2. 对 `ErrNotSupported` 做降级（文本/忽略），不要把它当成致命错误。
3. 媒体上传前检查 `MediaUpload`/`MaxMediaBytes`；需要主动拉取时检查 `MediaResolver`。
4. 分片/多 source 场景检查 `Shardable` 与 `Source.Shard()`。
5. 交互按钮用 `engine.Context.OnInteraction`/`interaction.AwaitChoice`，不要解析原始文本；
   `AckDeadline > 0` 的平台由 runtime 在业务处理前调用 `transport.InteractionAcker`。

## 相关

- [交互回调与按钮路由](../04-operations/INTERACTIONS.md)
- [transport/capabilities.go](https://github.com/KomeiDiSanXian/remilia/blob/master/transport/capabilities.go)
- [transport/management.go](https://github.com/KomeiDiSanXian/remilia/blob/master/transport/management.go)
- [v2 内置插件](../v2/builtin-plugins.md)
