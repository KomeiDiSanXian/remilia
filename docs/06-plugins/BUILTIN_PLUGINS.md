# 内置插件指南

> **状态：历史（v1）**。本文列出 `v1-archived` 的 v1 内置插件（30+），不适用于 `master`/v2。
> v2 插件清单见 [v2 内置插件](../v2/builtin-plugins.md)（当前 29 个）。

Remilia 内置了 30+ 插件（`builtin/`），大多已包含在 `bundle.All()` 默认插件集中，注册即可使用。
本文按功能分类介绍各内置插件的用途与使用方式。

> 应用级插件（updater / pic / sauce / welcome 等）见 [应用级插件指南](./APP_PLUGINS.md)。

## 🛡️ 内容安全

### antispam — 防刷屏/防轰炸

检测群消息突发（`user_burst` / `group_burst` 阈值），支持违规自动封禁（`ban_on_violation` + `ban_duration`）。
无聊天命令，作为**规则/中间件**使用：

```go
engine.On(string(platform.EventKindGroupMessage), spam.Rule()).Handle(myHandler)
```

### keywordfilter — 关键词过滤

拦截包含违规关键词的消息（可配置命中策略：静默丢弃/警告/撤回）。无聊天命令，以中间件形式挂载。

### moderation — 群管理

| 命令 | 说明 |
|------|------|
| `/clean` | 清理聊天记录 |
| `/kick` | 踢出成员 |
| `/mute` | 禁言成员 |
| `/warn` | 警告成员（累计触发自动处理） |
| `/warnings` | 查看警告记录 |

## ⚙️ 自动化

### autoresponder — 关键词自动回复

`/ar` 管理自动回复规则：设置关键词与回复内容，命中即自动回复。

### broadcast — 广播

向所有群组 / 指定用户批量发送消息。

### subscription — 订阅推送

多数据源订阅框架：按配置定时查询外部资源（如 RSS）并推送更新到目标会话。

### scheduler — 计划任务

支持固定间隔与 cron 表达式的定时任务，执行历史可查（配套 API：`/api/v1/scheduler/*`）。

### job — 后台作业

结构化后台作业系统：延迟执行、自动重试（指数退避）、失败指定重试、超时控制，作业可持久化。

### customcommands — 自定义命令

`/cc` 管理用户自定义命令：无需编写 Go 代码即可注册"关键词 → 回复"的自定义命令。

## 💬 用户互动

### cooldown — 命令冷却

为命令配置冷却时间，支持用户级/群级/全局维度（如 `/daily`、`/sign` 签到类命令防刷）。

### verifycode — 验证码授权

通过一次性验证码授予用户权限（支持角色授予、入群验证、自动过期），详见 [验证码系统](../02-user-guides/verification-code-system.md)。

### vevent — 虚拟事件注入

将自定义事件合成为 `platform.Event` 注入引擎，用于测试、演示和扩展开发（含 `/cmd`、`/hello`、`/ping` 示例命令）。

## 📊 管理与观测

### auditlog — 审计日志

记录命令调用、配置变更与权限操作，供合规审查（配套 API：`/api/v1/logs` 审计查询）。
提供结构化审计子命令（均需账号级 `admin` 权限）：

| 子命令 | 用途 |
|---|---|
| `/logs recent [数量]`、`/audit tail [数量]` | 最近 n 条审计记录 |
| `/logs search [user=][chat=][action=][kw=][since=][until=][limit=]` | 搜索审计记录 |
| `/logs user <用户ID> [数量]` | 查看某用户的操作记录 |
| `/logs action <类型> [数量]` | 按操作类型过滤 |
| `/logs stats [since=]` | 按用户/动作/会话统计 |
| `/logs export [limit=]` | 导出 JSONL 到插件数据目录 |

### logviewer — 当前账号日志查看

裸 `/logs [n]`（默认 50 行、最多 200 行）查看**当前账号作用域**内最近写入的日志尾部，
不会返回其他账号或进程全局日志。日志按账号隔离保存在共享的有界环形缓冲中，
写入环形缓冲前已按配置密钥值脱敏。

- 权限：需要账号级 `admin`；会话级 `chat-admin`（群主/群管理员）不能查看账号日志，
  权限不足时回复明确说明。
- 不依赖 `auditlog`；结构化审计查询请使用上面的 auditlog 子命令。
- 插件 reload / disable-enable 后仍使用同一账号作用域视图。
- 进程级日志流由管理 API 的 SSE 端点 `/api/v1/events?types=log`（viewer 及以上 token）
  提供，属于节点运维能力，不对账号级聊天命令开放。

### ratelimitui — 限流状态

`/rl` 查看综合 antispam 与 cooldown 的实时限流状态。

### pluginstore — 插件状态持久化

插件状态存取（保存/恢复/临时状态），供其他插件做状态持久化。

### i18n — 国际化

多语言文本查找与热更新支持，为插件提供 `ctx` 语言感知的消息翻译。

## 📨 消息通道

### sendqueue — 异步发送队列

异步消息发送队列，带全局桶限速，防止 API 超限；支持队列满时的降级策略。

### messagelog — 群消息历史

内存环形缓冲 + SQLite 持久化记录群聊（含 bot 出站消息），见 [应用级插件指南](./APP_PLUGINS.md)。

## 🧩 其他核心插件

## 📚 知识库检索

### knowledgebase — 本地文档知识库

从本地 Markdown 文档目录建立可检索的知识库：注册 `kb_search` / `kb_stats` 两个 AI 工具（LLM 按需调用），并提供 `/kb rebuild` / `/kb status` 管理命令（需 superadmin 角色）。

**默认关闭（opt-in）**——由部署者显式启用并配置数据源，框架不预置任何文档内容：

```yaml
plugins:
  knowledgebase:
    enabled: true                          # 显式启用
    source_dir: "docs"                     # 指向你自己的 Markdown 文档目录（相对工作目录）
    embedding_base_url: "http://127.0.0.1:8080/v1"  # 语义检索端点（OpenAI 兼容 /embeddings；空=仅关键词）
    embedding_model: "Qwen3-Embedding-0.6B-Q8_0.gguf"
    tool_description: "这里描述你的知识库包含什么内容，帮助 LLM 判断何时调用"  # 可选
```

索引分块后持久化到 SQLite（`data/db/knowledgebase.db`），启动时增量更新（按文件 hash 只重建变更），不阻塞启动；embedding 不可用时自动降级为关键词检索。

---

| 插件 | 说明 |
|------|------|
| `core/help` | `/help` 命令：按分类展示全部命令与插件信息 |
| `core/admin` | 管理命令集（插件热重载、状态查询等） |
| `core/permission` | RBAC 权限系统（角色/权限/分配），见 [权限系统架构](../03-architecture/permission-system.md) |
| `acl` | 黑白名单访问控制，见 [访问控制列表](../02-user-guides/access-control-list.md) |
| `dev/debug` | 调试工具集（`/debug event/ctx/matcher/runtime/commands/plugins/stats`） |
| `ping` | `/ping` 消息处理延迟检测 |
| `stats` | 用户行为统计（命令调用排行、活跃用户），可对接 AI 工具 |

---

*各插件的完整命令帮助可在机器人内使用 `/help` 查看；`bundle.All()` 为默认推荐组合。*
