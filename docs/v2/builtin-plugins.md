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
| `identity` | `/link [create\|redeem\|list\|unlink\|erase]`；管理员 `bind` | 跨平台身份关联（opt-in，需 `identity.enabled`），见 [IDENTITY.md](../04-operations/IDENTITY.md) |
| `admin` | `/admin status\|plugins\|reload\|disable\|enable` | 运行期插件管理（需账号级 admin/owner） |
| `pluginctrl` | `/plugin list\|off\|on\|reload [name]` | 按会话启停插件 |

权限注意：群主/群管理员只获得 **chat-admin**（会话级），可以执行 moderation/welcome/filter 等会话命令；账号级命令（permission、messagelog、auditlog、ACL、broadcast、jobs、subscription、pluginctl、admin、logs、updater）需要配置的 owner/admin 或显式授权。welcome/verifycode/keywordfilter/antispam/customcommands/autoresponder 的管理命令仍使用账号级 state，在 #172/#174 提供 per-chat state 前保持账号级 admin（#259）。自定义角色/等级用 `plugins.permission.roles` 或 `/perm role define|assign` 管理，模型见 [迁移手册](../02-user-guides/V2_MIGRATION.md#21-权限与角色模型)。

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
| `updater` | `/update check\|status\|apply\|rollback` | 从 GitHub Releases 检查、校验并分阶段替换二进制；失败自动回滚 |
| `lang`（manifest 名 `i18n`） | `/lang list\|set <locale>\|reset`；配置键 `plugins.i18n` | 用户语言偏好 |

## AI 与知识库

| 插件 | 命令 / 配置 | 说明 |
|---|---|---|
| `ai` | `/ai <提示词>`、`/ai status\|model\|tools\|kb ...`；`provider`/`mcp.servers`/`kb` | 可选 OpenAI 兼容/echo provider；工具权限 `ai.use`/`ai.tool.<server>.<tool>`；知识库关键词检索；运维与迁移闸门见 [AI 运维](../04-operations/AI.md) |

## 其他

| 插件 | 命令 | 说明 |
|---|---|---|
| `dice` | `/r <NdM+K>` | 掷骰 |
| `interactions` | — | 按钮回调 token 路由（#235）；`KindInteraction` 在框架层按 token 校验会话/用户/TTL 并单次消费。其他插件用 `OnInteraction`/`AwaitChoice` 时启用，详见 [交互回调与按钮路由](../04-operations/INTERACTIONS.md) |

## 不在 v2 当前范围内的 v1 插件

以下 v1 插件尚未移植或已由其他机制替代，相关文档只作历史参考：

- `cooldown` → 当前用 `middleware.Cooldown`（库能力），没有独立插件。
- `scheduler` / `job` → v2 有 `scheduler` 包与 `jobs` 插件，但 cron/重试/链路/状态仍在 #176。
- `logviewer` 的 v1 子命令 → #175 已由 `auditlog`（`/logs search|user|action|stats`）与 `ratelimit`（`/rl`）覆盖；`/logs [n]` 仍查看进程日志。
- `messagelog` 的历史查询/附件/保留 → #167。
- `auditlog` 的结构化查询 → #168。
- `verifycode` 的 v1 角色验证码 → #173（v2 当前是入群验证码）。
- `pluginstore`、`vevent`、`i18n` 插件、`sendqueue`、`dev/debug` → 未移植或已由 v2 state/outbox/plugin 机制替代。
  `knowledgebase` 的 v2 替代是 `ai` 插件的 `kb`（state/filestore + 关键词检索），见
  [AI 运维](../04-operations/AI.md#7-知识库)。

## 相关文档

- [v2 快速开始](getting-started.md)
- 插件 Manifest/Host 源码：`plugin/manifest.go`、`plugin/host.go`
- [v1 插件历史索引](../06-plugins/README.md)

## 速率限制（#175）

`ratelimit`（命令 `/rl`，需账号级 admin）在命令、自动回复等 handler 之前执行 1 分钟滑动窗口限速；超限消息停止后续 matcher，累计违规达到阈值后自动封禁。

配置 `plugins.ratelimit`：

| 键 | 默认 | 说明 |
|---|---|---|
| `per_minute` | `30` | 每个用户在每个会话每分钟允许的消息数 |
| `per_command` | 空 | 命令名到每分钟上限的映射；`0` 表示关闭该命令的独立限额 |
| `ban_after` | `5` | 累计超限多少次后自动封禁；`0` 关闭自动封禁 |
| `ban_duration` | `10m` | 自动封禁时长；`0` 表示永久 |
| `warn` | `true` | 窗口内首次被拦截时回复一条提示 |
| `purge_interval` | `1m` | 过期封禁的后台清理周期 |

命令：

- `/rl status [user]`：封禁状态、全局限额、本会话窗口与命令窗口；
- `/rl bans`：当前封禁（含到期时间、原因、操作者、违规次数）；
- `/rl unban <user>`：解除封禁并写审计 `ratelimit.unban`；
- `/rl reset [user]`：清空窗口与违规计数并写审计 `ratelimit.reset`；
- `/rl limit <command> <n|off>`：查看或设置命令限额（持久化，审计 `ratelimit.limit`）；
- `/rl stats`：自启动以来的允许/拦截/自动封禁次数，并给出日志检索入口。

封禁与命令限额保存在 state 命名空间 `ratelimit`（`ban:<user>`、`limit:<command>` JSON），重启后由 Setup 载入，因此重启后的第一条消息就会拦截；过期封禁在消息检查时惰性删除，后台 ticker 也会周期清理，Close 时停止。`/rl` 命令本身始终放行（仍需 admin），避免管理员被自动封禁锁死。

封禁策略：每条被拦截的消息计一次违规，累计达到 `ban_after` 时自动封禁并清零计数；`warn` 在同一个窗口内只提示一次。`/rl stats` 的允许/拦截/封禁计数自插件本次启动起算，重启后归零；封禁与命令限额不受影响。

统计与日志检索不在本插件内重复实现：

- 消息统计：`/msglog stats [since=<...>] [top=<n>] [words=1]`（`messagelog`），按日/会话/用户聚合；词频完全从存储的历史文本重建，规则是 ASCII 单词转小写 + 中文相邻二字组，忽略单字 token 和内置少量中英文停用词；`top` 默认 10、最多 50。
- 日志检索：`/logs recent|search|user|action|stats`（`auditlog`），支持用户/动作/时间过滤。
