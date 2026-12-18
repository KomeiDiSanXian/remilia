# Remilia 文档

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

Remilia v2 是配置驱动的多账号运行时。v1 文档仍保留在仓库中作为迁移参考，但**不再作为当前文档维护**；请以本页的「v2 当前文档」为准。

## 🚀 v2 当前文档

### 上手与迁移

- [v2 快速开始](./v2/getting-started.md) — 配置、启动、接入 OneBot
- [v1 → v2 迁移与灰度](./02-user-guides/V2_MIGRATION.md) — 单账号切换、回滚、HA
- [v2 切换/回滚演练](./02-user-guides/V2_CUTOVER_DRILL.md) — 演练步骤与证据清单
- [v2 运维与故障排查](./02-user-guides/V2_TROUBLESHOOTING.md) — lease/spool/outbox/DLQ
- [v2 管理 API 与写 API](./02-user-guides/API_SERVER.md) — 只读视图、RBAC 写端点、幂等与审计
- [v2 启动前自检（doctor）](./02-user-guides/DOCTOR.md) — 配置/目录/后端/凭据/插件/时钟偏差
- [v2 常见问题](./FAQ.md) — 部署/权限/插件/运维高频问题
- [部署示例（deploy/v2）](https://github.com/KomeiDiSanXian/remilia/blob/master/deploy/v2/README.md) — compose/systemd 示例与已知问题

### v2 架构

- [v2 架构总览](./v2/architecture.md) — 包地图、事件路径、HA/租约、state、插件宿主、失败语义

### 版本与发布

- [41 — v2 版本模型](./notes/41-v2-versioning.md) — framework / distribution / plugin 三条版本线
- [v2 发布 runbook](./04-operations/RELEASE_RUNBOOK.md) — tag guard、preflight、nightly 与 dry-run
- [Issue / PR 验收与验证规范](./v2/acceptance.md) — 验收标准、PR 映射、风险验证矩阵与 Milestone 门槛
- [v2 测试分类与质量门禁规范](./v2/testing.md) — 单元/组件契约/集成/系统与故障/性能与长期稳定性测试责任、行为契约、确定性与执行门禁
- [40 — v1/v2 功能对齐审计](./notes/40-v1-v2-parity-audit.md) — 迁移包络与缺口
- [35 — v2 接口决策（ADR）](./notes/35-v2-interface-decisions.md) — 部分实现漂移，以源码为准
- [文档写作与验收规范](./STYLE_GUIDE.md) — 状态标记、链接、验收清单

### v1/v2 迁移历史（部分过时）

- [34 — v1 基线缺陷审计](./notes/34-v2-defect-audit.md) — v1.83.1 基线
- [36 — pre-promotion MVP 计划](./notes/36-v2-mvp-plan.md) — 旧 `v2/`/go.work/cmd/bot 布局
- [37 — 早期迁移差距](./notes/37-v1-v2-migration-gap.md) — §1–2 已被当前代码推翻
- [38 — 性能历史稿](./notes/38-v1-v2-performance.md) — 口径问题，见 05-performance
- [39 — 平台对照](./notes/39-v1-platform-parity.md) — 部分为两代都缺

### 插件

- [v2 插件开发指南](./v2/plugin-development.md) — Manifest/Descriptor/Host/Context
- [WASM 运行时](./06-plugins/WASM_RUNTIME.md) — wazero 沙箱、ABI、限制、engine 事件桥接与 `external_plugins`
- [WASM 插件开发](./06-plugins/wasm-plugin-development.md) — Rust/C 最小示例与本地验证
- [v2 插件 API 参考](./v2/plugin-api.md) — 常用符号与接口
- [v2 命令系统](./v2/command-system.md) — Definition/Parse/OnDefinition
- [v2 Cookbook](./07-cookbook/COOKBOOK.md) — 命令/定时/状态/去重/FSM 配方
- [v2 内置插件清单](./v2/builtin-plugins.md) — 当前 25 个 builtin 插件的命令/配置入口

### 性能

- [性能文档索引](./05-performance/README.md) — 状态、日期与 pre/post #244 说明
- [post-#244 引擎复测](./05-performance/POST_244_ENGINE_2026-12.md) — 当前（#164/#190/#192）
- [v1/v2 独立性能对照](./05-performance/V1_V2_PARITY_2026-12.md) — pre-#244
- [pprof 性能剖析](./05-performance/V1_V2_PPROF_2026-12.md) — pre-#244
- [pprof 第三轮复核](./05-performance/V1_V2_PPROF_R3_2026-12.md) — pre-#244
- [v2 性能基线](./05-performance/V2_BASELINE.md) — pre-#244

## 🗄️ v1 历史文档（归档）

以下页面描述 `v1-archived`，不适用于 `master`/v2。保留用于迁移对照与设计历史。

- [v1 快速开始](./01-getting-started/GETTING_STARTED.md)
- [v1 架构索引](./03-architecture/README.md)
- [v1 性能报告](./05-performance/PERFORMANCE_REPORT.md)
- [架构笔记索引](./notes/README.md)
- [v1 配置热更新](./02-user-guides/CONFIG_HOTRELOAD_QUICKREF.md)（v2 计划中，见 #179）
- [v1 链路追踪](./02-user-guides/tracing.md)（v2 计划中，见 #233）

## 📌 文档状态约定

- **当前**：与 `master` 一致，写明了最后验证日期。
- **计划中**：功能未实现，链接对应 issue。
- **历史（v1）**：只描述 `v1-archived`，顶部有 banner。

新增或修改文档前请阅读 [文档写作与验收规范](./STYLE_GUIDE.md)。文档构建在 CI 中执行 `mkdocs build --strict`。

---

*文档缺口、过时页面或死链请提交 [GitHub Issue](https://github.com/KomeiDiSanXian/remilia/issues)。*
