# v2 常见问题（FAQ）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

## 部署

### 如何启动 v2？

```bash
cp config.example.yaml config.v2.yaml
go run ./cmd/remilia --config=config.v2.yaml --check
go run ./cmd/remilia --config=config.v2.yaml
```

完整步骤见 [v2 快速开始](v2/getting-started.md)。

### 配置文件在哪？

默认 `config.v2.yaml`；完整示例是仓库根目录的 `config.example.yaml`。v1 的 `config.yaml`/`cmd/bot/config.default.yaml` 不适用于 v2。

### 为什么 `--check` 报 unknown field？

v2 使用严格字段校验；v1 的 `bot/log/retry/middleware/dead_letter/engine/tracing/pprof/api` 都不在 v2 schema 里。按 `--check` 的报错删掉/改写字段，参考 [v2 配置](02-user-guides/CONFIGURATION_QUICKREF.md)。`--check` 同时会按插件的 `ConfigSchema` 校验 `plugins.<name>`（未知键、类型不符、必填缺失都会报错）。

### 支持哪些平台？

OneBot（reverse/forward/http_post）、Telegram（polling/webhook）、Milky、Satori（WS/webhook）、Discord（gateway/interactions）、QQ 官方（webhook/WS gateway）、企业微信（长连接/webhook）、Terminal。能力声明与生成矩阵见 [平台能力](02-user-guides/PLATFORM_CAPABILITIES.md) 与 [44 — 能力矩阵](notes/44-capability-matrix.md)。

### 多账号怎么配？

`accounts[]` 里每个账号一个 `AccountRef` + 平台块 + 独立 `spool_dir`/`outbox_dir`/`state_dir`。同一账号不能让 v1/v2 同时消费。

### 数据目录可以放 v1 的 `data/` 吗？

不可以。v2 使用 `data/v2/...`（或你显式配置的目录）；与 v1 的 `data/` 混用会导致格式/锁/回滚问题。

### HA 需要什么？

跨机 HA：严格 lease（etcd 或 K8s）+ Redis spool + Redis outbox；单机多进程用 file lease。`file` outbox 仍有跨机丢失/重复窗口。计划内滚动升级用 [账号 drain](04-operations/DRAIN.md)。

## 权限与插件

### 为什么群管理员不能执行 `/perm`？

群主/群管理员只获得当前会话的 `chat-admin`，可执行 moderation/welcome/filter 等会话命令；账号级命令（permission、messagelog、auditlog、ACL、broadcast、jobs、subscription、pluginctl、admin、logs、updater）需要配置的 owner/admin 或 `/perm grant`；裸 `/logs [n]` 只能查看当前账号作用域日志，不能读取其他账号或进程全局日志。自定义角色/等级用 `plugins.permission.roles` 或 `/perm role define|assign` 管理。

### 如何启用/禁用插件？

`plugins.<name>.enabled: false` 禁用；运行期用 `/admin disable|enable|reload` 或 `/plugin off|on`（按会话）、`/plugin unload`（账号级）。插件键是 manifest 名，不是目录名（例如 `i18n`，不是 `lang`）。

### 有哪些内置插件？

当前 **30 个** builtin 插件，见 [v2 内置插件](v2/builtin-plugins.md)。以 `builtin/` 和 `/help` 为准。

### 支持 WASM / AI / Dashboard 吗？

- WASM：已实现 `plugin/wasm`（wazero 沙箱、JSON ABI、`external_plugins` 配置）；外部插件可用 `plugin.lock` + ed25519 签名与 `plugins.trust` 做供应链校验，见 [WASM 运行时](06-plugins/WASM_RUNTIME.md) 与 [插件供应链](06-plugins/SUPPLY_CHAIN.md)。
- process：未实现，`source: process` 会被 Manifest 校验拒绝（`process runtime not implemented (use wasm)`）。
- AI/MCP/Knowledgebase：已实现（#188、#436、#437、#438）：`ai` 框架包 + `builtin/ai` 插件支持 OpenAI/Anthropic/echo provider、多模态引用与流式工具调用、MCP Streamable HTTP/旧版 SSE/stdio（分页、`tools/list_changed` 原子刷新、有界重连与子进程清理）、state/filestore 关键词/混合知识库与 opt-in 消息历史；技能/待办/计划/审批等 v1 能力尚未移植，见 [AI、MCP 与知识库运维](04-operations/AI.md)。
- 写 API/Dashboard：admin 保留只读视图，并提供 RBAC（viewer/operator/owner）运维写端点、`Idempotency-Key`、审计与 `/api/v1/logs`，见 [写 API 与 RBAC](02-user-guides/WRITE_API.md)。Dashboard/Desktop/Android GUI 不交付，采用 headless-first 决策（见 WRITE_API）；持久化配置写入已由 owner-only `PUT /api/v1/config` 提供（校验 schema/插件、原子持久化并保留 `<config>.bak`、失败回滚、返回已热加载段与 `restart_required`、密钥脱敏，#452），既有 `POST /api/v1/config/reload` 继续应用 `logging.*` 热加载子集。
- 热加载与可观测性：`logging.*` 支持热加载（[配置热加载](02-user-guides/CONFIG_RELOAD.md)）；OpenTelemetry tracing、受保护 pprof 与 coredump hook 已实现（[可观测性](02-user-guides/OBSERVABILITY.md)），`observability.*` 修改需重启。

## 运维

### 如何看健康/指标？

配置 `admin.listen` 后访问 `/healthz`、`/readyz`、`/api/v1/accounts|leases|shards`、`/metrics`；非回环监听必须至少配置一条 `admin.tokens` 命名规则。`/readyz` 会检查持有账号的 source/适配器健康与跨 scope 依赖 stale。见 [v2 管理 API](02-user-guides/API_SERVER.md) 与 [运维与故障排查](02-user-guides/V2_TROUBLESHOOTING.md)。

### 启动前如何自检？

`remilia --check` 校验配置；`remilia doctor [--json] [--online] [--account]` 额外检查目录、后端、凭据、插件与时钟偏差，见 [启动前自检](02-user-guides/DOCTOR.md)。

### DLQ 怎么处理？

Redis outbox 的重试耗尽效果在 `{a:<tenant>/<platform>/<account>}:ob:dlq`；用 `remilia-dlq --list` / `--requeue=<stream-id>` 人工处理。handler 失败在 `dlq.enabled: true` 时写 `handler.jsonl`（默认 `data/v2/<tenant>/<platform>/<account>/dlq/handler.jsonl`，可用 `dlq.dir` 覆盖）；用 `remilia dlq handlers list` 脱敏检查、`remilia dlq handlers redrive` 在停机/租约保护下重投，见 [Handler DLQ](04-operations/DLQ.md)。存储健康用 `remilia storage inspect` 只读诊断、`--repair` 离线安全修复，见 [存储检查与修复](04-operations/STORAGE.md)；密钥轮换用 `remilia state reencrypt`，见 [密钥轮换](04-operations/SECRETS.md)。

### 为什么回复重复？

v2 是 at-least-once；崩溃窗口可能重放。`DedupKey` 是入口去重依据；Redis outbox 的 `sent:` 去重抑制“已发送但 commit 丢失”的重放，但 `Send→Mark` 之间崩溃仍可能重复。

### 如何迁移 v1 账号？

见 [v1 → v2 迁移](02-user-guides/V2_MIGRATION.md)（messagelog 历史导入细节见其 6.1 节与 `CHANGELOG.md` #453）。当前已支持 ACL 白名单/黑名单/disabled 模式、自定义角色与等级、messagelog 查询/统计/保留、auditlog 结构化查询、moderation 警告/清理、welcome/farewell 全局与会话覆盖、scheduler cron 与 job 重试/链式任务、类型化命令参数、插件 ConfigSchema/事件总线、WASM 与信任策略、AI/MCP/知识库等；v1 messagelog 历史已支持由 `remilia-import -types messagelog` 幂等导入 v2 JSONL/SQLite（#453），保留时间戳、chat/user/event ID、text、`direction`（出站历史保留 `direction=out`）与附件元数据，v1 的 request/reply 链、撤回/编辑墓碑、出站发送状态与 mentions 无法由 v2 record schema 表达而在报告中显式列出（不中止有效记录），在线出站捕获仍不在范围内。仍需注意的限制：v1 外部权限 Provider 未移植；process 插件运行时未实现；Dashboard/GUI 不交付，配置管理使用 owner-only `PUT /api/v1/config`/`POST /api/v1/config/reload` 与脚本化流程（headless 决策见 [写 API](02-user-guides/WRITE_API.md)）；AI 部分 v1 能力未移植（见 [AI 运维](04-operations/AI.md)）。

## 已知限制

- 当前没有 v2 正式 tag（`remilia-v2.0.0` 发布前从源码运行）；发布流水线与 runbook 已就绪，见 [发布 runbook](04-operations/RELEASE_RUNBOOK.md)。
- 真实平台账号/HA 切换演练证据：见 [切换/回滚演练](02-user-guides/V2_CUTOVER_DRILL.md)（本地演练 PASS；真实账号/HA 演练待记录，#171）。
- v1 AI 功能的已知缺口、process 插件未实现、无 GUI 等见上文及 [V2_MIGRATION §6](02-user-guides/V2_MIGRATION.md)。
- 验收状态见 #243；文档状态见 #254。

## 其他

- 如何报告问题？提交 [GitHub Issue](https://github.com/KomeiDiSanXian/remilia/issues)，附 `--check`/`doctor`、平台、版本/commit 和日志。
