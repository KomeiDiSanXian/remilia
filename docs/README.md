# Remilia 文档

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

Remilia v2 是配置驱动的多账号运行时。v1 文档仍保留在仓库中作为迁移参考，但**不再作为当前文档维护**；请以本页的「v2 当前文档」为准。

## 🚀 v2 当前文档

### 上手与迁移

- [v2 快速开始](./v2/getting-started.md) — 配置、启动、接入 OneBot
- [v2 部署模式（Single Node 与分布式 HA）](./v2/deployment-modes.md) — 双模式支持矩阵、依赖清单、共享/节点本地组件与切换成本
- [v2 用户指南索引](./02-user-guides/README.md) — 当前用户指南与运维入口
- [v1 → v2 迁移与灰度](./02-user-guides/V2_MIGRATION.md) — 单账号切换、回滚、HA、数据隔离
- [v2 切换/回滚演练](./02-user-guides/V2_CUTOVER_DRILL.md) — 本地演练步骤与真实账号证据清单
- [v2 运维与故障排查](./02-user-guides/V2_TROUBLESHOOTING.md) — lease/spool/outbox/DLQ/doctor
- [v2 常见问题](./FAQ.md) — 部署/权限/插件/运维高频问题
- 部署示例：仓库根目录 `deploy/v2/README.md` 与 `deploy/v2/docker-compose.yaml`、`deploy/v2/remilia.service`；多节点示例 `deploy/v2/docker-compose.ha.yaml`、`deploy/v2/ha/node-a.yaml`、`deploy/v2/ha/node-b.yaml`

### v2 架构

- [v2 架构总览](./v2/architecture.md) — 包地图、事件路径、HA/租约、state、插件宿主、qos/media/egress/interaction/identity/observability/doctor/ai/wasm、失败语义

### 运维与配置

- [v2 启动前自检（doctor）](./02-user-guides/DOCTOR.md) — 配置/目录/后端/凭据/插件/时钟偏差
- [v2 管理 API](./02-user-guides/API_SERVER.md) — 只读视图、健康与就绪、RBAC 写端点、指标
- [v2 写 API 与 RBAC](./02-user-guides/WRITE_API.md) — 插件/FSM/任务/drain/resume/drain-all/config reload/config write 写端点、幂等、审计与 headless GUI 决策
- [只读控制面、SSE 与 remilia top](./04-operations/TOP_TUI.md) — 分页只读 API、SSE 事件/日志流、placement watch/rebalance/reload、drain-all/resume 流程与 `remilia top` / `--json` 字段稳定性（#430）
- [v2 配置热加载与日志配置](./02-user-guides/CONFIG_RELOAD.md) — `logging.*` 热加载、轮询语义、`/healthz` 状态（#179）
- [v2 可观测性：tracing、pprof 与 coredump](./02-user-guides/OBSERVABILITY.md) — OpenTelemetry OTLP/HTTP、受保护 pprof、coredump hook（#233）
- [v2 配置快速参考](./02-user-guides/CONFIGURATION_QUICKREF.md) — `config.example.yaml` 的全部顶层配置键
- [v2 平台能力](./02-user-guides/PLATFORM_CAPABILITIES.md) — `transport.Capabilities`、可选管理接口与生成矩阵
- [账号 drain 与滚动升级](./04-operations/DRAIN.md) — 计划内 handover、placement 与滚动升级（#236）
- [交互回调与按钮路由](./04-operations/INTERACTIONS.md) — 按钮 token 生命周期、平台 ACK 与 FSM 选择（#235）
- [AI、MCP 与知识库运维](./04-operations/AI.md) — Provider、工具权限、MCP（Streamable HTTP/旧版 SSE/stdio、通知与重连）、知识库与迁移闸门（#188/#436/#437/#438）
- [媒体缓存](./04-operations/MEDIA_CACHE.md) — 内容寻址缓存、上传缓存与 `PrepareEffect`（#238）
- [备份、恢复与跨后端状态迁移（#428）](./04-operations/BACKUP.md) — `remilia backup create|verify|restore`、`remilia state migrate`、版本化 manifest、校验/加密、租约保护、原子目标与冲突策略
- [密钥轮换离线迁移（#552）](./04-operations/SECRETS.md#43-密钥轮换流程remilia-state-reencrypt) — `remilia state reencrypt` 迁移 state/审计/备份记录到 active key、dry-run、active-only 验证与租约保护
- [Handler 死信检查与重投（#553）](./04-operations/DLQ.md) — `remilia dlq handlers list|redrive`、流式读取/撕裂尾、脱敏、确定性 fresh receipt、原 pending supersede、审计与租约
- [统一存储检查与修复（#558）](./04-operations/STORAGE.md) — `remilia storage inspect|repair`、WAL/outbox/filestore/sqlite/Redis state 健康统计、只读保证、离线安全恢复与退出码
- [跨平台身份图](./04-operations/IDENTITY.md) — opt-in 身份图、`/link` 关联码与共享权限/警告（#234）
- [出站事件订阅（egress）](./04-operations/EGRESS.md) — 版本化信封、HMAC 签名、过滤、重试与 DLQ（#237）
- [通用入站连接器（connectors）](./04-operations/CONNECTORS.md) — Source 契约、一致性套件、签名 webhook、RSS/Atom 轮询与状态（#439）
- [声明式工作流规则引擎（workflow）](./04-operations/WORKFLOW.md) — 版本化规则 schema、触发器/条件/动作、安全模板/表达式、审计/指标、热重载与 dry-run/回放计划（#440）
- [QoS、配额与公平调度](./04-operations/QOS.md) — shard 公平调度、interactive/bulk 优先级与入口配额（#241）
- [自更新与回滚](./04-operations/UPDATER.md) — `/update` 检查、校验、分阶段替换与失败回滚（#242）
- [v2 发布 runbook](./04-operations/RELEASE_RUNBOOK.md) — tag guard、CI 门禁校验、release verification、nightly 测试/snapshot 与 dry-run

### 回放与审计

- [历史回放与切换验证（remilia-replay）](./04-operations/REPLAY.md) — 离线回放、基线 diff 与切换证据（#231）
- [42 — 回放设计](./notes/42-v2-replay.md) — spool 历史读取、离线 wiring 与 diff
- [45 — drain/placement 设计](./notes/45-v2-drain-placement.md) — 计划内 handover 顺序、租约释放与指标

### 插件

- [插件文档索引](./06-plugins/README.md) — v2 当前插件文档与 v1 历史插件索引
- [v2 插件 Quick Start](./v2/plugin-quickstart.md) — 从模板创建 Native/WASM 插件、配置、测试、校验与运行
- [v2 插件开发指南](./v2/plugin-development.md) — 开发者 API 分类、Manifest/Descriptor、生命周期与 Reload、ConfigSchema、资源所有权
- [v2 插件 API 参考](./v2/plugin-api.md) — 常用符号与接口（类型化配置/服务/资源/命令辅助/plugintest/诊断）
- [v2 插件类型化配置](./v2/plugin-config.md) — 单一 Go Config 结构体派生 ConfigSchema 与 DecodeConfig
- [v2 插件服务与依赖](./v2/plugin-services.md) — 快照 vs 实时依赖句柄（RequireService/OptionalService/WatchDependency）
- [v2 插件资源作用域](./v2/plugin-resources.md) — 生命周期绑定的 goroutine/取消/closer/LIFO 清理
- [v2 插件测试指南](./v2/plugin-testing.md) — `plugin/plugintest` 假平台、事件注入、Outbox/State/依赖 fixture
- [v2 插件命令注册辅助](./v2/plugin-commands.md) — 多事件注册、选项映射与稳定 ID
- [v2 插件交付前校验](./v2/plugin-validation.md) — `remilia plugin validate` 与结构化诊断 API
- [v2 插件 DX 审计与验收](./v2/plugin-dx-audit.md) — 体验审计映射、独立 Go module 验收示例与证据
- [v2 命令系统](./v2/command-system.md) — Definition/Argument/Bind/Validated/Parse/OnDefinition/权限/帮助
- [v2 内置插件清单](./v2/builtin-plugins.md) — 当前 30 个 builtin 插件的命令/配置入口与源码位置
- [WASM 运行时](./06-plugins/WASM_RUNTIME.md) — wazero 沙箱、ABI、限制、生命周期、engine 事件桥接与 `external_plugins`（#186）
- [WASM 插件开发](./06-plugins/wasm-plugin-development.md) — Rust/C 最小示例与本地验证
- [插件供应链：lockfile、签名与信任策略](./06-plugins/SUPPLY_CHAIN.md) — builtin 豁免、外部插件签名、密钥轮换与 CI 校验（#239）
- [插件包管理器与注册表 CLI](./06-plugins/PACKAGE_MANAGER.md) — `remilia plugin` 安装/更新/回滚/验证、本地与 HTTPS 注册表、事务恢复与审计（#427）
- [v2 Cookbook](./07-cookbook/COOKBOOK.md) — 命令/定时/状态/去重/FSM/交互配方（示意代码）

### 版本与发布

- [41 — v2 版本模型](./notes/41-v2-versioning.md) — framework / distribution / plugin 三条版本线
- [v2 预发布兼容性策略](./v2/pre-release-compatibility.md) — v2.0 前预发布数据边界、v1 迁移兼容保留清单与 #679 兼容项决策
- [v2 兼容性矩阵](./v2/compatibility.md) — 持久化/线协议/配置格式矩阵与 golden fixtures
- [v2 发布 runbook](./04-operations/RELEASE_RUNBOOK.md) — tag guard、CI 门禁校验、release verification、nightly 测试/snapshot 与 dry-run
- [Issue / PR 验收与验证规范](./v2/acceptance.md) — 验收标准、PR 映射、风险验证矩阵与 Milestone 门槛
- [Issue / PR 体系建设背景](./v2/issue_and_pr.md) — 质量闭环体系与分阶段执行计划
- [v2 测试分类与质量门禁规范](./v2/testing.md) — 单元/组件契约/集成/系统与故障/性能与长期稳定性测试责任、行为契约、确定性、覆盖率策略与 PR/Windows/nightly/release 执行门禁
- [v2 变异与故障注入验证规范](./v2/mutation-validation.md) — 高风险模块变异目录、红/绿证据、Exception、重复执行方法与周期
- [文档写作与验收规范](./STYLE_GUIDE.md) — 状态标记、版本线、准确性、链接与 CI 验收清单

### v2 设计笔记

- [设计笔记索引](./notes/README.md) — 00–33 为 v1 历史，34–45 为 v2 设计笔记（Go 1.27）
- [34 — v1 基线缺陷审计](./notes/34-v2-defect-audit.md) — v1.83.1 基线历史审计
- [35 — v2 接口决策（ADR）](./notes/35-v2-interface-decisions.md) — 部分实现漂移，以源码为准
- [36 — pre-promotion MVP 计划](./notes/36-v2-mvp-plan.md) — 历史计划快照（旧 `v2/`/go.work 布局）
- [37 — 早期迁移差距](./notes/37-v1-v2-migration-gap.md) — 早期快照，部分已被当前代码推翻
- [38 — 性能历史稿](./notes/38-v1-v2-performance.md) — 口径问题，见 05-performance
- [39 — 平台对照](./notes/39-v1-platform-parity.md) — 手工对照，生成矩阵见 44
- [40 — v1/v2 功能对齐审计](./notes/40-v1-v2-parity-audit.md) — 当前迁移包络与剩余缺口
- [42 — 回放设计](./notes/42-v2-replay.md)
- [43 — 出站流式消息模型](./notes/43-outbound-streaming.md) — 企业微信长连接流式与 `Capabilities.Stream`
- [44 — 适配器能力矩阵（生成）](./notes/44-capability-matrix.md) — `cmd/transport-matrix` 生成
- [45 — drain/placement 设计](./notes/45-v2-drain-placement.md)

### 性能

- [性能文档索引](./05-performance/README.md) — 状态、日期、commit、硬件与 pre/post #244 说明
- [post-#244 引擎复测](./05-performance/POST_244_ENGINE_2026-12.md) — 当前 HEAD 证据（#164/#190/#192）
- [FSM 会话缓存与 state 后端复测](./05-performance/FSM_STATE_2026-12.md) — post-#244 专项复测（#181 收尾）
- [v1/v2 独立性能对照](./05-performance/V1_V2_PARITY_2026-12.md) — pre-#244 历史快照
- [pprof 性能剖析](./05-performance/V1_V2_PPROF_2026-12.md) — pre-#244 历史快照
- [pprof 第三轮复核](./05-performance/V1_V2_PPROF_R3_2026-12.md) — pre-#244 历史快照
- [v2 性能基线](./05-performance/V2_BASELINE.md) — pre-#244 历史快照

## 🗄️ v1 历史文档（归档）

以下页面描述 `v1-archived`，不适用于 `master`/v2。保留用于迁移对照与设计历史。

- [v1 快速开始索引](./01-getting-started/README.md)、[v1 快速开始](./01-getting-started/GETTING_STARTED.md)、[v1 故障排查](./01-getting-started/TROUBLESHOOTING.md)
- [v1 用户指南](./02-user-guides/README.md) 中的历史页面（BEST_PRACTICES、MATCHER_CHAINING、FSM_GUIDE、FACTORY_FUNCTIONS、ERROR_HANDLING、ACL、验证码等）
- [v1 架构索引](./03-architecture/README.md)（COW/Adapter/Descriptor 架构）
- [v1 性能报告](./05-performance/PERFORMANCE_REPORT.md)（Go 1.26.5、v1 引擎）
- [v1 插件文档](./06-plugins/README.md)（v1 插件 API、infra、AI_PLUGIN、APP_PLUGINS 等）
- [v1 配置热更新](./02-user-guides/CONFIG_HOTRELOAD_QUICKREF.md)（v2 已由 [配置热加载](./02-user-guides/CONFIG_RELOAD.md) 取代，见 #179）
- [v1 链路追踪](./02-user-guides/tracing.md)（v2 已由 [可观测性](./02-user-guides/OBSERVABILITY.md) 取代，见 #233）
- [架构笔记索引](./notes/README.md)（00–33 为 v1 设计史；34–45 为 v2 设计笔记）

## 📌 文档状态约定

- **当前**：与 `master` 一致，写明了最后验证日期。
- **计划中**：功能未实现，链接对应 issue 并写明当前替代方案。
- **历史（v1）**：只描述 `v1-archived`，顶部有 banner，且仅出现在「v1 历史文档」导航分组。

新增或修改文档前请阅读 [文档写作与验收规范](./STYLE_GUIDE.md)。文档构建在 CI 中执行 `mkdocs build --strict`。

---

*文档缺口、过时页面或死链请提交 [GitHub Issue](https://github.com/KomeiDiSanXian/remilia/issues)。*
