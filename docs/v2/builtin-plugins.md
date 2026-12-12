# v2 内置插件清单

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

本文只列出 `master`/v2 的 `builtin/` 插件。v1 的 scheduler/job/cooldown/vevent/pluginstore/i18n/sendqueue/knowledgebase 等文档已归档，见 [v1 插件索引](../06-plugins/README.md)。

> 以 `builtin/` 源码和机器人内 `/help` 为准；本文是导航，不是 API 契约。

## 基础

| 插件 | 命令 | 说明 |
|---|---|---|
| `ping` | `/ping` | 连通性检查，回复 `pong` |
| `help` | `/help [command]` | 按分类列出命令/别名/权限/子命令 |
| `about` | `/about` | 版本与运行信息 |
| `permission` | `/perm grant\|revoke\|list\|whoami`；`/perm role list\|define\|delete\|assign\|revoke` | 账号级权限；owner/admin/trusted + 自定义角色/等级 + 授权 |
| `admin` | `/admin status\|plugins\|reload\|disable\|enable` | 运行期插件管理（需账号级 admin/owner） |
| `pluginctrl` | `/plugin list\|off\|on\|reload [name]` | 按会话启停插件 |

权限注意：群主/群管理员只获得 **chat-admin**（会话级），可以执行 moderation/welcome/filter 等会话命令；账号级命令（permission、messagelog、auditlog、ACL、broadcast、jobs、subscription、pluginctl、admin、logs）需要配置的 owner/admin 或显式授权。welcome/verifycode/keywordfilter/antispam/customcommands/autoresponder 的管理命令仍使用账号级 state，在 #172/#174 提供 per-chat state 前保持账号级 admin（#259）。自定义角色/等级用 `plugins.permission.roles` 或 `/perm role define|assign` 管理，模型见 [迁移手册](../02-user-guides/V2_MIGRATION.md#21-权限与角色模型)。

## 安全与管理

| 插件 | 命令 / 配置 | 说明 |
|---|---|---|
| `acl` | `/acl deny-user\|allow-user\|remove-user\|deny-chat\|allow-chat\|remove-chat\|clear-allow\|list` | 用户/会话黑白名单；`allow-chat` 首个条目启用白名单模式 |
| `antispam` | `/antispam on\|off\|status`；`limit`/`window`/`reply` | 高频发言检测 |
| `keywordfilter` | `/filter add\|del\|list\|on\|off`；`words`/`action` | 关键词过滤，可撤回或提示 |
| `moderation` | `/mute`、`/kick`、`/warn` | 群成员管理；目标用户解析支持 @ 与 ID |
| `verifycode` | `/verify on\|off\|status` | 入群验证码 |

## 自动化

| 插件 | 命令 / 配置 | 说明 |
|---|---|---|
| `customcommands` | `/cmd add\|del\|list`；`commands` | 自定义命令（无需写 Go） |
| `autoresponder` | `/auto add\|del\|list`；`rules` | 关键词自动回复 |
| `welcome` | `/welcome on\|off\|status\|set`；`message` | 入群欢迎，支持 `{user}`/`{chat}` 模板 |
| `broadcast` | `/broadcast <text>`；`groups_only`/`max_chats` | 向记录的会话批量发送 |
| `subscription` | `/sub list\|check [name]`；`feeds` | 定时拉取外部源（如 RSS）并推送 |
| `remind` | `/remind <duration> <text>`、`/remind list`、`/remind del <id>` | 一次性提醒 |
| `jobs` | `/job list\|run [name]` | 查看/手动触发后台作业 |
| `stats` | `/stats` | 日计数统计（每 30s 持久化） |

## 记录与运维

| 插件 | 命令 | 说明 |
|---|---|---|
| `auditlog` | `/audit tail [n]` | 审计事件追加到 JSONL |
| `logviewer` | `/logs [n]` | 查看进程日志尾部（内存缓冲） |
| `messagelog` | `/msglog tail [n]` | 消息记录追加到 JSONL |
| `lang`（manifest 名 `i18n`） | `/lang list\|set <locale>\|reset`；配置键 `plugins.i18n` | 用户语言偏好 |

## 其他

| 插件 | 命令 | 说明 |
|---|---|---|
| `dice` | `/r <NdM+K>` | 掷骰 |

## 不在 v2 当前范围内的 v1 插件

以下 v1 插件尚未移植或已由其他机制替代，相关文档只作历史参考：

- `cooldown` → 当前用 `middleware.Cooldown`（库能力），没有独立插件。
- `scheduler` / `job` → v2 有 `scheduler` 包与 `jobs` 插件，但 cron/重试/链路/状态仍在 #176。
- `ratelimitui` / `statistics` / `logviewer` 的 v1 子命令 → #175。
- `messagelog` 的历史查询/附件/保留 → #167。
- `auditlog` 的结构化查询 → #168。
- `verifycode` 的 v1 角色验证码 → #173（v2 当前是入群验证码）。
- `pluginstore`、`vevent`、`i18n` 插件、`sendqueue`、`knowledgebase`、`dev/debug` → 未移植或已由 v2 state/outbox/plugin 机制替代。

## 相关文档

- [v2 快速开始](getting-started.md)
- 插件 Manifest/Host 源码：`plugin/manifest.go`、`plugin/host.go`
- [v1 插件历史索引](../06-plugins/README.md)
