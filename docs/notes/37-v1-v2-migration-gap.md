# v1 → v2 迁移差距与工作分解

> **状态：当前**（v2 设计笔记：早期迁移快照，部分过时；适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
> **历史说明**：§1–2 的“仅 OneBot/仅内存 state/未执行权限”已被当前代码推翻；以 [40](40-v1-v2-parity-audit.md) 为准。
> 目标是把「v2 运行时骨架已完成」和「v1 真实 bot 能迁移」之间的差距拆成可执行工作项。
>
> **布局说明**：本文写作时 v2 还在 `v2/` 子目录；当前 `master` 已只保留 v2（根模块
> `github.com/KomeiDiSanXian/remilia/v2`），v1 冻结在 `v1-archived`。文中 `v2/...`
> 路径属于历史布局，实际命令以根目录为准（#139）。
>
> 相关文档：[34 缺陷审计](34-v2-defect-audit.md)、[35 接口决策](35-v2-interface-decisions.md)、[36 MVP 计划](36-v2-mvp-plan.md)、[迁移手册](../02-user-guides/V2_MIGRATION.md)。
>
> **2026-12 复核**：功能对齐与迁移包络见 [40 — v1/v2 功能对齐审计](40-v1-v2-parity-audit.md)；
> 性能结论见 [V1/V2 独立性能对照](../05-performance/V1_V2_PARITY_2026-12.md)。

## 0. 结论摘要

- v2 的**分布式运行时骨架**已经完成：event/effect、WAL/Redis spool、lease/fencing、outbox/DLQ、AccountRuntime/ChatRunner、plugin factory/scope、admin/metrics、HA 接管。
- v2 的**bot 功能层**仍接近空白：只有 OneBot 反向 WS + `ping`/最小 `permission`，没有命令定义/别名/参数/帮助、FSM、权限执行、持久化 State/Storage、scheduler/job、i18n、API/dashboard、AI。
- 因此：
  - **只有「OneBot + 极简命令」的账号**可以在补齐发布/运维后迁移；
  - **使用权限、FSM、状态存储、常见内置插件的真实账号**暂不具备迁移条件；
  - v1 插件**没有二进制/源码兼容层**，必须按 v2 Factory/Manifest 重写或做独立适配模块（不推荐作为主路径）。
- 建议采用**按账号灰度（strangler）**：先完成 OneBot 生产化 + 核心行为层 + 少量核心插件，迁移一个低风险账号；其余账号继续留在 v1，逐步扩量。
- 粗略工作量（单人、熟悉两套代码）：
  - 核心行为层（命令/上下文/权限/State/FSM/scheduler/plugin host）：**14–22 人周**；
  - 常见内置插件：**6–10 人周**；
  - 平台适配器：每个 **2–4 人周**（QQ 更高）；
  - 应用插件：**10–18 人周**；AI/MCP/KB：**10–20 人周**；
  - 发布/运维/切换演练：**1–2 人周**。

## 1. 现状判定

| 层 | v2 状态 | 说明 |
|---|---|---|
| 运行时/HA | ✅ 可用 | spool、lease、epoch、outbox、接管、admin/metrics、chaos 测试 |
| 传输 | ⚠️ 仅 OneBot 反向 WS | 只处理 message 事件、只发送 `send_group_msg`/`send_private_msg`；无 notice/request、edit/delete/react、forward/http、媒体上传 |
| Engine | ⚠️ 最小 | 精确首 token 匹配、全局 middleware；无别名/参数/子命令/帮助/权限/block/FSM |
| Plugin host | ⚠️ 骨架 | Factory/Manifest/Scope/Prepare/Activate/Leader 已有；无插件配置、Logger、reload/disable、事件总线 |
| State/Storage | ⚠️ 仅内存 | `state.Store` 只有 memory；dedup/sent 有 Redis 实现；无通用持久化 Store/SQLite/GORM |
| 权限 | ❌ 未执行 | `builtin/permission` 只是 user→permission 集合，未接入命令/引擎 |
| FSM | ❌ 缺失 | v1 的 `core/fsm` 未移植；多步对话/游戏依赖它 |
| Scheduler/Job | ❌ 缺失 | v1 cron/every/delayed job 未移植 |
| i18n | ❌ 缺失 | v1 locale bundle/模板未移植 |
| API/Dashboard | ⚠️ 只读 | v2 control 只有 accounts/leases/shards/health/metrics；v1 API/dashboard/desktop 不可用 |
| 发布/部署 | ❌ 仅 CI | GoReleaser、Docker、nightly、desktop/Android、k8s 均只面向 v1 |

## 2. 功能差距矩阵

### 2.1 平台适配

| 平台 | v1 模式/能力 | v2 | 迁移风险 |
|---|---|---|---|
| OneBot V11 | forward WS / reverse WS / http_post；message+notice+request；图片/文件/forward/撤回/群管理等 | 仅 reverse WS；仅 message + send | 中：notice/request 缺 receipt 合成、forward/http 模式缺、媒体/撤回缺 |
| Telegram | polling/webhook；edit/delete/react/typing/media | 无 | 低-中：polling offset 需与 spool commit 绑定 |
| Discord | gateway/interactions；edit/delete/react/typing/媒体/shard | 无 | 中：3s ack 与 durable 写入冲突，需 defer/ticket |
| Satori | ws/webhook；edit/delete/react/upload | 无 | 中低：`lastSN` 恢复游标、referrer ticket |
| Milky | WS+HTTP；撤回/反应/文件 | 无 | 低：结构接近 OneBot |
| QQ 官方 | webhook/ws；passive `msg_id/event_id/msg_seq`；富媒体/按钮/频道 | 无 | **高**：ticket、event_id 注册延迟、两步媒体、Ed25519 |
| 企业微信 | ws/webhook；`reply_req_id`/`response_url`；分片上传；单连接 | 无 | 中高：单连接必须绑定 lease，5s ack |
| Terminal | 本地 stdin/stdout | 无 | 低：可做调试适配器 |

**平台接口缺口（必须先补）**：Capabilities（动作/媒体/被动窗口/ack deadline）、Ticket/ReplyTo、媒体上传、Cursor 提交、MultiSource/分片、rate-limit typed error、health。否则先移植平台会二次返工。

### 2.2 核心引擎/上下文

| 能力 | v1 | v2 |
|---|---|---|
| 命令定义 | 别名、参数/flag、子命令、usage/help、权限、hidden、category、自定义 prefix | 无；仅 `OnCommand` 精确首 token，`/` 前缀硬编码剥离 |
| Matcher | priority、block/short-circuit、group enable/disable、temp matcher、reject handler、cost | 仅 priority/group；**所有匹配 matcher 都执行**，无 block |
| Middleware | 全局 + per-matcher/group；admission/dedup/ratelimit/resilience/telemetry/sender | 仅全局 `Use()` |
| Context | mentions、群角色、附件、parse command、权限、FSM、state、reply observer、平台事件 | 仅 `Get/Set`、`Reply`、`Emit`、Engine |
| FSM | `core/fsm` + router + session TTL/owner | 无 |
| 权限 | `core/permission` + ACL + `permcheck` + 命令权限 | 仅内存服务 |
| i18n | YAML bundle + 模板 + 用户 locale + reload | 无 |
| State | LevelDB/GORM/SQLite/JSON store | 仅内存 Store；无持久化 |
| Scheduler | cron/every/delayed/retry | 无 |
| DLQ | 事件/中间件/平台 DLQ | 仅 effect outbox DLQ |

### 2.3 插件

- v1：34 个 builtin descriptor（约 19.6k LOC，不含 AI/MCP/KB）、20 个 app 插件（约 40k LOC）、AI ~30k LOC。
- v2：`ping`、最小 `permission`。
- v1 插件使用 `eventctx.Context`、`platform` 类型、`ctx.Service`、`ConfigurablePlugin`、`StatefulPlugin`、`MatcherProvider`、ManagerWriter 等；v2 的 Factory/Manifest/Context **不兼容**，需要逐个移植。
- 插件配置：v1 是 `plugins:` map + 每插件 Config；v2 Manifest/Context 没有 Config，也没有 enable/disable/reload。这是所有真实插件迁移的前置。
- 约 24 个插件文件依赖 `builtin/ai/toolkit`（`ListTools/ListSkills`）；AI 后置时需先决定剥离还是移植 toolkit。

### 2.4 运维/发布

| 项 | v1 | v2 |
|---|---|---|
| Release | GoReleaser `cmd/bot`，多平台压缩包/校验/attestation | 仅 CI `go build`，**无 v2 产物** |
| Nightly/Docker | v1 nightly、`ghcr.io/.../remilia`、compose、k8s | 无 v2 镜像/nightly/manifest |
| 版本 | `version.go` + ldflags + `/health` | `version="dev"`，ldflags 未接入 |
| 健康检查 | `/health:9001` 503 when not running | `/healthz`/`/readyz`，但 `Ready` 未接线，且 admin 默认关闭 |
| 管理面安全 | `api_key`，空 key 仅 loopback | 空 token **完全跳过鉴权**，无 loopback/CORS |
| 配置 | `${ENV}` 展开、默认文件、严格校验、热重载 | 纯 `yaml.Unmarshal`，未知字段忽略、无 env、无热重载 |
| 数据目录 | `data/` 全局；SQLite/LevelDB/JSON | 每账号 spool/outbox + lease；默认相对 CWD，文档与示例不一致 |
| 可观测 | Prometheus + OTel + pprof + coredump + 日志文件/API | 仅 `remilia_v2_*`，无 Go/process 指标、tracing/pprof/log API |
| Dashboard/Desktop/Android | v1 API `:9002` + SPA + Tauri/Android | 无（headless） |
| 升级/回滚 | updater 插件 + 桌面 updater；文档手动 | 手动替换；无发布产物 |

### 2.5 配置/数据

- v1 `config.yaml`：`bot.*`（多平台）、`plugins:` map、`log/retry/middleware/dead_letter/engine/tracing/pprof/coredump/api`、`messagelog`。
- v2 `config.v2.yaml`：`version`、`node`、`accounts[]`、`ha`、`admin`；没有插件配置、日志、API/dashboard、tracing。
- v1 数据：`data/bot.db`（SQLite/GORM）、`data/*`（LevelDB/JSON：acl、antispam、autoresponder、customcommands、welcome、stats、ai_memory 等）。
- v2 数据：`data/{tenant}/{platform}/{account}/spool|outbox`、`data/lease`（file lease）；Redis spool/outbox/state。
- **没有迁移工具**；v2 首次启动是空状态。ACL/权限/欢迎词/自定义命令/统计等需要重新导入或重建。
- v1 与 v2 数据目录必须分离；v2 不能指向 v1 的 `data/`。

## 3. P0 阻塞项（迁移真实账号前必须完成）

| # | 工作 | 内容 | 验收 | 粗略 |
|---|---|---|---|---|
| P0-1 | 传输接口硬化 | Capabilities、Ticket/ReplyTo、媒体上传、Cursor commit、MultiSource、rate-limit、health | OneBot 之外至少 1 个平台按新接口落地；ticket/media 可测试 | 3–5d |
| P0-2 | 命令/上下文兼容层 | 命令定义/别名/参数/flag/子命令/help/prefix、matcher block/per-matcher middleware、Context 扩展 | v1 核心命令可 1:1 移植；双匹配/顺序有测试 | 4–6pw |
| P0-3 | 权限执行 | core/permission 模型、角色/通配符/ACL、命令/中间件统一鉴权、持久化 | 无权限用户无法执行受限命令；ACL 回归测试 | 1.5–2.5pw |
| P0-4 | 持久化 State/Storage | 通用 `state.Store` 持久实现（SQLite/Redis/PG）、每账号命名空间、插件/FSM 状态；v1 数据导入 | 重启不丢状态；ACL/冷却/欢迎词可持久化 | 2–4pw |
| P0-5 | Plugin host 补全 | 每插件 Config（schema/default/secret）、Logger、metadata/help、reload/disable、typed service | 插件可由配置启停/配置；help 可列出命令 | 2–3pw |
| P0-6 | FSM + Scheduler/Job + DLQ + i18n | 移植 FSM/router、cron/every/delayed、事件 DLQ、locale bundle | 多步对话、定时任务、失败事件可追踪 | 3–5pw |
| P0-7 | 发布/部署/安全 | v2 GoReleaser/nightly、独立镜像/压缩包、version ldflags、Docker/systemd/k8s、readyz、admin auth/loopback、env secrets | 从 release 产物可启动；探针正确；空 token 不暴露 | 1–2pw |
| P0-8 | 切换/回滚演练 | 配置/数据隔离、OneBot 切换步骤、回滚脚本、检查清单、演练 | 单账号 v1→v2→v1 演练通过；无同账号双跑 | 1–2pw |

> P0 合计约 15–25 人周，不含平台/插件/AI。

## 4. P1/P2/P3

| 优先级 | 内容 | 说明 | 粗略 |
|---|---|---|---|
| P1 | 常见内置插件 | acl、antispam、cooldown、keywordfilter、autoresponder、customcommands、welcome、moderation、verifycode、stats/statistics、auditlog/logviewer、broadcast、help/admin、storage、scheduler/job、i18n | 6–10pw；messagelog 另计 2–4pw |
| P1 | 平台适配 | 建议顺序：Telegram → OneBot 完整化 → Discord → Satori → Milky → QQ → WeChat → Terminal | 每个 2–4pw；QQ 8–12pw |
| P2 | 应用插件 | weather/websearch/anime/pic/sauce/bilibili/minecraft/genshin/starrail/iss/css/fortune/aimage/qqpanel/satutil/游戏/updater | 10–18pw |
| P2 | API/Dashboard/Desktop/Android | v2 写 API（plugins/config/fsm/scheduler/logs）、auth/RBAC、SPA/Tauri/Android 适配 | API 1–2pw；SPA 2–3pw；桌面/Android 另计 |
| P3 | AI/MCP/Knowledgebase | 依赖权限、存储、命令工具发现、消息历史；全量 10–20pw | 高耦合、高风险 |
| 不移植 | sendqueue、pluginstore、vevent/dev、broadcast 重写 | v2 outbox/sink 已覆盖；无生产 Stateful 使用；避免携带 v1 历史包袱 |

## 5. 推荐迁移策略与阶段

### 5.1 按账号灰度（strangler）

- 迁移单位是**账号**，不是进程；同一账号绝不允许 v1/v2 同时消费。
- 每个账号先确认「它用到的平台 + 插件 + 权限/FSM/存储」都在 v2 已移植清单内，再切换。
- 未满足的账号继续留在 v1；v2 只接管已就绪账号，逐步扩量。

### 5.2 阶段

| 阶段 | 范围 | 退出条件 |
|---|---|---|
| A. 最小生产试点 | OneBot 单账号 + 少量无状态命令；release 产物、配置/secrets、admin auth、readyz、切换/回滚演练 | 真实账号稳定运行 1–2 天；回滚演练成功 |
| B. 核心层 | P0-2..P0-6；迁移一个使用权限/存储/FSM/scheduler 的账号 | 核心插件 + 权限 + 持久化 + 定时任务回归通过 |
| C. 功能对齐 | P1 常见插件 + 平台适配（按实际账号需求） | 目标账号的 v1 插件集合全部有 v2 对应 |
| D. 扩展 | 应用插件、API/dashboard、AI/MCP/KB、HA 扩量 | 业务验收；HA 故障演练通过 |

## 6. 配置/数据/切换补充

### 6.1 配置映射

| v1 | v2 | 状态 |
|---|---|---|
| `bot.onebot` | `accounts[].onebot` | 部分（仅 reverse WS） |
| `bot.telegram/discord/...` | 无 | 待平台适配 |
| `plugins:` map | 无（P0-5） | 阻塞 |
| `log` | 无（stdlib log） | 缺失 |
| `api` | `admin.listen/token` | 只读，鉴权需修 |
| `tracing/pprof/coredump` | 无 | 缺失 |
| `retry/middleware/dead_letter/engine` | 部分硬编码 | 语义需对齐 |
| 环境变量 `${VAR}` | 无 | P0-7 |
| `version`/`ha`/`node` | v2 新增 | 已具备 |

### 6.2 数据

- 方案 A（推荐试点）：v2 空状态启动，ACL/权限/欢迎词等重新配置；v1 数据保持只读，便于回滚。
- 方案 B：为 ACL/permission/welcome/customcommands/scheduler 等写一次性 importer；需要先有持久化 State/Storage（P0-4）。
- 方案 C：保留 v1 数据为真相，v2 通过服务读取（不推荐，双写/一致性问题）。
- 任何方案都必须保证 v2 与 v1 的 `data/` 目录分离。

### 6.3 切换/回滚

1. 在 OneBot 侧准备独立的反向 WS 地址（v2 只支持 reverse WS）；确认 v1 不是 forward WS 独占。
2. 停 v1 intake（不是必须先停进程；至少断开该账号），等待在途消息/效果排空。
3. 启动 v2（release 产物），确认 `/healthz`、`/api/v1/accounts` 的 `owned/ready`、`spool.pending`。
4. 把 OneBot 反向 WS 指向 v2；发 `/ping` 验证。
5. 观察 1–2 天；异常时回滚：停 v2 → 确认 lease 释放 → OneBot 指回 v1 → 启动 v1。
6. 注意：OneBot 反向 WS 停服期间平台可能不重投；切换窗口要短。v2 是 at-least-once，重复回复窗口见运行手册。
7. `mode: node` HA 才需要 etcd/K8s + Redis spool/outbox；单账号试点可用 `standalone/process` + WAL/fileoutbox。

## 7. 发布/运维 P0 细节

- **GoReleaser**：新增 v2 build（`dir: v2` / `main: ./cmd/remilia`），独立产物名；`-X main.version`；nightly 同步；标签策略要先决定（`v*` 目前触发 v1 release，不能直接打 `v2.x`）。
- **镜像/部署**：独立 `remilia-v2` 镜像；新 Dockerfile/entrypoint（`-config config.v2.yaml`、8080/8090、数据卷、非 root）；systemd unit；k8s 需 lease RBAC、正确的探针/端口/卷；不要复用 v1 的 k8s manifests。
- **安全**：`admin.tokens` 为空时仅允许 loopback 或拒绝非 loopback 启动；支持 `${ENV}`/Secret；`/metrics` 鉴权与 Prometheus scrape 方案。
- **健康/版本**：`Ready` 接 `AccountManager`（租约/账号状态）；启动日志/health/metrics 输出版本；加 Go/process collectors。
- **日志/可观测**：至少保留 stderr 结构化日志 + health + metrics；tracing/pprof/coredump/log API 可后置但要写入已知限制。
- **Dashboard/Desktop/Android**：第一阶段 headless；v2 API 只读，无法支持 v1 dashboard/desktop 的管理功能。若要保留 GUI，需要先做 v2 写 API + 前端适配。

## 8. 已定决策（2026-12）

1. **不实现 v1 插件兼容层**：按 v2 Factory/Manifest/Context 重写/移植；v1 插件保持冻结，v2 不引入 v1 依赖。
2. **Dashboard/API 第一阶段 headless**：先做只读运维面；写 API + SPA 作为 MIG-11 后置。v1 dashboard/desktop/Android 继续服务 v1，不强行接 v2。
3. **AI 最后做**：先完成权限、持久化、命令工具发现、消息历史；在此之前使用 AI 的账号继续留在 v1。
4. **平台优先级**：Telegram → OneBot 完整化 → Discord → Satori → Milky → QQ 官方 → 企业微信 → Terminal；按真实账号分布可调整。
5. **数据迁移**：第一阶段空状态启动（v1 数据只读保留用于回滚）；MIG-4 完成后为 ACL/权限/欢迎词/自定义命令等提供一次性 importer。
6. **发布策略**：v2 使用独立产物名、独立镜像名（`remilia-v2`）、独立 tag 前缀/发布流程；避免现有 `v*` 流程把 v1 当 v2 发布。
7. **v1 冻结**：v1 后续迁到 `v1-archived` 分支，只做安全修复；新功能只进 v2。
8. **引擎语义**：v2 补齐 v1 的 block/short-circuit、per-matcher middleware、命令定义/别名/参数/help；默认行为按 v1 语义对齐，新增能力用显式 API。
9. **权限强制点**：命令分发/中间件统一鉴权，不再依赖插件自行调用 `permcheck`；插件仍可做二次校验。
10. **状态真相**：HA 模式以 Redis 为共享 State/Storage 后端；单机可用内存+文件快照过渡，但迁移账号要求持久化。

## 9. 风险与待跟踪

1. **v1 插件重写成本**：按插件逐个排期，优先真实账号用到的集合。
2. **Dashboard/API 范围**：headless 期间的运维依赖日志/health/metrics；需要提前确认值守方式。
3. **AI 迁移**：AI 与 v1 权限/存储/FSM/messagelog/平台强耦合，保持 v1 账号直到 v2 版本可用。
4. **平台优先级**：按实际账号分布调整；Telegram/Discord 的 ticket/ack 需求会反向推动传输接口设计。
5. **数据迁移**：importer 需要先有持久化 State/Storage（MIG-4）。
6. **发布节奏**：v2 独立版本/标签/镜像，避免 `v*` 误发 v1；需要更新 release workflow/CHANGELOG 策略。
7. **引擎语义**：补齐 block/per-matcher middleware 前，不开始大规模插件移植。

## 10. 建议的工作分解（issue/PR）

| 工作流 | 内容 | 依赖 |
|---|---|---|
| MIG-1 | 传输接口硬化 + OneBot 生产化 | 无 |
| MIG-2 | 命令/上下文/matcher 语义 | MIG-1 可并行 |
| MIG-3 | 权限/ACL 执行 | MIG-2 |
| MIG-4 | 持久化 State/Storage + 数据导入 | MIG-2 |
| MIG-5 | Plugin host 配置/日志/reload/help | MIG-2 |
| MIG-6 | FSM + Scheduler/Job + 事件 DLQ + i18n | MIG-2/MIG-4 |
| MIG-7 | 核心内置插件移植 | MIG-3..MIG-6 |
| MIG-8 | 平台适配器（按优先级） | MIG-1 |
| MIG-9 | 发布/部署/安全/可观测 | 无（可与 MIG-1 并行） |
| MIG-10 | 切换/回滚演练 + E2E/性能 | MIG-7/MIG-9 |
| MIG-11 | API/dashboard/desktop/Android | MIG-5/MIG-9 |
| MIG-12 | AI/MCP/KB | MIG-3/MIG-4/MIG-6 |

> 建议先把 MIG-1/MIG-2/MIG-9 作为第一阶段并行推进；MIG-3..MIG-6 完成后再开始真实账号迁移。

## 11. 最小可用迁移清单（checklist）

- [ ] v2 发布产物/镜像/版本可追溯
- [ ] 配置严格校验 + env/secret 注入 + 数据目录与 v1 隔离
- [ ] admin 鉴权/loopback + `/readyz` 反映账号/租约
- [ ] OneBot 反向 WS 生产化（notice/request、媒体/撤回至少按账号需求）
- [ ] 命令/权限/状态/FSM/scheduler 满足目标账号插件集
- [ ] 目标账号的 v1 插件均有 v2 对应或明确替代
- [ ] 切换/回滚演练通过，无双跑
- [ ] 观察指标/日志/告警就绪
- [ ] 回滚手册和责任人确认

## 12. 实施进度（2026-12，持续更新）

### 已完成

- **MIG-9 发布/运维**：v2 GoReleaser 产物（`remilia-v2` + `remilia-dlq`）、独立镜像 `ghcr.io/komeidisanxian/remilia-v2`、nightly/release 接入、systemd/compose 示例、版本注入、`/readyz` 真实就绪、admin 非回环地址强制 token、Go/process 指标、配置严格校验 + `${ENV}` 展开 + `-check`、govulncheck 漏洞修复。
- **MIG-2 命令/上下文**：`v2/command`（别名、引号参数、flag、子命令、usage/help）、matcher `Definition`/`Block`/per-matcher middleware/`OnDenied`、`Engine.Commands()`。
- **MIG-3 权限**：`builtin/permission` 接入引擎统一鉴权，支持 owners/admins/trusted、群角色、通配符/等级、持久化与 `/perm` 命令。
- **MIG-4 状态**：`state/filestore`、`state/sqlitestore`、`state/redisstore`、`state.Scoped` 账号隔离；配置支持 `state.backend`（含 sqlite）与 `account.state_dir`。
- **MIG-5 插件宿主（部分）**：per-plugin `Config`、`Logger`、`plugins.<name>.enabled`、FSM/Scheduler 注入；`help` 插件可读取命令元数据。
- **MIG-6 核心能力（部分）**：FSM 会话、账号级 scheduler、handler 死信日志（`dlq`）、Telegram 限流 `RetryAfter` 接入 outbox。
- **MIG-7 内置插件（第一批）**：`help`、`about`、`customcommands`、`autoresponder`、`welcome`。
- **MIG-8 平台（第一批）**：OneBot 反向 + 正向 WS（notice/request、撤回）、Telegram long polling、Milky WS+HTTP。
- **测试**：`go test -race -shuffle=on ./...` 全绿；新增命令/权限/状态/FSM/scheduler/Telegram/Milky/DLQ 单测。

### 未完成（按优先级）

1. **MIG-8 剩余平台**：Discord（gateway/interactions）、Satori、QQ 官方、企业微信；OneBot `http_post` 与媒体上传。
2. **MIG-4 数据导入**：ACL/权限/欢迎词/自定义命令/scheduler 的 v1 → v2 一次性 importer。
3. **MIG-5 运行期管理**：插件 reload/disable、admin 写 API（config/plugin/FSM/scheduler/logs）。
4. **MIG-6 i18n**：locale bundle、用户 locale、模板与热加载。
5. **MIG-7 其余内置插件**：acl、antispam、cooldown、keywordfilter、moderation、verifycode、stats/statistics、auditlog、messagelog 等。
6. **MIG-8 应用插件**：weather/websearch/anime/pic/sauce/bilibili/games/updater 等。
7. **MIG-11 Dashboard/Desktop/Android**：按决策继续后置。
8. **MIG-12 AI/MCP/KB**：按决策最后实现。
9. **平台接口硬化剩余项**：Capabilities、Ticket/Passive reply、媒体上传、Cursor 提交、多 Source 合并。

### 验收口径（当前）

- 可生产试点：OneBot/Telegram/Milky 单账号 + `ping`/`help`/`about`/权限/自定义命令/自动回复/欢迎/FSM/scheduler。
- 不建议迁移：依赖 Discord/Satori/QQ 官方/企业微信、ACL/messagelog/AI、Dashboard 的账号。
- 所有迁移必须遵守：同一账号不得 v1/v2 双跑；v2 数据目录与 v1 `data/` 分离。

### 追加（同批）

- **i18n**：`v2/i18n` bundle（目录加载、fallback、格式化）+ 用户 locale 持久化；已注入 `plugin.Context`。
- **middleware**：`middleware.Cooldown`（按 handler + 用户冷却，state 持久化）。

### 平台/插件第二批

- **平台**：新增 Satori（WS + HTTP，message/guild/member/reaction/interaction，send/edit/delete/react）与 Discord gateway（message/guild/member/reaction 事件，send/edit/delete/react）。
- **内置插件**：新增 `keywordfilter`（撤回/提示 + `/filter`）、`broadcast`（记录会话 + `/broadcast`，`Context.EmitTo` 跨会话发送）。
- 仍未覆盖：QQ 官方、企业微信；OneBot `http_post` 与媒体上传；Discord interactions 模式。

## 13. 2026-12 第二批进度（当前）

### 已完成

- **MIG-1 媒体**：OneBot/Telegram/Discord 本地文件；QQ 官方 `/files` 直传（≤5MB）与 `upload_prepare → 分片 PUT → upload_part_finish → merge` 分片上传（≤100MB）；企业微信长连接 `aibot_upload_media_init/chunk/finish`（512KB 分片，图片 10MB / 语音 2MB / 视频 10MB / 文件 20MB），webhook 模式明确不支持上传。
- **企业微信传输**：新增 ws 模式（默认推断：配置 `secret` 即 ws），支持订阅、30s 心跳、指数退避重连、被新连接踢下线后停止重连；`req_id` 作为回复授权，媒体先上传再发送；支持主动推送 `aibot_send_msg` 与入站视频/引用/aeskey。
- **平台模式补齐**：Telegram 增加 webhook 与音频/视频/语音/动画/贴纸入站、audio/video 出站、reply；Satori 增加 webhook、`at all`/emoji；Discord 增加 interactions 模式（Ed25519 + deferred）、音视频附件、@everyone；Milky 增加音频/视频、`upload_*_file`、群消息回应；OneBot 增加 `at all`/face、record/video 出站。对照见 [`39-v1-platform-parity.md`](39-v1-platform-parity.md)。
- **高级消息形态**：`effect.Message` 新增 Buttons/Embeds/Ephemeral；Discord、Telegram、QQ、Satori、企业微信已映射按钮/卡片；Telegram callback answer、Discord ephemeral followup 已接入。
- **管理接口**：新增 `transport.GroupManager`/`AutoModerator`/`GroupInfoProvider`/`UserInfoProvider`/`SessionNotifier`/`MessageHistoryProvider`/`TypingNotifier`；OneBot、Milky、Satori、Discord、QQ、Telegram、企业微信按能力实现；账号 Host 通过 `Services["platform"]` 注入适配器。
- **MIG-7 运维插件**：`pluginctrl`（`/plugin list|off|on|reload`，按会话持久化）与 `dice`；`admin reload/disable/enable` 已可用于运行期插件管理。
- **性能**：`engine.Process` 增加 per-event 解析缓存，400 命令场景从 O(N×parse) 降到约 6.5µs；v2 单命令热路径约 1.6µs / 20 allocs，未相对 v1 退化。详见 [`38-v1-v2-performance.md`](38-v1-v2-performance.md)。
- **MIG-10 本地演练**：`scripts/cutover-drill.ps1` + `docs/02-user-guides/V2_CUTOVER_DRILL.md`，覆盖 importer、v2 启动、`/ping`、异常退出重启、v1 数据只读隔离；2026-12-12 本地 PASS。

### 仍未完成

- MIG-10 真实平台账号切换/回滚：需要操作人持有测试账号并按清单记录证据。
- MIG-7 剩余运维/应用插件：`cooldown` 独立插件、`scheduler` 插件、`ratelimitui`，以及 weather/websearch/anime/pic/sauce/bilibili/games 等。
- MIG-11/MIG-12：Dashboard/Desktop/Android、AI/MCP/KB，按决策后置。
- 企业微信流式回复；QQ Markdown/ARK/素材库/频道表情；Discord Modal/语音/Threads；OneBot 合并转发发送/展开、引用附件、群文件/OCR；Telegram 投票/Ephemeral；Milky 群文件目录/合并转发；更细的平台专属管理 API。

