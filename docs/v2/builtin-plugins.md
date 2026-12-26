# v2 内置插件清单

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20）

本文列出 `master`/v2 的 `builtin/` 插件（共 **30** 个，按 `builtin/all` 的 `Factories()` 注册）。
以 `builtin/` 源码和机器人内 `/help` 为准；本文是导航，不是 API 契约。v1 插件文档已归档，见
[v1 插件索引](../06-plugins/README.md)。

## 基础与权限

| 插件（manifest 名） | 命令 | 配置/说明 | 源码 |
|---|---|---|---|
| `ping` | `/ping` | 连通性检查，回复 `pong` | [`builtin/ping`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/ping) |
| `help` | `/help [command]` | 按分类列出命令/别名/权限/子命令；同一命令在群聊/私聊重复注册时按 `Prefix+Name` 合并只展示一次（别名/权限等取并集）；`/help <command>` 渲染参数类型、默认值、可选值与示例，回复按 3000 字节分块 | [`builtin/help`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/help) |
| `about` | `/about` | 版本与运行信息：优先读取 Host 注入的 `plugin.VersionInfo`（发行版本/框架版本/提交/构建时间，与 `--version`/`/healthz`/`/metrics` 同源），缺失时回退 Go 构建信息/dev | [`builtin/about`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/about) |
| `permission` | `/perm grant\|revoke\|list\|whoami`、`/perm role list\|define\|delete\|assign\|revoke`、`/perm roles`、`/perm code create\|list\|revoke\|redeem` | `plugins.permission`：`owners`/`admins`/`trusted`、自定义 `roles`（list 或 map，含 `name`/`level`/`permissions`）；群主/群管理员只获得会话级 `chat-admin`；角色邀请码与入群验证码（`verifycode`）是两套独立机制；identity 启用时角色定义来源优先级为 config > shared > local（config 角色不被共享刷新覆盖/删除，shared-only 角色降级/删除立即同步并清理租户分配），`usr_` 主体授权/角色写入以共享存储为权威并 CAS 合并重试（冲突不丢更新、空集合才删除、失败/损坏回滚且保留原字节），邀请码兑换写入解析后的主体 | [`builtin/permission`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/permission) |
| `identity` | `/link`、`/link create\|redeem\|list\|unlink\|erase`、管理员 `/link bind <A> <B>` | opt-in：需 `identity.enabled: true`（节点级 `identity.*` 配置）；`/link` 关联码仅在私聊签发/兑换，默认 10m、单次使用；插件配置 `code_ttl`；详见 [IDENTITY.md](../04-operations/IDENTITY.md) | [`builtin/identity`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/identity) |
| `admin` | `/admin status\|plugins\|reload\|disable\|enable [plugin]` | 运行期插件管理（需账号级 admin/owner） | [`builtin/admin`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/admin) |
| `pluginctrl` | `/plugin list\|info\|off\|on\|reload\|unload [name]` | `off/on` 按会话启停（含冒号 chat ID 可持久化恢复），`unload` 账号级停用（等价 `/admin disable`），`reload` 重新 Setup/Activate；`permission`/`admin`/`pluginctrl` 为受保护核心插件，不能被 off/on/unload；`unload` 审计 `plugin.unload` 的 `state` 为 `unloaded`（成功）、`failed`（未卸载/失败）或 `unloaded_with_errors`（已停用但 teardown/清理报错），失败不写成功审计 | [`builtin/pluginctrl`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/pluginctrl) |

权限注意：群主/群管理员只获得 **chat-admin**（会话级），可执行 moderation/welcome/filter 等会话命令；
账号级命令（permission、messagelog、auditlog、ACL、broadcast、jobs、subscription、pluginctl、admin、
logs、updater）需要配置的 owner/admin 或显式授权。welcome/verifycode/keywordfilter/antispam/
customcommands/autoresponder 的管理命令仍使用账号级 state，因此保持账号级 admin（#259）。
自定义角色/等级用 `plugins.permission.roles` 或 `/perm role define|assign` 管理，模型见
[迁移手册](../02-user-guides/V2_MIGRATION.md) 的权限与角色模型。

## 安全与管理

| 插件（manifest 名） | 命令 / 配置 | 说明 | 源码 |
|---|---|---|---|
| `acl` | `/acl deny-user\|allow-user\|remove-user\|deny-chat\|allow-chat\|remove-chat\|clear-allow\|mode\|clear\|stats\|remark\|list [args]`；`deny_users`/`deny_chats`/`allow_chats` | 用户名单支持 `disabled`/`blacklist`/`whitelist` 三种模式；会话黑名单与仅允许会话独立生效；备注、统计、清空与 v1 白名单导入 | [`builtin/acl`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/acl) |
| `antispam` | `/antispam on\|off\|status`；`limit`/`window`/`reply` | 高频发言检测与提示/拦截 | [`builtin/antispam`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/antispam) |
| `keywordfilter` | `/filter add\|del\|list\|on\|off [word]`；`words`/`action`（`delete`\|`reply`）/`reply` | 关键词过滤，可撤回或提示；仅已授权 admin 的 `/filter` 管理命令绕过扫描，非管理员以 `/filter` 开头的消息仍按普通内容扫描过滤 | [`builtin/keywordfilter`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/keywordfilter) |
| `moderation` | `/mute <user\|@mention> [duration]`、`/kick <user\|@mention> [reason] [--ban]`、`/warn <user\|@mention> [reason]`、`/warnings [user\|@mention]`、`/clean <数量> [用户]`；`default_mute`/`max_mute` | 禁言/踢人/警告/查警告/清屏；警告持久化到 state；`--ban` 追加封禁动作；`/clean` 同时识别 `Caps.Mentions` 与 mention 段，无法解析的 mention 返回明确错误而不是按全体撤回 | [`builtin/moderation`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/moderation) |
| `verifycode` | `/verify on\|off\|status`；`enabled`/`timeout`/`max_attempts`/`action`（`mute`\|`kick`\|`none`）/`mute_duration` | 入群验证码（只验证“是不是新人本人”，不授予角色；角色邀请码用 `/perm code`）；门禁读取/损坏记录/持久化失败 fail closed（`verifycode.gate` 审计 + 结构化日志 + `gate_failures_total` 指标），达到上限先持久化 `Attempts` 再惩罚、成功后写入可选 `punished` 标记并 `DeleteIf` 条件删除，删除失败不虚报成功；`enabled=false` 或 `/verify off` 时门禁不读取状态直接放行，不产生尝试/惩罚/错误/指标/审计，`state.Get` 故障也不阻塞普通消息与 `/verify on\|off\|status`；`/verify off` 持久化关闭后按 `pending:` 快照用 `DeleteIf` 条件清理遗留挑战（配置关闭或清理遗留的挑战在关闭期间被忽略），`/verify on` 重新启用前再次条件清理且不误删并发替换的新挑战 | [`builtin/verifycode`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/verifycode) |
| `ratelimit` | `/rl status\|bans\|unban\|reset\|limit\|stats`；`per_minute`/`per_command`/`ban_after`/`ban_duration`/`warn`/`purge_interval` | 按用户/会话/命令的 1 分钟滑动窗口限速、自动封禁与持久化；仅已授权 admin 的 `/rl`/`/ratelimit` 管理命令绕过限速与封禁，非管理员使用该前缀仍计数/拦截/封禁；封禁/解封先持久化再更新内存顺序执行 | [`builtin/ratelimit`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/ratelimit) |

## 自动化

| 插件（manifest 名） | 命令 / 配置 | 说明 | 源码 |
|---|---|---|---|
| `customcommands` | `/cmd add\|remove\|list\|show\|cooldown`（别名 `/cc`、`/custom`）；`commands` | 自定义命令；支持别名、冷却、`{user}`/`{group}`/`{chat}`/`{time}`/`{date}`/`{datetime}` 变量；规则持久化在 state | [`builtin/customcommands`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/customcommands) |
| `autoresponder` | `/auto add [exact\|prefix\|regex\|contains] <pattern> => <回复> [--cooldown=30s] [--disabled]`、`remove\|list\|cooldown\|enable\|disable`；`rules` | 关键词自动回复；首条命中决定是否回复，冷却期间静默；规则持久化 | [`builtin/autoresponder`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/autoresponder) |
| `welcome` | `/welcome on\|off\|set <text>\|status\|global <on\|off\|set\|status> [text]`、`/farewell on\|off\|set <text>\|status\|global ...`；`enabled`/`message`/`farewell_enabled`/`farewell_message` | 成员加入/离开欢迎与告别；配置默认值 → 持久化全局覆盖 → 会话级覆盖；`{user}`/`{group}`/`{chat}` 纯文本模板 | [`builtin/welcome`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/welcome) |
| `broadcast` | `/broadcast <text>`；`groups_only`/`max_chats` | 向记录的活跃会话批量发送；持久化成功后才计入内存会话/`max_chats`，首次 `Put` 失败不占容量且下一条事件自动重试 | [`builtin/broadcast`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/broadcast) |
| `subscription` | `/sub list\|check [name]`；`feeds[]`（`name`/`url`/`chat_id`/`group`/`interval`/`initial`） | 定时拉取 HTTP 源，内容变化时推送到会话 | [`builtin/subscription`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/subscription) |
| `remind` | `/remind <duration> <text>`、`/remind list`、`/remind del <id>` | 持久化一次性提醒（scheduler + Emitter） | [`builtin/remind`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/remind) |
| `jobs` | `/job list\|status <id>\|run <id>\|cancel <id>\|history <id>`；`jobs: {}` | 账号级 scheduler 与 `job.Manager` 检查/运维（cron、重试、链式、持久化状态/历史、错过策略、cluster-singleton fencing；#431） | [`builtin/jobs`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/jobs) |
| `workflow` | `/workflow status\|report`；`version`、`dry_run`、`priority`、`dead_letter`、`limits`、`secrets`、`exposed_commands`、`machines`、`rules` | 有界声明式自动化规则（事件/命令/定时器/连接器触发器 → 条件/动作，schema 与模板白名单、dry-run/离线预览、审计/指标、`Descriptor.Reload` 原子热替换且失败保留旧规则）；见 [声明式工作流](../04-operations/WORKFLOW.md)（#440） | [`builtin/workflow`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/workflow) |



## 记录与运维

| 插件（manifest 名） | 命令 / 配置 | 说明 | 源码 |
|---|---|---|---|
| `auditlog` | `/audit tail [n]`、`/audit recent\|search\|user\|action\|stats\|export [...]`；`/logs recent\|search\|user\|action\|stats\|export\|help [...]`（需账号级 `admin`）；`backend`（`sqlite` 默认 \| `jsonl`）、`dir`、`path`、`retention_days`、`retention_interval` | 结构化审计记录与保留清理；记录命令/交互及 permission/ACL/plugin 等管理动作；SQLite 带索引，旧 JSONL 可自动识别；JSONL 清理失败不丢失追加句柄；裸 `/logs [n]` 由 `logviewer` 处理 | [`builtin/auditlog`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/auditlog) |
| `logviewer` | `/logs [n]`（默认 50、上限 200，需账号级 `admin`）；`logviewer: {}` | 查看当前账号作用域的最近日志尾部（按账号隔离的有界环形缓冲视图，写入前已脱敏；不返回其他账号/进程全局日志） | [`builtin/logviewer`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/logviewer) |
| `stats` | `/stats`；`stats: {}` | 按日统计消息量并持久化到账号 state（每 30s flush；`/stats` 需 `chat-admin`，账号 admin 看全局否则仅当前会话；启动读取/损坏记录报错且不覆盖原数据，#260/#547） | [`builtin/stats`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/stats) |
| `messagelog` | `/msglog tail [n]`、`/msglog query [chat=][user=][event=][kw=][since=][until=][limit=]`、`/msglog stats [since=][top=][words=1]`；`dir`、`backend`（`jsonl` 默认 \| `sqlite`）、`retention_days`、`retention_interval` | 入站消息归档（附件只存元数据，在线出站捕获不在范围内）；保留策略同时清理记录与附件；v1 messagelog 历史由 `remilia-import -types messagelog` 幂等导入 JSONL/SQLite（#453，保留时间/IDs/text/`direction=out`/附件元数据，request/reply 链、撤回墓碑、mentions 在报告中显式列出），详见 [迁移手册](../02-user-guides/V2_MIGRATION.md) | [`builtin/messagelog`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/messagelog) |
| `updater` | `/update check\|status\|apply\|rollback`；`repo`/`channel`/`api_base`/`allow_prerelease`/`allow_downgrade`/`checksum`/`attestation_command`/`data_dir`/`restart_args`/`boot_grace` | 从 GitHub Releases 检查、校验、分阶段替换二进制并在失败时回滚；需 admin 或 `updater.manage`；见 [UPDATER.md](../04-operations/UPDATER.md) | [`builtin/updater`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/updater) |
| `i18n`（目录 `lang`） | `/lang list\|set <locale>\|reset\|reload`；配置键 `plugins.i18n`（locale 目录/回退在顶层 `i18n.*`） | 用户语言偏好；`/lang reload` 需要 admin，重新读取 locale 文件，失败保留旧文案 | [`builtin/lang`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/lang) |

## AI 与知识库

| 插件（manifest 名） | 命令 / 配置 | 说明 | 源码 |
|---|---|---|---|
| `ai` | `/ai <提示词>`、`/ai reset\|undo\|retry\|stop\|summary`、`/ai status\|model <name>\|tools\|policy ...\|kb add\|kb query\|kb list\|kb delete\|kb reindex\|kb import\|kb stats\|kb scope list\|kb scope set <id> <json>\|kb scope delete <id>\|kb scope migrate [limit] [dry-run]`；`provider`（`echo`\|`openai`\|`anthropic`，留空禁用）、`base_url`、`api_key`、`model`、`timeout`、`max_tokens`、`history_limit`、`history_chats`、`session.*`（enabled/history_mode/history_limit/max_messages/retention_days/cleanup_interval/max_chats/allowed_models/cost_per_1k_tokens/default_budget_tokens/default_budget_cost/default_rate_limit/rate_window）、`system_prompt`、`max_tool_rounds`、`stream`、`retry.*`、`multimodal.*`、`fallback.*`、`tools.allowed`、`tools.permissions`、`tools.timeout`、`tools.max_concurrency`、`tools.approval.ttl`/`fallback`、`mcp.*`、`kb.*`（含 `kb.scope.default_visibility`） | OpenAI/Anthropic/echo 兼容 provider、工具权限（`ai.use`/`ai.tool.<server>.<tool>`）、MCP Streamable HTTP/旧版 SSE/stdio、state/filestore 关键词/混合知识库（确定性分块、嵌入提供方与 in-state 向量索引，向量不可用自动回退 BM25；#556 文档 scope/ACL、检索过滤、citation 溯源、管理员 scope 命令与增量迁移、无标签 scoped/denied 指标，默认 public 兼容）、按账号+会话的会话记忆与 `/ai reset\|undo\|retry\|stop\|summary`、每会话策略/模型白名单/预算/限速（原子预留、审计、指标、保留清理/擦除）、按会话 opt-in 历史；#435 插件工具提供者（`plugin.Context.AITools`，生命周期原子注册/移除）、显式 opt-in 命令工具（`Definition.Tool` 与 typed Arguments/Flags→JSON Schema，双层权限）、超时/并发/panic/移除安全错误/参数严格校验、敏感工具 interaction token 审批（单次/绑定用户会话/TTL，拒绝/过期/取消不执行且审计，非交互 fail closed）与仅名称/状态/脱敏错误的 `ai.tool` 审计（`kb_search` 追加脱敏 caller/scope/result/citation 元数据）；实现 `plugin.StatsProvider` 暴露知识库与会话指标；运维、配置、迁移与回滚见 [AI 运维](../04-operations/AI.md) | [`builtin/ai`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/ai) |

## 其他

| 插件（manifest 名） | 命令 / 配置 | 说明 | 源码 |
|---|---|---|---|
| `dice` | `/r <NdM+K>`；`dice: {}` | 掷骰 | [`builtin/dice`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/dice) |
| `interactions` | 无命令；无需配置 | 框架级按钮回调路由插件（#235）：注册 `KindInteraction` matcher，`Router` 按 token 校验会话/用户/TTL、单次消费并调用 handler；其他插件用 `OnInteraction`/`AwaitChoice` 时需启用，见 [INTERACTIONS.md](../04-operations/INTERACTIONS.md) | [`builtin/interactions`](https://github.com/KomeiDiSanXian/remilia/tree/master/builtin/interactions) |

## 与 v1 内置插件的对应关系

- `scheduler` / `job`：v2 有 `scheduler` 包（Every/After/Cron，支持 IANA 时区、可选秒、描述符、jitter、missed policy、持久化与 lease epoch fencing）与 `job.Manager`（超时、重试、退避、链式、有界持久历史/状态），由 `jobs` 插件暴露管理命令；配置与运维见 [持久化调度器与作业](../04-operations/SCHEDULER.md)。
- `cooldown`：由 `middleware.Cooldown` 提供库能力，没有独立插件；`customcommands`/`autoresponder` 也有按规则冷却。
- `ratelimit`：已实现（`/rl`）；`logviewer` 的检索能力由 `auditlog` 的 `/logs recent|search|user|action|stats|export` 提供，裸 `/logs [n]` 查看当前账号作用域日志尾部（不跨账号）。
- `messagelog`：已支持 JSONL/SQLite、查询、统计、附件元数据与保留；v1 messagelog 历史可通过 `remilia-import -types messagelog` 导入（#453）；在线出站记录仍不在范围内（v1 导入的历史出站记录保留 `direction=out`）。
- `auditlog`：已支持 SQLite/JSONL 结构化审计、查询、导出与保留。
- `verifycode`：v2 是入群验证码；v1 角色验证码由 `permission` 的 `/perm code create|list|revoke|redeem` 提供。
- `welcome`：已支持欢迎/告别、global 默认与会话级覆盖、`{user}`/`{group}`/`{chat}` 模板。
- `customcommands` / `autoresponder`：已支持变量、匹配模式、冷却、稳定 ID 与持久化；v1 规则可由各包的 `MapLegacy` 映射。
- `pluginstore`、`vevent`、`sendqueue`、`dev/debug`：未移植，分别由 v2 的插件 Host/Registry、state/outbox、pluginlint/doctor 等机制替代。
- `knowledgebase`：v2 替代是 `ai` 插件的 `kb`（state/filestore + 确定性分块/嵌入/混合检索，默认或嵌入不可用时回退关键词 BM25；v1 JSON 导入兼容），见 [AI 运维](../04-operations/AI.md)。

## 相关文档

- [v2 快速开始](getting-started.md)
- [v2 插件开发指南](plugin-development.md)
- [v2 命令系统](command-system.md)
- 插件 Manifest/Host 源码：`plugin/manifest.go`、`plugin/host.go`
- [v1 插件历史索引](../06-plugins/README.md)
