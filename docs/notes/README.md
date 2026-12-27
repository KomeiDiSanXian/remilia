# Remilia 框架架构笔记

> **状态：当前**（文档索引；适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
>
> **状态划分**：00–33 与附文是 **v1 设计史（历史，不适用于 `master`/v2）**；34–45 是 **v2 设计笔记（当前；其中历史快照见各行说明）**。
> v2 架构见 [v2 架构总览](../v2/architecture.md)；v2 文档首页见 [docs/README.md](../README.md)；版本模型见 [41](41-v2-versioning.md)。

> Remilia 基于 Go 1.27 构建。00–33 记录 v1 的设计演进；34–45 记录 v2 的运行时/迁移/版本设计。

## 笔记目录

| # | 状态 | 主题 | 核心内容 |
|---|---|---|---|
| 00 | 历史（v1） | [架构演进之路](00-evolution.md) | 从 ZeroBot 启蒙到通用框架的 8 个阶段演进，每个阶段的动机和决策 |
| 01 | 历史（v1） | [COW 无锁引擎](01-cow-engine.md) | `atomic.Value` + 不可变状态，读操作完全无锁，475K msg/s 吞吐 |
| 02 | 历史（v1） | [六路合并匹配器路由](02-six-way-merge-matcher.md) | commandIndex O(1) + 6 路排序 + TempManager 分片 |
| 03 | 历史（v1） | [插件系统 v2](03-plugin-system-v2.md) | 函数式描述符、依赖注入容器、蓝绿热重载、读写分离权限 |
| 04 | 历史（v1） | [中间件链与自适应能力](04-middleware-chain.md) | 洋葱模型、三级调用路径优化、自适应限流/熔断/降级 |
| 05 | 历史（v1） | [生命周期管理](05-lifecycle-management.md) | Component 接口、双层 Context、按序启动/逆序停止/回滚 |
| 06 | 历史（v1） | [多平台适配器体系](06-multi-platform-adapter.md) | Adapter 接口、能力声明、Registry 多平台管理 |
| 07 | 历史（v1） | [可观测性体系](07-observability.md) | Prometheus + OpenTelemetry + zerolog + HealthCheck + pprof |
| 08 | 历史（v1） | [命令系统](08-command-system.md) | 双索引 O(1) 路由 + Trie 前缀树补全 + 别名自动注册 |
| 09 | 历史（v1） | [配置管理与热更新](09-config-hotreload.md) | fsnotify 目录监听、防抖合并、Bridge 推模式中间件更新 |
| 10 | 历史（v1） | [基础设施工具包](10-infra-toolkit.md) | 20+ 独立包（并发原语、存储、图像、中文处理等） |
| 11 | 历史（v1） | [ZeroBot 基因溯源](11-zerobot-inspiration.md) | ZeroBot 架构对比、遗传基因图谱、关键分叉分析、逐组件深度对比 |
| 12 | 历史（v1） | [FSM 有限状态机](12-fsm-engine.md) | 声明式多步骤对话引擎、状态迁移、会话管理 |
| 13 | 历史（v1） | [Adaptive Router 自适应路由](13-adaptive-router.md) | 优先级驱动的策略路由层 |
| 14 | 历史（v1） | [WASM 插件沙箱](14-wasm-plugin.md) | wazero 运行时、ABI 约定、资源限流（v1 设计史；v2 当前实现见 `06-plugins/WASM_RUNTIME.md`） |
| 15 | 历史（v1） | [Per-Channel Engine](15-per-channel-engine.md) | **[v1.3.0 已归档]** 通道级引擎隔离（已被 Matcher.BlockForChannel 替代） |
| 16 | 历史（v1） | [PluginScope 资源追踪](16-plugin-scope.md) | Scope 级联清理、订阅自动取消、子 Scope 管理 |
| 17 | 历史（v1） | [依赖热重载与引用刷新](17-service-proxy.md) | ctx.Service 动态解析、OnDependencyReloaded 刷新引用 |
| 18 | 历史（v1） | [状态迁移](18-state-migration.md) | 版本化状态迁移管线、MigrateState 自动触发 |
| 19 | 历史（v1） | [三色标记法与依赖推断](19-three-color-dryrun.md) | DryRun 预跑 Setup 发现依赖、三色标记拓扑排序 |
| 20 | 历史（v1） | [Core 深度复查实录](20-core-review-lessons.md) | 2026-07 全量复查提炼的八个并发缺陷模式与契约方法论 |
| 21 | 历史（v1） | [OutboundDispatcher 出站调度](21-outbound-dispatcher.md) | 以会话为单位的 FIFO 调度、按需 worker、Future 集成 |
| 22 | 历史（v1） | [自适应执行](22-adaptive-execution.md) | ExecProfile p50 判定 + ExecPool 有界池 + 退出协议 |
| 23 | 历史（v1） | [Context 设计](23-context-design.md) | 双键扩展系统、Clone 语义、延迟副作用、Try* 能力探测 |
| 24 | 历史（v1） | [Bot 装配层](24-bot-assembly.md) | Bot/BotBuilder/BotManager、平台热替换、优雅关闭、健康检查树 |
| 25 | 历史（v1） | [RoutingStrategy 路由规划](25-routing-strategy.md) | 路由与执行分离、CandidatePlan 执行计划、MatcherIndex 插件化、Source Budget、快慢带惰性阶段 |
| 26 | 历史（v1） | [AI 插件分层](26-ai-layering.md) | Tool 语义过载与依赖倒置、Context/Capability/Action/Runtime 边界、Decision 层与 NeedAction 定义、分阶段归位 |
| 27 | 历史（v1） | [AI 插件冻结清单](27-ai-freeze-checklist.md) | 改前先锁行为：ToolSet/Execute 三态/Retrieval 指标/Prompt 前缀/策略闸门/运行时语义的现状契约；**§D2/D3/D5 已由 [33](33-ai-context-channels.md) 取代**，A/B/C/E/F/G 组继续有效（历史） |
| 28 | 历史（v1） | [AI 插件分层重构执行进度](28-ai-layering-progress.md) | 重构执行记录：对照基线、工作流状态、遗留问题与下一步；工作流 1–8 与冻结用例均已收口 |
| 29 | 历史（v1） | [AI 插件包边界](29-ai-package-boundaries.md) | 分包边界与收口记录：子包职责与依赖方向、方法归位与精简判据、代码组织收口与生产不可达导出名裁决 |
| 30 | 历史（v1） | [AI 插件接入 MCP 的架构评审](30-ai-mcp-architecture.md) | MCP 接入暴露的九个架构问题与总体结论、M0–M4 分期 |
| 31 | 历史（v1） | [通用 Agent 架构设计](31-ai-agent.md) | 任务中心的 Agent 架构提案与评审补充（§17）：Task/Plan/Step、能力/执行/策略/产物运行时、修订后的实施路线与风险清单 |
| 32 | 历史（v1） | [出站 HTTP 策略](32-outbound-policy.md) | `infra/outbound` 的信任分层（Untrusted/TrustedOrigin/OperatorEndpoint）、拨号兜底与可观测性，以及平台自声明媒体源的约定 |
| 33 | 历史（v1） | [AI 上下文通道](33-ai-context-channels.md) | 新一轮迭代：按"可回放性"分 Persistent/Ephemeral 两道、只追加的历史形状、按端点身份的探测式厂商适配、窗口裁剪收敛到回合边界 |
| 34 | 当前（v2；v1 基线审计） | [v2 缺陷审计](34-v2-defect-audit.md) | 面向同账号多实例 / 多账号多实例的 50 条结构性缺陷、三个缺失层（投递语义/状态所有权/控制面）、MVP 范围与验收矩阵 |
| 35 | 当前（v2 ADR） | [v2 接口决策（ADR）](35-v2-interface-decisions.md) | A1 拓扑、两阶段入站与 spool、HA 配置矩阵、事件/效果契约、Scope 模型 C、原生插件契约、被动回复策略 |
| 36 | 当前（v2 历史计划） | [v2 MVP 实施计划](36-v2-mvp-plan.md) | M0–M5 里程碑、`v2/` 代码布局、配置草案、测试矩阵、灰度/回滚、首批 PR 与人力估算（pre-promotion 历史快照） |
| 37 | 当前（v2 早期快照） | [v1 → v2 迁移差距](37-v1-v2-migration-gap.md) | 平台/引擎/插件/状态/发布/切换的差距矩阵、P0–P3 工作分解、已定决策与实施进度（早期快照，部分过时） |
| 38 | 当前（v2 历史性能稿） | [v1/v2 性能](38-v1-v2-performance.md) | 独立性能对照的结论摘要（历史稿，已被 05-performance 取代） |
| 39 | 当前（v2 平台对照） | [v1 平台对照](39-v1-platform-parity.md) | v1 各平台能力与 v2 现状的手工对照表；生成矩阵见 44 |
| 40 | 当前（v2 功能对齐审计） | [v1/v2 功能对齐审计](40-v1-v2-parity-audit.md) | 迁移包络、缺口、语义差异与剩余限制（2026-12-18 更新） |
| 41 | 当前（v2 版本模型） | [v2 版本模型与发布线](41-v2-versioning.md) | framework / distribution / plugin 三条版本线、tag 与兼容规则 |
| 42 | 当前（v2 回放） | [v2 历史回放与影子执行](42-v2-replay.md) | spool 历史读取、离线 replay wiring、报告与基线 diff（#231） |
| 43 | 当前（v2 流式） | [出站流式消息模型](43-outbound-streaming.md) | `effect.Message.Stream`、企业微信长连接流式与 `Capabilities.Stream`（#184） |
| 44 | 当前（v2 生成矩阵） | [适配器能力矩阵](44-capability-matrix.md) | 由 `cmd/transport-matrix` 从 `transport/conformance` 生成的逐模式能力位/接口/缺口（#240） |
| 45 | 当前（v2 drain/placement） | [v2 账号 drain、placement 与 handover](45-v2-drain-placement.md) | 计划内 handover 顺序、lease 释放/fencing、outbox idle、重复窗口、放置策略与指标（#236） |
| 46 | 当前（v2 QQ 官方对照） | [QQ 官方 API 重新整理与覆盖对照](46-qq-official-api-coverage.md) | QQ 官方 api-v2 文档重组、v2 `transport/qq` 实现/测试映射与剩余缺口（2026-12，#823–#830） |
| 附 | 历史（v1） | [Handle 方法设计分析](HANDLE_METHOD_DESIGN_ANALYSIS.md) | 终结点 API 的取舍讨论（由 03-architecture 移入的内部设计文档） |
| 附 | 历史（v1） | [OutboundDispatcher 实现方案](OUTBOUND_DISPATCHER_PLAN.md) | 出站调度层的设计方案存档（v1 已实现，配套 21） |
| 附 | 历史（v1） | [Trie 前缀树](trie.md) | 命令补全的前缀树实现细节（08 的配套深潜） |

## 架构思路（v1 历史摘要）

> 以下内容仅概括 00–33 的 v1 设计史，**不代表当前 v2**。v2 的包地图、事件路径、
> HA/租约、state、插件宿主、qos/media/egress/interaction/identity/observability/doctor/ai/wasm
> 与失败语义见 [v2 架构总览](../v2/architecture.md)；当前迁移状态见 [40](40-v1-v2-parity-audit.md)。

00–33 记录了 v1 时代的 COW 无锁引擎、`platform.Adapter`、函数式 `plugin.Descriptor` + DI
Container + EventBus、`infra/` 工具包、lifecycle 三阶段、GORM + SQLite 存储等设计。这些路径与
组件在 v2 中已被 `event`/`effect`/`spool`/`lease`/`state`/`runtime`/`transport`/`plugin`/
`control` 等新包取代，不应作为当前实现参考；v1 原文保留在 `v1-archived` 与各历史笔记中。

## 如何阅读

- **研究 v1 历史**：按 00–33 顺序阅读（均带 v1 历史 banner）；v1 架构总览见
  [v1 架构索引](../03-architecture/README.md)。
- **了解当前 v2 设计**：从 [34 缺陷审计](34-v2-defect-audit.md)、[35 接口决策](35-v2-interface-decisions.md)、
  [40 功能对齐审计](40-v1-v2-parity-audit.md)、[41 版本模型](41-v2-versioning.md)、
  [42 回放](42-v2-replay.md)、[43 流式](43-outbound-streaming.md)、[44 能力矩阵](44-capability-matrix.md)、
  [45 drain/placement](45-v2-drain-placement.md) 开始；实现细节以源码与
  [v2 架构总览](../v2/architecture.md) 为准。
