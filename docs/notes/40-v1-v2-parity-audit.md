# v1 → v2 迁移目标与功能对齐审计（2026-12）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
>
> **2026-12-18 更新**：v2 已补齐 ACL 白名单、自定义角色/等级、messagelog/auditlog 结构化查询、
> moderation 警告、welcome/farewell、cron/Job、类型化命令参数、插件 ConfigSchema/事件总线、
> WASM 与信任策略、AI/MCP/知识库、写 API/RBAC、配置热加载、tracing/pprof/coredump、
> replay/drain/QoS/egress/media/identity/interaction/doctor/updater 等能力。下方表格与缺口
> 已按当前代码更新；实现状态仍以源码与 [v2 架构总览](../v2/architecture.md) 为准。

> 审计对象：`master`（v2，module `github.com/KomeiDiSanXian/remilia/v2`）与
> `v1-archived`（tip `430789eb`）。结论以源码为准，不直接采信迁移文档。
> 性能部分：当前 HEAD 证据见 [POST_244_ENGINE_2026-12](../05-performance/POST_244_ENGINE_2026-12.md)
> 与 [FSM_STATE_2026-12](../05-performance/FSM_STATE_2026-12.md)；pre-#244 历史快照见
> [V1_V2_PARITY_2026-12](../05-performance/V1_V2_PARITY_2026-12.md) 与 pprof 报告。

## 0. 结论

1. **运行时/HA 目标已达成并超过 v1**：WAL/Redis spool、lease/fencing、file/Redis outbox + DLQ、
   AccountRuntime/AccountManager、drain/placement、admin/metrics、RBAC 写 API、审计与幂等、
   replay 与 doctor 均已落地，并有 chaos/接管/回放测试。
2. **“v1 真实 bot 可以整体迁移”的目标已覆盖常见账号**：8 平台常规消息、29 个 builtin 插件、
   权限/角色/ACL 白名单、状态后端、FSM、scheduler/job、i18n、消息/审计日志、AI/MCP/知识库、
   WASM 外部插件与供应链校验均已可用。
3. **仍需按账号评估的剩余限制**：
   - v1 AI 的部分高级能力（Anthropic provider、MCP stdio、技能/待办/计划/审批、多模态附件、
     部分 `/ai` 子命令）未移植；见 [AI 运维](../04-operations/AI.md)；
   - v1 外部权限 Provider 未移植；自定义角色/等级/授权与 importer 已覆盖常见场景；
   - v1 messagelog 历史由 `remilia-import -types messagelog` 导入 v2 JSONL/SQLite（#453）；request/reply 链、撤回/编辑墓碑、send_status 与 mentions 等 v1-only 字段在报告中显式列出；在线出站捕获仍不在 #167 范围内。
   - process 插件运行时未实现（`source: process` 被 Manifest 校验拒绝）；WASM 已实现；
   - Dashboard/Desktop/Android GUI 不交付（headless-first 决策）；配置管理由 owner-only
     `PUT /api/v1/config`（#452：原子持久化/备份/回滚/脱敏审计）与 `POST /api/v1/config/reload`
     （仅 `logging.*` 热加载子集）提供；
   - Telegram 投票/Ephemeral、Discord Modal/语音/Threads 等属于两代都缺的平台能力；
   - 真实平台账号/HA 切换演练证据尚未记录（#171）。
4. **性能**：当前 HEAD 的引擎与 FSM/state 复测见 05-performance 的 POST_244 与 FSM_STATE；
   pre-#244 结论（Context 复用/FSM 数字等）仅作历史参考，不再代表当前 HEAD。

## 1. 达成情况总表

| 层 | v2 状态 | 判定 |
|---|---|---|
| 运行时/HA | spool/lease/outbox/DLQ/ChatRunner/drain/placement/admin/metrics/接管 | ✅ 达成并超过 v1 |
| 传输 | 8 平台；QQ Markdown/ARK/素材库/频道回应、OneBot forward/群文件/OCR、Milky/Satori 高级 API、WeChat 流式与流式模型、交互 ACK | ✅ 主体与多数高级特性；两代都缺项见 §2 |
| Engine/命令 | 定义/别名/类型化参数与校验/flag/子命令/help/priority/Block/per-matcher middleware/OnDenied/临时 matcher/分组启停；账号级 engine 控制 API（commands/matchers/groups/global Block，#713） | ✅ 对齐 |
| 权限 | 统一 Authorizer；owner/admin/trusted/自定义角色/等级/grants/群角色/角色邀请码；群主/管理员仅 `chat-admin` | ✅ 对齐（无外部 Provider） |
| ACL | disabled/blacklist/whitelist 三种用户模式 + 会话黑白名单 + 备注/统计/清空 + v1 导入 | ✅ 对齐 |
| State | memory/file/sqlite/redis + Scoped + TTL/CAS + file `max_entries` | ✅ 对齐 |
| FSM | 持久化会话、TTL、退出、路由 matcher、会话缓存、世代 CAS、墓碑 | ✅ 对齐 |
| Scheduler/Job | Every/After/Cron、job.Manager 超时/重试/退避/链式/状态/历史、`/job` | ✅ 对齐 |
| i18n | bundle + 用户 locale + 模板（`TData`）+ 热重载 + `/lang` | ✅ 对齐 |
| Plugin host | Manifest/Descriptor/Registry/Scope/Host、ConfigSchema、OptionalDeps、Bus、Reload、Leader、WASM、信任策略 | ✅ 对齐 |
| 内置插件 | 29 个 builtin 插件 | ✅ 当前清单见 [v2 内置插件](../v2/builtin-plugins.md) |
| 消息历史 | messagelog JSONL/SQLite、`/msglog tail|query|stats`、附件元数据、保留；`remilia-import -types messagelog` | ✅ 已实现（v1 导入见 #453） |
| 审计 | auditlog SQLite/JSONL、结构化查询/导出/保留、管理动作审计 | ✅ 对齐 |
| moderation / welcome / ratelimit / 规则命令 | 警告/清理/kick --ban；欢迎/告别/global/会话覆盖；`/rl`；`/cmd`、`/auto` 变量/模式/冷却/持久化 | ✅ 对齐 |
| 可观测/配置 | Prometheus、OTel tracing、受保护 pprof、coredump、`logging.*` 热加载、doctor | ✅ 对齐 |
| 控制面 | 只读视图 + RBAC（viewer/operator/owner）写端点、账号级 engine 查询/分组与全局 Block 控制（#713）、持久化配置写入（#452）、幂等、审计、`/api/v1/logs`、headless GUI 决策 | ✅ 对齐；无 GUI |
| AI/MCP/KB | `ai` 框架包 + `builtin/ai`：OpenAI 兼容/echo、工具权限、MCP HTTP、state/filestore 关键词 KB、opt-in 历史、流式 | ✅ 新最小路径；v1 高级功能部分缺口 |
| 数据迁移 | permission/ACL/welcome/customcommands/autoresponder/messagelog + KB JSON Import | ✅ 单账号可迁移 |
| 发布/部署 | GoReleaser/Docker/systemd/版本双线/runbook；当前尚无 v2 正式 tag | ✅ 流水线就绪 |

## 2. 剩余缺口与限制

| 缺口 | v2 现状 / 替代方案 | 影响 |
|---|---|---|
| v1 AI 高级能力 | 已实现 OpenAI 兼容/echo、MCP Streamable HTTP、state/filestore 关键词 KB、opt-in 历史、工具权限与流式；Anthropic、MCP stdio、技能/待办/计划/审批、多模态、部分 `/ai` 子命令未移植（[AI 运维](../04-operations/AI.md)） | 依赖上述能力的账号需继续留在 v1 或改写 |
| 外部权限 Provider | 支持 owner/admin/trusted、自定义角色/等级、`/perm grant`、群角色与 importer；v1 Provider 未移植 | 依赖外部权限源的账号需映射到角色/授权 |
| process 插件运行时 | `source: process` 被 Manifest 校验拒绝（`process runtime not implemented (use wasm)`）；外部插件使用 `plugin/wasm`（wazero）+ `plugins.trust` | v1 进程插件需改写为 WASM 或原生插件 |
| GUI / 配置写入 | GUI 采用 headless-first 决策（不交付 Dashboard/Desktop/Android）；配置写入由 owner-only `PUT /api/v1/config` 提供（原子持久化/备份/回滚/重启报告，`logging.*` 热加载，[写 API](../02-user-guides/WRITE_API.md)） | GUI 依赖方按 WRITE_API 脚本化迁移；配置可用写 API 或脚本化管理 |
| 平台两代都缺 | Telegram 投票/Ephemeral、Discord Modal/语音/Threads、QQ 频道本地图片/文件（仅图片 URL）等 | 属平台限制，非 v1→v2 回归；见 [44 能力矩阵](44-capability-matrix.md) |
| 真实切换证据 | 本地进程级演练 PASS；真实平台账号/HA 演练待记录（#171） | 切换前需按 [V2_CUTOVER_DRILL](../02-user-guides/V2_CUTOVER_DRILL.md) 记录证据 |
| v1 过载控制/中间件热更新 | **明确不移植**（#719）：cost-class admission、Backpressure、AdaptiveRateLimiter、AdaptiveDegradation、`hotreload.Bridge` 与 ADR D-12 冲突；由账号 QoS/入口配额/per-chat admission/outbox 退避/DLQ、#710 超时/重试/熔断与重启生效配置替代，见 [V2 迁移手册 §6.2](../02-user-guides/V2_MIGRATION.md) | 迁移前按矩阵调整 `qos.*` 并移除 v1 中间件配置；没有隐式 CPU/内存自适应降级 |
| 发布 tag | 发布流水线与 runbook 已就绪；当前无 `remilia-v2.0.0` tag | 现阶段从源码运行 |

## 3. 需要特别说明的语义差异

1. **v2 `OnCommand` 不强制前缀**：`event.Command` 会去掉可选的 `/`，因此
   `OnCommand("ping")` 同时匹配 `/ping` 和 `ping`；v1 `OnCommand("/ping")` 只匹配带前缀形式。
2. **命令前缀**：`Definition.Prefix` 为空使用引擎默认 `/`；显式 `"-"` 表示无前缀（由
   `Matcher.Definition` 归一化为空前缀，与 `command.Parse` 的显式 prefix 语义一致）。
3. **FSM TTL**：v2 每次 `Save` 都刷新 TTL（滑窗），并带世代 CAS/墓碑语义；与 v1 默认按创建
   时间过期的行为可能不同。
4. **权限导入**：v1 `{resource, action}` 写成 `resource:action` 与 `resource:*`；v2 兼容
   `resource:*` 作为前缀通配，并支持 importer 展开内置角色/映射自定义角色。
5. **i18n 模板**：v2 `Bundle.T` 使用 fmt 风格，`Bundle.TData` 支持 `text/template` 模板
   （`{{.name}}`、upper/lower/default），并支持 `Bundle.Reload`。
6. **插件兼容**：v1 插件无二进制/源码兼容层，所有插件必须按 v2 Factory/Manifest 重写；
   外部插件可用 WASM ABI 与供应链签名。

## 4. 文档与代码一致性

- 当前 v2 文档（[v2 插件开发指南](../v2/plugin-development.md)、[v2 命令系统](../v2/command-system.md)、
  [v2 内置插件](../v2/builtin-plugins.md)、[v2 平台能力](../02-user-guides/PLATFORM_CAPABILITIES.md)、
  [写 API](../02-user-guides/WRITE_API.md)）以当前源码为准；v1 历史页面带 banner 并归档在
  「v1 历史文档」导航分组。
- WASM 运行时见 [WASM 运行时](../06-plugins/WASM_RUNTIME.md)；`source: process` 仍被明确拒绝。
- 性能当前证据见 [POST_244_ENGINE_2026-12](../05-performance/POST_244_ENGINE_2026-12.md) 与
  [FSM_STATE_2026-12](../05-performance/FSM_STATE_2026-12.md)。

## 5. 可迁移性判定（建议写入发布说明）

- **可直接试点**：OneBot/Telegram/Milky/Satori/Discord/QQ/WeChat/Terminal 常规账号；命令、权限/
  角色/ACL、常见管理插件、FSM、scheduler/job、sqlite/Redis state；不依赖 v1 外部权限 Provider、
  process 插件或未移植 AI 高级能力的账号。
- **需先确认**：使用 AI 高级能力的账号（先过 [AI 迁移闸门](../04-operations/AI.md)）、使用
  GUI 的运维流程（配置管理改用 owner-only 写 API/脚本，按
  [写 API](../02-user-guides/WRITE_API.md) headless 迁移）、依赖
  v1 进程插件的账号（改写为 WASM/原生插件）。
- **硬约束**：同一账号不得 v1/v2 双跑；v2 数据目录必须与 v1 `data/` 分离；v2 是 at-least-once，
  重复回复窗口需接受；真实账号切换前按 `V2_CUTOVER_DRILL.md` 记录证据。

## 7. 增强能力取舍决策（2026-12-27）

以下 v1 能力缺口经评估**不加入 v2 框架**（关闭为 not planned），理由与替代路径记录在此，避免反复重开同一对齐审计问题。它们不阻塞 v2.0 迁移：已实现的核心能力（账号级 engine 控制 API #713、Context 类型扩展/Clone #708、handler Timeout/Retry/CircuitBreaker #710）与运行期 QoS/outbox/DLQ/配置写入/doctor 覆盖实际运维需求。

| Issue | v1 能力 | 决策与理由 | v2 替代 / 迁移指引 |
|---|---|---|---|
| #706 | 声明式回调 FSM（`FSM{Events,OnEnter,OnExit}`、owner 会话路由） | **不加入**：v2 `fsm.Manager` 已提供账号作用域持久化会话、TTL、世代 CAS/墓碑和路由 matcher；`builtin/workflow` 提供声明式事件/命令/定时器规则引擎。恢复 v1 回调式 FSM 会引入第二套状态机语义、隐式回调副作用与重复存储，增加迁移/HA 风险 | 简单多步流程用 `fsm.Definition` handler 显式更新/保存；规则编排用 `plugins.workflow`；需要 v1 回调语义的账号改写为 handler 或 workflow 规则 |
| #707 | rule 级 regex 捕获、延迟 rule effect 会话、rule timeout/monitor、rule 级 cooldown | **不加入**：v2 `Rule` 保持纯同步 `func(*Context) bool`，延迟副作用/规则级 cooldown 与 handler 中间件（`middleware.Cooldown`/`Dedup`）、权限拒绝和 Context 生命周期存在隐藏耦合；regex 捕获可由 handler 在规则通过后读取 `event.Content` 处理。加入会话状态与超时隔离会显著复杂化热路径和 Context 复用安全 | 使用 `OnRegex` + handler 内正则捕获（需要时）；冷却/去重用 `middleware.Cooldown`/`Dedup`（覆盖完整 handler 匹配后的冷却语义）；规则超时/观测可在规则内使用 `Context` 与 #710 timeout hook，或拆成 handler 中间件；文档不再声称 rule API 与 v1 逐项等价 |
| #711 | OneBot/Milky 邀请处理、群名/名片/头衔、公告等专用管理接口 | **不加入**：v2 已有平台中立 `GroupManager`、`AutoModerator`、`GroupInfoProvider`、`UserInfoProvider`、`MessageHistoryProvider`、`MaterialManager`、`GroupFileManager`、`RoleManager`、`ProxyFetcher`、`TypingNotifier` 等可选接口；邀请审批、群设置/公告属于平台/业务策略差异大的低频操作，继续扩张 transport 公共接口会形成长期兼容负担 | 常用踢人/禁言/管理员/群信息/文件/角色使用现有 `transport.As[T]` 接口；特殊平台操作由原生适配器/插件通过 `Services["platform"]` 或 `transport.InternalCaller`（Satori 等已实现）扩展，平台不支持返回 `ErrNotSupported` |
| #715 | 可扩展健康检查树、HTTP API 探针注册与详细报告 | **不加入**：现有 `/healthz`（进程/配置热加载/媒体）、`/readyz`（账号 source/适配器就绪与依赖 stale）、`/api/v1/doctor`（12 类离线检查 + 插件 `DoctorChecks` 超时/panic 隔离）、`/api/v1/plugins/health`、`/api/v1/connectors` 与媒体健康已覆盖运维观测；再建通用 checker 树会重复 doctor/plugin 健康与超时隔离逻辑 | 业务探针/HTTP 检查用插件 `pctx.DoctorChecks` 注册（有界超时、panic 隔离、脱敏），账号/后端状态看 `/readyz` 与 `/api/v1/doctor`；详细指标用 Prometheus/插件健康 |
| #716 | handler/command Prometheus 计数/延迟、slow-handler 检测/告警、handler tracing 中间件 | **不加入内建实现**：v2 已有运行时聚合指标（handled/handler errors/effect/queue）、`engine.process` OTel span、插件自定义有界指标与 admin 路由；handler/command 标签在插件 ID 动态生成时存在高基数风险。通用 per-handler 观测应由应用/插件自行挂中间件实现，而不是框架固化标签契约 | 运行时处置用 `remilia_v2_events_*`、`remilia_v2_account_queue_age_seconds`、插件 `pctx.Metrics` 和 OTel `engine.process`；handler 级 slow/timeout 观测用 #710 `middleware.NewTimeout`/hook，必要时代码内包一层自定义 middleware |
| #717 | 适配器生命周期/断连/恢复与出站投递观察 hooks、消息 ID 结果回调 | **不加入**：v2 已有账号 `runtime.Health`（source 断开/重连/致命错误）、`/api/v1/connectors` 指标、outbox/egress 度量与 DLQ、OTel `effect.emit`/`outbox.send` span、插件 admin 路由与插件健康；增加同步/异步 observer 注册面会耦合 adapter/runtime/plugin 生命周期并带来阻塞/泄漏风险，且出站仍需遵守 at-least-once，不提供 exactly-once 发送结果 | 运维观测用 `/readyz`、`/api/v1/accounts`、connectors/outbox/DLQ 指标与 OTel span；业务需要消息 ID/送达状态时使用平台 adapter 提供的结果字段或平台 API/插件扩展，并接受 at-least-once 重复窗口 |
| #718 | pprof 自动周期采集、mutex/block 开关、stats/snapshot 端点、自适应 tracing 采样 | **不加入内建自动采集/自适应采样**：v2 已有受 owner/token/回环保护的按需 `/debug/pprof/`、coredump hook 与 OTLP/HTTP tracing。周期 profiling 更适合作为部署层 sidecar/collector 或临时开启；自适应采样会引入全局运行时负载耦合、非确定性采样决策与指标基数，固定比例 `ParentBased(TraceIDRatioBased)` 是 v2 有意的简化与确定性契约 | 持续 profiling 用外部工具/loopback 抓取 `/debug/pprof/` 或 sidecar；mutex/block 用运行时临时配置/GODEBUG 诊断；tracing 用 `observability.tracing.sample_ratio`（重启生效）并配合 collector 尾部采样。详见 [可观测性文档 §8](../02-user-guides/OBSERVABILITY.md) |
| #720 | 公开 Go 控制面 API 客户端 SDK（v1 `api/client`） | **暂不加入**：v2 控制面已提供稳定版本化 REST/SSE 契约文档、`remilia top --json`、`remilia drain`/`resume`/`drain-all` 与 `curl` 示例；在 v2.0 前为全部控制端点维护独立 Go SDK 会扩大公共 API 兼容面并跟随端点演进。按具体自动化需求再评估是否生成/发布 SDK | 自动化脚本按 [管理 API](../02-user-guides/API_SERVER.md) 与 [写 API](../02-user-guides/WRITE_API.md) 调用 REST，使用标准 HTTP 客户端；CLI 覆盖常用只读/运维动作；如后续有明确外部需求再以独立 issue 提供最小稳定子集 SDK |

决策影响：v1 使用上述能力的账号在迁移前按替代路径改写；仅依赖 v1 声明式 FSM 回调/特殊平台公告接口/规则级副作用的账号需要额外适配（不是数据丢失，状态可通过 fixture/导入和部署层验证）。`#719` 的过载控制/中间件热更新决策见 [V2 迁移手册 §6.2](../02-user-guides/V2_MIGRATION.md)。

## 8. 验证与复现

- 功能：`go test -count=1 ./...`；`go test -count=1 -race -shuffle=on -p 4 -timeout 300s ./...`；
  `go vet ./...`；`go run ./tools/pluginlint ./builtin/... ./plugin`。
- 配置/自检：`go run ./cmd/remilia --config=config.example.yaml --check`；`remilia doctor`。
- 性能：当前 HEAD 证据见 [POST_244_ENGINE_2026-12](../05-performance/POST_244_ENGINE_2026-12.md) 与
  [FSM_STATE_2026-12](../05-performance/FSM_STATE_2026-12.md)；基准文件已随 v2 提交，v1 侧同名
  基准可在 `v1-archived` 工作树复跑。
- 切换演练：`scripts/cutover-drill.ps1` + [V2_CUTOVER_DRILL](../02-user-guides/V2_CUTOVER_DRILL.md)；
  真实账号切换仍需操作人按清单记录证据。
